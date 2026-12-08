// Copyright (c) 2026 WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// fakeOutbox is the outbox rows: what Run claims, and what it then did with each.
type fakeOutbox struct {
	emails  []repository.OutboxEmail
	claimed error // ClaimDueEmails fails with this
	marked  error // EmailSent, EmailRetry and EmailFailed fail with this
	sent    []int64
	retry   map[int64]time.Time
	failed  []int64
	reasons []string // EmailRetry's and EmailFailed's, in call order

	// EmailSent, like a database, refuses a context that is done; sentTimeout is the time the last one had left.
	sentTimeout time.Duration

	// ReleaseEmails: the rows the run handed back, in call order, and what it answers.
	released    [][]int64
	releaseErr  error
	releaseDone time.Duration // the time the last release had left, when it had a deadline
}

func newFakeOutbox(emails ...repository.OutboxEmail) *fakeOutbox {
	return &fakeOutbox{emails: emails, retry: map[int64]time.Time{}}
}

func (f *fakeOutbox) ClaimDueEmails(context.Context) ([]repository.OutboxEmail, error) {
	return f.emails, f.claimed
}
func (f *fakeOutbox) EmailSent(ctx context.Context, id int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok {
		f.sentTimeout = time.Until(d)
	}
	f.sent = append(f.sent, id)
	return f.marked
}
func (f *fakeOutbox) EmailRetry(_ context.Context, id int64, next time.Time, reason string) error {
	f.retry[id] = next
	f.reasons = append(f.reasons, reason)
	return f.marked
}
func (f *fakeOutbox) EmailFailed(_ context.Context, id int64, reason string) error {
	f.failed = append(f.failed, id)
	f.reasons = append(f.reasons, reason)
	return f.marked
}

func (f *fakeOutbox) ReleaseEmails(ctx context.Context, ids []int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok {
		f.releaseDone = time.Until(d)
	}
	f.released = append(f.released, slices.Clone(ids))
	return f.releaseErr
}

// mailSender is the email service: it keeps what it was asked to send and fails with err; onSend, when set, runs
// after each send is taken (a test's way to cancel the run or move a clock).
type mailSender struct {
	err      error
	onSend   func()
	subjects []string
	to       [][]string
	replyTo  [][]string
}

func (m *mailSender) SendEmail(_ context.Context, to, _, _, replyTo []string, subject, _ string, _ []notifications.EmailAttachment) error {
	if m.onSend != nil {
		defer m.onSend()
	}
	m.subjects = append(m.subjects, subject)
	m.to = append(m.to, to)
	m.replyTo = append(m.replyTo, replyTo)
	return m.err
}

const peopleOps = "people-ops@wso2.com"

func waitingEmail(id int64, to string, attempts int) repository.OutboxEmail {
	payload := `{"claimNo":"RW-0012","employeeName":"Sam Lee","activityName":"Conference talk","coins":50,` +
		`"dateCompleted":"2 Jan 2027","approverKind":"LEAD","houseName":""}`
	return repository.OutboxEmail{ID: id, Template: notifications.TemplateClaimWaiting, To: to, Payload: []byte(payload), Attempts: attempts}
}

func newOutbox(store OutboxStore, sender notifications.Sender, now time.Time) *Outbox {
	o := NewOutbox(store, sender, notifications.Common{WebURL: "https://one.example", ContactEmail: peopleOps}, peopleOps)
	o.now = func() time.Time { return now }
	return o
}

// logLines captures what the job logs as JSON, one decoded object per line.
func logLines(t *testing.T) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() []map[string]any {
		var out []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			m := map[string]any{}
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				t.Fatalf("log line %q: %v", line, err)
			}
			out = append(out, m)
		}
		return out
	}
}

// A queued email is rendered and sent to its recipient, with People Operations as the reply-to, then marked sent.
func TestOutboxRunSends(t *testing.T) {
	captureLogs(t) // the job logs each email; this test is about what it does with it
	store := newFakeOutbox(waitingEmail(1, "lead@wso2.com", 0))
	sender := &mailSender{}
	if err := newOutbox(store, sender, time.Unix(1_800_000_000, 0)).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.sent, []int64{1}) || len(store.failed) != 0 || len(store.retry) != 0 {
		t.Fatalf("sent %v, failed %v, retry %v; want only 1 sent", store.sent, store.failed, store.retry)
	}
	if len(sender.subjects) != 1 || !strings.Contains(sender.subjects[0], "RW-0012") {
		t.Fatalf("subjects = %q, want one naming RW-0012", sender.subjects)
	}
	if !slices.Equal(sender.to[0], []string{"lead@wso2.com"}) || !slices.Equal(sender.replyTo[0], []string{peopleOps}) {
		t.Fatalf("to %v, reply-to %v", sender.to[0], sender.replyTo[0])
	}
}

// Without a People Operations address the email carries no reply-to at all, not an empty one.
func TestOutboxRunWithoutReplyTo(t *testing.T) {
	captureLogs(t) // the job logs each email; this test is about what it does with it
	store := newFakeOutbox(waitingEmail(1, "lead@wso2.com", 0))
	sender := &mailSender{}
	o := NewOutbox(store, sender, notifications.Common{WebURL: "https://one.example"}, "")
	if err := o.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sender.replyTo) != 1 || sender.replyTo[0] != nil {
		t.Fatalf("reply-to = %v, want none", sender.replyTo)
	}
}

// A failed send is tried again after 1 m, 5 m, 30 m, 2 h and 12 h; the sixth failure is final (FAILED).
func TestOutboxRunBacksOffThenFails(t *testing.T) {
	captureLogs(t) // the job logs each email; this test is about what it does with it
	now := time.Unix(1_800_000_000, 0)
	store := newFakeOutbox(waitingEmail(1, "lead@wso2.com", 0))
	sender := &mailSender{err: errors.New("email service is down")}
	o := newOutbox(store, sender, now)

	for attempts, wait := range []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 12 * time.Hour} {
		store.emails[0].Attempts = attempts
		store.retry = map[int64]time.Time{}
		if err := o.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got, ok := store.retry[1]; !ok || !got.Equal(now.Add(wait)) {
			t.Fatalf("after failure %d: next try %v, want in %v", attempts+1, got.Sub(now), wait)
		}
		if len(store.failed) != 0 || len(store.sent) != 0 {
			t.Fatalf("after failure %d: failed %v, sent %v", attempts+1, store.failed, store.sent)
		}
	}

	store.emails[0].Attempts = 5
	store.retry = map[int64]time.Time{}
	if err := o.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.failed, []int64{1}) || len(store.retry) != 0 {
		t.Fatalf("sixth failure: failed %v, retry %v; want FAILED and no retry", store.failed, store.retry)
	}
}

// An email that cannot be rendered (an unknown template, a payload that is not JSON) can never be sent, so it is
// FAILED at once and never reaches the email service; the rest of the batch still goes.
func TestOutboxRunRenderFailureFailsAtOnce(t *testing.T) {
	captureLogs(t) // the job logs each email; this test is about what it does with it
	bad := []repository.OutboxEmail{
		{ID: 1, Template: "nope", To: "x@wso2.com", Payload: []byte(`{}`)},
		{ID: 2, Template: notifications.TemplateClaimWaiting, To: "x@wso2.com", Payload: []byte(`not json`)},
	}
	store := newFakeOutbox(append(bad, waitingEmail(3, "lead@wso2.com", 0))...)
	sender := &mailSender{}
	if err := newOutbox(store, sender, time.Unix(1_800_000_000, 0)).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.failed, []int64{1, 2}) || len(store.retry) != 0 {
		t.Fatalf("failed %v, retry %v; want 1 and 2 FAILED at once", store.failed, store.retry)
	}
	if !slices.Equal(store.sent, []int64{3}) || len(sender.subjects) != 1 {
		t.Fatalf("sent %v through %d calls; want only 3", store.sent, len(sender.subjects))
	}
}

// What the job logs and keeps as a reason: the id and the template, and an error told through apierror.LogSafe.
// An email-service body can echo a recipient and a MySQL message quotes a key, so neither is logged or stored, and
// no line holds an address, a subject or the body.
func TestOutboxRunLogsIDTemplateAndSafeErrorsOnly(t *testing.T) {
	const address = "lead@wso2.com"
	lines := logLines(t)
	dup := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry '" + address + "' for key 'rw_email_outbox.uq_email_outbox_dedupe'"}
	for name, tc := range map[string]struct {
		sendErr error
		want    string
	}{
		"an upstream status": {apierror.New(400, []byte(`{"message":"rejected recipient `+address+`"}`)), "upstream returned 400"},
		"a database error":   {fmt.Errorf("send: %w", dup), "mysql error 1062"},
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeOutbox(waitingEmail(7, address, 0), waitingEmail(8, address, 5))
			o := newOutbox(store, &mailSender{err: tc.sendErr}, time.Unix(1_800_000_000, 0))
			if err := o.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(store.reasons) != 2 || store.reasons[0] != tc.want || store.reasons[1] != tc.want {
				t.Fatalf("reasons = %q, want %q twice (the retry and the final failure)", store.reasons, tc.want)
			}
			// Both log lines of this run (the retry and the final failure) name the row and the failure.
			got := lines()
			if len(got) < 2 {
				t.Fatalf("logged %d lines, want the retry and the failure", len(got))
			}
			// The events are named like the others (snake_case): the retry is outbox_send_retry, the end of the road
			// outbox_failed.
			if r, f := got[len(got)-2], got[len(got)-1]; r["msg"] != "outbox_send_retry" || r["level"] != "WARN" ||
				f["msg"] != "outbox_failed" || f["level"] != "ERROR" {
				t.Errorf("log events = %v and %v, want a WARN outbox_send_retry and an ERROR outbox_failed", r, f)
			}
			for _, line := range got[len(got)-2:] {
				for key, v := range line {
					switch key {
					case "time", "level", "msg":
					case "id", "template":
					case "err":
						if v != tc.want {
							t.Errorf("err = %v, want %q", v, tc.want)
						}
					default:
						t.Errorf("log line has a %q field: %v", key, line)
					}
				}
				if line["template"] != notifications.TemplateClaimWaiting || line["id"] == nil {
					t.Errorf("log line = %v, want the id and the template", line)
				}
			}
		})
	}

	// Across every line of every case: no address, no subject, no body text.
	raw, _ := json.Marshal(lines())
	for _, leak := range []string{"@", "RW-0012", "Sam Lee", "Conference talk", "rejected recipient", "Duplicate entry"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("a log line holds %q: %s", leak, raw)
		}
	}
}

// A render failure is logged by its text through LogSafe too, with the id and the template only.
func TestOutboxRunLogsRenderFailure(t *testing.T) {
	lines := logLines(t)
	store := newFakeOutbox(repository.OutboxEmail{ID: 4, Template: "nope", To: "x@wso2.com", Payload: []byte(`{}`)})
	if err := newOutbox(store, &mailSender{}, time.Unix(1_800_000_000, 0)).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := lines()
	if len(got) != 1 || got[0]["template"] != "nope" || got[0]["id"] != float64(4) || got[0]["level"] != "ERROR" {
		t.Fatalf("log = %v, want one error line for id 4 and template nope", got)
	}
	if strings.Contains(fmt.Sprint(got), "@") {
		t.Errorf("log holds an address: %v", got)
	}
	if len(store.reasons) != 1 || !strings.HasPrefix(store.reasons[0], "render: ") {
		t.Errorf("reasons = %q, want one starting with render:", store.reasons)
	}
}

// A sent email is logged by id and template; a store that fails is returned (the runner logs it through
// LogSafe), and a claim that fails sends nothing.
func TestOutboxRunStoreFailures(t *testing.T) {
	lines := logLines(t)
	store := newFakeOutbox(waitingEmail(5, "lead@wso2.com", 0))
	if err := newOutbox(store, &mailSender{}, time.Unix(1_800_000_000, 0)).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := lines()
	if len(got) != 1 || got[0]["msg"] != "outbox_sent" || got[0]["id"] != float64(5) || got[0]["template"] != notifications.TemplateClaimWaiting {
		t.Fatalf("log = %v, want one outbox_sent line for id 5", got)
	}

	boom := errors.New("db down")
	store = newFakeOutbox(waitingEmail(6, "lead@wso2.com", 0))
	store.marked = boom
	if err := newOutbox(store, &mailSender{}, time.Unix(1_800_000_000, 0)).Run(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("EmailSent failed: Run = %v, want the store's error", err)
	}

	store = newFakeOutbox(waitingEmail(6, "lead@wso2.com", 0))
	store.claimed = boom
	sender := &mailSender{}
	if err := newOutbox(store, sender, time.Unix(1_800_000_000, 0)).Run(context.Background()); !errors.Is(err, boom) || len(sender.subjects) != 0 {
		t.Fatalf("claim failed: Run = %v after %d sends, want the error and none", err, len(sender.subjects))
	}
}

// The outbox is at-least-once. A shutdown that cancels the run's context right after a send went through must not
// leave the delivered row PENDING (it would go out again after the lease): the row is marked SENT on a context
// that outlives the cancellation, with a short timeout of its own.
func TestOutboxRunMarksSentAfterCancel(t *testing.T) {
	captureLogs(t)
	store := newFakeOutbox(waitingEmail(1, "lead@wso2.com", 0))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sender := &mailSender{onSend: cancel} // the shutdown deadline comes while the send is in flight
	if err := newOutbox(store, sender, time.Unix(1_800_000_000, 0)).Run(ctx); err != nil {
		t.Fatalf("Run = %v, want the delivered row marked", err)
	}
	if !slices.Equal(store.sent, []int64{1}) {
		t.Fatalf("sent %v, want row 1 marked SENT although the context was cancelled", store.sent)
	}
	if store.sentTimeout <= 0 || store.sentTimeout > 5*time.Second {
		t.Fatalf("the mark had %v left, want a timeout of its own of at most 5 s", store.sentTimeout)
	}
}

// A batch is leased for repository.OutboxLease from its claim. A send that would start in the last minute of the
// lease is left for the next claim, since another replica may take the row once the lease is over (the job lock
// keeps two replicas from running the job together; this is the guard for a run that outlasts its lease anyway,
// a slow service or a lock connection lost mid-run). The rows left are handed back in one call: the lease counted
// an attempt for each, and a row the run never tried must not lose a try of its retry budget, or a service that
// hangs would fail emails after a few real sends. They come due again at once.
func TestOutboxRunStopsBeforeTheLeaseEnds(t *testing.T) {
	lines := logLines(t)
	t0 := time.Unix(1_800_000_000, 0)
	clock := t0
	store := newFakeOutbox(
		waitingEmail(1, "lead@wso2.com", 0), waitingEmail(2, "lead@wso2.com", 0), waitingEmail(3, "lead@wso2.com", 0),
		waitingEmail(4, "lead@wso2.com", 0), waitingEmail(5, "lead@wso2.com", 0))
	sender := &mailSender{onSend: func() { clock = clock.Add(90 * time.Second) }} // a slow email service
	o := newOutbox(store, sender, t0)
	o.now = func() time.Time { return clock }

	if err := o.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The cut is at the claim plus the lease less a minute: 4 minutes. Sends start at 0, 90 and 180 s; the one at
	// 270 s would end after it, so rows 4 and 5 are left.
	if want := []int64{1, 2, 3}; !slices.Equal(store.sent, want) {
		t.Fatalf("sent %v, want %v: nothing starts once claim + lease - %v has passed", store.sent, want, outboxLeaseMargin)
	}
	if outboxLeaseMargin <= 0 || outboxLeaseMargin >= repository.OutboxLease {
		t.Fatalf("margin %v, want a part of the %v lease", outboxLeaseMargin, repository.OutboxLease)
	}
	// Rows 4 and 5, which were never tried, go back in one statement; the three that were tried are not.
	if want := [][]int64{{4, 5}}; !slices.EqualFunc(store.released, want, slices.Equal[[]int64]) {
		t.Fatalf("released %v, want one hand-back of %v", store.released, want[0])
	}
	// The hand-back is a write that must land at a shutdown too, so it has a context and a timeout of its own.
	if store.releaseDone <= 0 || store.releaseDone > markTimeout {
		t.Fatalf("the hand-back had %v left, want a timeout of its own of at most %v", store.releaseDone, markTimeout)
	}
	var cut []map[string]any
	for _, l := range lines() {
		if l["msg"] == "outbox_lease_nearly_over" {
			cut = append(cut, l)
		}
	}
	if len(cut) != 1 || cut[0]["level"] != "WARN" || cut[0]["left"] != float64(2) || len(cut[0]) != 4 {
		t.Fatalf("log = %v, want one WARN outbox_lease_nearly_over with the count left (2) and nothing else", cut)
	}
}

// Nothing is handed back when every row was tried, and a hand-back that fails is the run's error.
func TestOutboxRunReleasesNothingWhenEveryRowWasTried(t *testing.T) {
	captureLogs(t)
	now := time.Unix(1_800_000_000, 0)
	store := newFakeOutbox(waitingEmail(1, "lead@wso2.com", 0), waitingEmail(2, "lead@wso2.com", 3))
	if err := newOutbox(store, &mailSender{err: errors.New("down")}, now).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.released) != 0 {
		t.Fatalf("released %v, want no call: both rows were tried", store.released)
	}

	boom := errors.New("db down")
	clock := now
	store = newFakeOutbox(waitingEmail(1, "lead@wso2.com", 0), waitingEmail(2, "lead@wso2.com", 0))
	store.releaseErr = boom
	o := newOutbox(store, &mailSender{onSend: func() { clock = clock.Add(5 * time.Minute) }}, now)
	o.now = func() time.Time { return clock }
	if err := o.Run(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("Run = %v, want the failed hand-back as its error", err)
	}
}
