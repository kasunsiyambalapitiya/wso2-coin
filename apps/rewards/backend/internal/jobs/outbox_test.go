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
	// EmailRetry and EmailFailed do the same; outcomeTimeout is the time the last of either had left.
	sentTimeout    time.Duration
	outcomeTimeout time.Duration
	beforeWrite    func() // runs as EmailSent, EmailRetry or EmailFailed starts: a test's way to cancel the run just then

	// SkipStaleEmail: the claim_waiting rows whose claim is no longer waiting (the store settles such a row and says
	// so), the rows the run asked about in call order, and what it answers instead when it fails.
	stale     map[int64]bool
	asked     []int64
	skipErr   error
	skipDone  time.Duration // the time the last ask had left, when it had a deadline
	skippedAs []int64       // the rows it settled

	// ReleaseEmails: the rows the run handed back, in call order, and what it answers.
	released    [][]int64
	releasedAt  []time.Time // the lease each hand-back named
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
	if f.beforeWrite != nil {
		f.beforeWrite()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok {
		f.sentTimeout = time.Until(d)
	}
	f.sent = append(f.sent, id)
	return f.marked
}
func (f *fakeOutbox) EmailRetry(ctx context.Context, id int64, next time.Time, reason string) error {
	if err := f.outcomeContext(ctx); err != nil {
		return err
	}
	f.retry[id] = next
	f.reasons = append(f.reasons, reason)
	return f.marked
}
func (f *fakeOutbox) EmailFailed(ctx context.Context, id int64, reason string) error {
	if err := f.outcomeContext(ctx); err != nil {
		return err
	}
	f.failed = append(f.failed, id)
	f.reasons = append(f.reasons, reason)
	return f.marked
}

// outcomeContext is a retry or a failure write meeting its context: refused when it is done, else its time left is
// kept.
func (f *fakeOutbox) outcomeContext(ctx context.Context) error {
	if f.beforeWrite != nil {
		f.beforeWrite()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok {
		f.outcomeTimeout = time.Until(d)
	}
	return nil
}

func (f *fakeOutbox) SkipStaleEmail(ctx context.Context, id int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if d, ok := ctx.Deadline(); ok {
		f.skipDone = time.Until(d)
	}
	f.asked = append(f.asked, id)
	if f.skipErr != nil {
		return false, f.skipErr
	}
	if f.stale[id] {
		f.skippedAs = append(f.skippedAs, id)
	}
	return f.stale[id], nil
}

func (f *fakeOutbox) ReleaseEmails(ctx context.Context, ids []int64, leasedUntil time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok {
		f.releaseDone = time.Until(d)
	}
	f.released = append(f.released, slices.Clone(ids))
	f.releasedAt = append(f.releasedAt, leasedUntil)
	return f.releaseErr
}

// mailSender is the email service: it keeps what it was asked to send and fails with err; onSend, when set, runs
// after each send is taken (a test's way to cancel the run or move a clock).
type mailSender struct {
	err      error
	failWith func(n int) error // the error of the nth send (counting from 1), when it is not nil; err otherwise
	onSend   func()
	subjects []string
	to       [][]string
	cc       [][]string
	bcc      [][]string
	replyTo  [][]string
	bodies   []string
}

func (m *mailSender) SendEmail(_ context.Context, to, cc, bcc, replyTo []string, subject, body string, _ []notifications.EmailAttachment) error {
	if m.onSend != nil {
		defer m.onSend()
	}
	m.subjects = append(m.subjects, subject)
	m.to = append(m.to, to)
	m.cc = append(m.cc, cc)
	m.bcc = append(m.bcc, bcc)
	m.replyTo = append(m.replyTo, replyTo)
	m.bodies = append(m.bodies, body)
	if m.failWith != nil {
		if err := m.failWith(len(m.subjects)); err != nil {
			return err
		}
	}
	return m.err
}

const peopleOps = "people-ops@example.com"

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
	store := newFakeOutbox(waitingEmail(1, "lead@example.com", 0))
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
	if !slices.Equal(sender.to[0], []string{"lead@example.com"}) || !slices.Equal(sender.replyTo[0], []string{peopleOps}) {
		t.Fatalf("to %v, reply-to %v", sender.to[0], sender.replyTo[0])
	}
}

// An email's copies (CC) go out with it, as the claim read them from the row; an email without copies carries none at
// all, not an empty list.
func TestOutboxRunSendsCopies(t *testing.T) {
	captureLogs(t) // the job logs each email; this test is about what it does with it
	copied := waitingEmail(1, "you@example.com", 0)
	copied.CC = []string{"audit@example.com", peopleOps}
	store := newFakeOutbox(copied, waitingEmail(2, "lead@example.com", 0))
	sender := &mailSender{}
	if err := newOutbox(store, sender, time.Unix(1_800_000_000, 0)).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.sent, []int64{1, 2}) || len(sender.cc) != 2 {
		t.Fatalf("sent %v, %d sends; want both sent", store.sent, len(sender.cc))
	}
	if !slices.Equal(sender.to[0], []string{"you@example.com"}) || !slices.Equal(sender.cc[0], []string{"audit@example.com", peopleOps}) {
		t.Fatalf("first email: to %v, cc %v; want the recipient and its two copies", sender.to[0], sender.cc[0])
	}
	if sender.cc[1] != nil || sender.bcc[0] != nil || sender.bcc[1] != nil {
		t.Fatalf("cc of the email without copies %v, bcc %v / %v; want none at all", sender.cc[1], sender.bcc[0], sender.bcc[1])
	}
}

// Debug mail mode covers the copies: with EMAIL_DEBUG_RECIPIENTS set, the email goes only to the debug addresses, the
// copy is not sent, and the notice at the top names it with the recipient, so a test run never reaches People
// Operations' real list.
func TestOutboxRunCopiesUnderTheDebugRedirect(t *testing.T) {
	captureLogs(t) // the job logs each email; this test is about what it does with it
	copied := waitingEmail(1, "you@example.com", 0)
	copied.CC = []string{peopleOps}
	store := newFakeOutbox(copied)
	inner := &mailSender{}
	sender := notifications.WithDebugRedirect(inner, []string{"qa@example.com"})
	if err := newOutbox(store, sender, time.Unix(1_800_000_000, 0)).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(inner.to) != 1 || !slices.Equal(inner.to[0], []string{"qa@example.com"}) || inner.cc[0] != nil || inner.bcc[0] != nil {
		t.Fatalf("to %v, cc %v, bcc %v; want only the debug address", inner.to, inner.cc, inner.bcc)
	}
	if !strings.Contains(inner.bodies[0], "To: you@example.com; Cc: "+peopleOps) {
		t.Fatalf("the notice does not name the recipient and the copy: %s", inner.bodies[0])
	}
}

// Without a People Operations address the email carries no reply-to at all, not an empty one.
func TestOutboxRunWithoutReplyTo(t *testing.T) {
	captureLogs(t) // the job logs each email; this test is about what it does with it
	store := newFakeOutbox(waitingEmail(1, "lead@example.com", 0))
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
	store := newFakeOutbox(waitingEmail(1, "lead@example.com", 0))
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
		{ID: 1, Template: "nope", To: "x@example.com", Payload: []byte(`{}`)},
		{ID: 2, Template: notifications.TemplateClaimWaiting, To: "x@example.com", Payload: []byte(`not json`)},
	}
	store := newFakeOutbox(append(bad, waitingEmail(3, "lead@example.com", 0))...)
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
	const address = "lead@example.com"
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
	store := newFakeOutbox(repository.OutboxEmail{ID: 4, Template: "nope", To: "x@example.com", Payload: []byte(`{}`)})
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
	store := newFakeOutbox(waitingEmail(5, "lead@example.com", 0))
	if err := newOutbox(store, &mailSender{}, time.Unix(1_800_000_000, 0)).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := lines()
	if len(got) != 1 || got[0]["msg"] != "outbox_sent" || got[0]["id"] != float64(5) || got[0]["template"] != notifications.TemplateClaimWaiting {
		t.Fatalf("log = %v, want one outbox_sent line for id 5", got)
	}

	boom := errors.New("db down")
	store = newFakeOutbox(waitingEmail(6, "lead@example.com", 0))
	store.marked = boom
	if err := newOutbox(store, &mailSender{}, time.Unix(1_800_000_000, 0)).Run(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("EmailSent failed: Run = %v, want the store's error", err)
	}

	store = newFakeOutbox(waitingEmail(6, "lead@example.com", 0))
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
	store := newFakeOutbox(waitingEmail(1, "lead@example.com", 0))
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
		waitingEmail(1, "lead@example.com", 0), waitingEmail(2, "lead@example.com", 0), waitingEmail(3, "lead@example.com", 0),
		waitingEmail(4, "lead@example.com", 0), waitingEmail(5, "lead@example.com", 0))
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
	store := newFakeOutbox(waitingEmail(1, "lead@example.com", 0), waitingEmail(2, "lead@example.com", 3))
	if err := newOutbox(store, &mailSender{err: errors.New("down")}, now).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.released) != 0 {
		t.Fatalf("released %v, want no call: both rows were tried", store.released)
	}

	boom := errors.New("db down")
	clock := now
	store = newFakeOutbox(waitingEmail(1, "lead@example.com", 0), waitingEmail(2, "lead@example.com", 0))
	store.releaseErr = boom
	o := newOutbox(store, &mailSender{onSend: func() { clock = clock.Add(5 * time.Minute) }}, now)
	o.now = func() time.Time { return clock }
	if err := o.Run(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("Run = %v, want the failed hand-back as its error", err)
	}
}

// batchOf is n due emails with ids 1..n, none tried before.
func batchOf(n int) []repository.OutboxEmail {
	var list []repository.OutboxEmail
	for i := range n {
		list = append(list, waitingEmail(int64(i+1), "lead@example.com", 0))
	}
	return list
}

// The lease counted a try for every row of the batch, so a run that ends early, whatever the reason, hands back each
// row it did not try, or the row loses a try (and waits out the lease) without a send. A shutdown that cancels the
// run during a send is the case: the send in flight was cut off, so it was not tried either (a send that fails
// because the run's context is done is not a failed send), and it goes back with the rest, tries unchanged.
func TestOutboxRunCancelledHandsBackTheRowsItDidNotTry(t *testing.T) {
	lines := logLines(t)
	store := newFakeOutbox(batchOf(5)...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The first send goes through; the shutdown deadline comes during the second, which then fails as cancelled.
	sends := 0
	sender := &mailSender{onSend: func() {
		if sends++; sends == 2 {
			cancel()
		}
	}, failWith: func(n int) error {
		if n == 2 {
			return fmt.Errorf("send: %w", context.Canceled)
		}
		return nil
	}}
	if err := newOutbox(store, sender, time.Unix(1_800_000_000, 0)).Run(ctx); err != nil {
		t.Fatalf("Run = %v, want a clean stop: the rows are safe", err)
	}
	if !slices.Equal(store.sent, []int64{1}) {
		t.Fatalf("sent %v, want only row 1 marked SENT", store.sent)
	}
	if want := [][]int64{{2, 3, 4, 5}}; !slices.EqualFunc(store.released, want, slices.Equal[[]int64]) {
		t.Fatalf("released %v, want one hand-back of %v: the cut-off send and the three after it", store.released, want[0])
	}
	if len(store.retry) != 0 || len(store.failed) != 0 || len(store.reasons) != 0 {
		t.Fatalf("retry %v, failed %v: a send cut off by the shutdown is neither", store.retry, store.failed)
	}
	if len(sender.subjects) != 2 {
		t.Fatalf("%d sends, want 2: nothing starts after the cancellation", len(sender.subjects))
	}
	if store.releaseDone <= 0 || store.releaseDone > markTimeout {
		t.Fatalf("the hand-back had %v left, want a timeout of its own of at most %v", store.releaseDone, markTimeout)
	}
	var stop []map[string]any
	for _, l := range lines() {
		if l["msg"] == "outbox_send_retry" || l["msg"] == "outbox_failed" {
			t.Errorf("logged %v, want no retry or failure for a send the shutdown cut off", l)
		}
		if l["msg"] == "outbox_run_cancelled" {
			stop = append(stop, l)
		}
	}
	if len(stop) != 1 || stop[0]["level"] != "WARN" || stop[0]["left"] != float64(4) || len(stop[0]) != 4 {
		t.Fatalf("log = %v, want one WARN outbox_run_cancelled with the count left (4) and nothing else", stop)
	}
}

// The hand-back names the lease the claim took (OutboxEmail.LeasedUntil): the store gives a row back only while it still
// holds that lease, so a run that resumes after its lease ran out cannot return another run's attempt.
func TestOutboxRunHandsBackNamingTheLeaseItTook(t *testing.T) {
	captureLogs(t)
	leasedUntil := time.Unix(1_800_000_300, 0).UTC()
	batch := batchOf(3)
	for i := range batch {
		batch[i].LeasedUntil = leasedUntil
	}
	store := newFakeOutbox(batch...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sender := &mailSender{onSend: cancel} // the shutdown comes after the first send
	if err := newOutbox(store, sender, time.Unix(1_800_000_000, 0)).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if want := [][]int64{{2, 3}}; !slices.EqualFunc(store.released, want, slices.Equal[[]int64]) {
		t.Fatalf("released %v, want one hand-back of %v", store.released, want[0])
	}
	if len(store.releasedAt) != 1 || !store.releasedAt[0].Equal(leasedUntil) {
		t.Fatalf("the hand-back named the lease %v, want the claim's %v", store.releasedAt, leasedUntil)
	}
}

// A run cancelled before its first send hands back the whole batch and sends nothing.
func TestOutboxRunCancelledBeforeTheFirstSend(t *testing.T) {
	captureLogs(t)
	store := newFakeOutbox(batchOf(3)...)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sender := &mailSender{}
	if err := newOutbox(store, sender, time.Unix(1_800_000_000, 0)).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sender.subjects) != 0 || !slices.EqualFunc(store.released, [][]int64{{1, 2, 3}}, slices.Equal[[]int64]) {
		t.Fatalf("%d sends, released %v; want none sent and all 3 handed back", len(sender.subjects), store.released)
	}
}

// A store error ends the run and is returned, and the rows after the one it failed on go back too: they were
// leased and counted a try each, and the run will not get to them. The row it failed on was tried (its send went
// out, or it could not be rendered), so it is left to the lease, as before.
func TestOutboxRunStoreErrorHandsBackTheRowsLeft(t *testing.T) {
	captureLogs(t)
	boom := errors.New("db down")
	for name, tc := range map[string]struct {
		sendErr error // the email service's answer
		emails  func() []repository.OutboxEmail
		want    string // the write that fails
	}{
		"the mark of a delivered email": {nil, func() []repository.OutboxEmail { return batchOf(4) }, "EmailSent"},
		"the retry of a failed send":    {errors.New("email service is down"), func() []repository.OutboxEmail { return batchOf(4) }, "EmailRetry"},
		"the final failure of a send": {errors.New("email service is down"), func() []repository.OutboxEmail {
			list := batchOf(4)
			for i := range list {
				list[i].Attempts = 5
			}
			return list
		}, "EmailFailed"},
		"the failure of a row that cannot be rendered": {nil, func() []repository.OutboxEmail {
			list := batchOf(4)
			list[0].Template = "nope"
			return list
		}, "EmailFailed"},
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeOutbox(tc.emails()...)
			store.marked = boom
			sender := &mailSender{err: tc.sendErr}
			err := newOutbox(store, sender, time.Unix(1_800_000_000, 0)).Run(context.Background())
			if !errors.Is(err, boom) {
				t.Fatalf("%s failed: Run = %v, want the store's error", tc.want, err)
			}
			if want := [][]int64{{2, 3, 4}}; !slices.EqualFunc(store.released, want, slices.Equal[[]int64]) {
				t.Fatalf("released %v, want one hand-back of %v: row 1 was tried, the rest were not", store.released, want[0])
			}
		})
	}
}

// A hand-back that fails after a store error does not hide it: the run's error holds both.
func TestOutboxRunStoreErrorAndAFailedHandBack(t *testing.T) {
	captureLogs(t)
	boom, cut := errors.New("db down"), errors.New("db still down")
	store := newFakeOutbox(batchOf(3)...)
	store.marked, store.releaseErr = boom, cut
	err := newOutbox(store, &mailSender{}, time.Unix(1_800_000_000, 0)).Run(context.Background())
	if !errors.Is(err, boom) || !errors.Is(err, cut) {
		t.Fatalf("Run = %v, want the mark's error and the hand-back's", err)
	}
}

// The retry and the failure of a send are written on a context of their own, as the mark of a delivered email is: the
// shutdown deadline can come just as the write starts (here, the fake cancels the run as the write begins), and the
// outcome of a send that really happened must still land. A send that failed because of the cancellation is a
// different case (above).
func TestOutboxRunWritesRetryAndFailureThroughACancel(t *testing.T) {
	captureLogs(t)
	for name, attempts := range map[string]int{"retry": 0, "failure": 5} {
		t.Run(name, func(t *testing.T) {
			store := newFakeOutbox(waitingEmail(1, "lead@example.com", attempts), waitingEmail(2, "lead@example.com", attempts))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			store.beforeWrite = cancel
			sender := &mailSender{err: apierror.New(500, nil)}
			if err := newOutbox(store, sender, time.Unix(1_800_000_000, 0)).Run(ctx); err != nil {
				t.Fatalf("Run = %v, want the outcome written", err)
			}
			if len(store.retry)+len(store.failed) != 1 {
				t.Fatalf("retry %v, failed %v; want the outcome of row 1", store.retry, store.failed)
			}
			if store.outcomeTimeout <= 0 || store.outcomeTimeout > markTimeout {
				t.Fatalf("the write had %v left, want a timeout of its own of at most %v", store.outcomeTimeout, markTimeout)
			}
			// Row 2 was not tried: the cancellation came after row 1's send, so the run stops and hands it back.
			if !slices.EqualFunc(store.released, [][]int64{{2}}, slices.Equal[[]int64]) {
				t.Fatalf("released %v, want row 2 handed back", store.released)
			}
		})
	}
}

// A claim_waiting email says the claim waits for a decision. A claim that was withdrawn, rejected (or, once payouts
// exist, approved) before the email went out must not get it: the job asks the store, just before the send, whether
// the claim is still waiting, and a row whose claim is not is settled by the store without a send. The rows around it
// go as usual, and the settled one is neither retried nor handed back.
func TestOutboxRunSkipsAWaitingEmailOfAClaimThatIsNoLongerWaiting(t *testing.T) {
	lines := logLines(t)
	store := newFakeOutbox(waitingEmail(1, "lead@example.com", 0), waitingEmail(2, "lead@example.com", 0), waitingEmail(3, "lead@example.com", 0))
	store.stale = map[int64]bool{2: true}
	sender := &mailSender{}
	if err := newOutbox(store, sender, time.Unix(1_800_000_000, 0)).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.sent, []int64{1, 3}) || len(sender.subjects) != 2 {
		t.Fatalf("sent %v through %d calls; want rows 1 and 3 only", store.sent, len(sender.subjects))
	}
	if !slices.Equal(store.asked, []int64{1, 2, 3}) || !slices.Equal(store.skippedAs, []int64{2}) {
		t.Fatalf("asked about %v, settled %v; want each row asked about and only row 2 settled", store.asked, store.skippedAs)
	}
	if len(store.retry) != 0 || len(store.failed) != 0 || len(store.released) != 0 {
		t.Fatalf("retry %v, failed %v, released %v: the settled row is none of these", store.retry, store.failed, store.released)
	}
	if store.skipDone <= 0 || store.skipDone > markTimeout {
		t.Fatalf("the settle had %v left, want a timeout of its own of at most %v", store.skipDone, markTimeout)
	}
	var skipped []map[string]any
	for _, l := range lines() {
		if l["msg"] == "outbox_skipped" {
			skipped = append(skipped, l)
		}
	}
	if len(skipped) != 1 || skipped[0]["level"] != "INFO" || skipped[0]["id"] != float64(2) ||
		skipped[0]["template"] != notifications.TemplateClaimWaiting || skipped[0]["reason"] != "claim_not_waiting" || len(skipped[0]) != 6 {
		t.Fatalf("log = %v, want one INFO outbox_skipped with the id, the template and the reason, and nothing else", skipped)
	}
	if strings.Contains(fmt.Sprint(skipped), "@") || strings.Contains(fmt.Sprint(skipped), "RW-0012") {
		t.Errorf("the log line holds an address or a claim number: %v", skipped)
	}
}

// Only a claim_waiting row is checked: the email to a claimant about a rejection is as true as ever once the claim
// is REJECTED.
func TestOutboxRunChecksOnlyWaitingEmails(t *testing.T) {
	captureLogs(t)
	payload, _ := json.Marshal(notifications.ClaimDecisionEmail{ClaimNo: "RW-0012", FirstName: "Sam", ActivityName: "Talk", Coins: 50, Reason: "No", DeciderName: "Nimal"})
	store := newFakeOutbox(repository.OutboxEmail{ID: 1, Template: notifications.TemplateClaimRejected, To: "sam@example.com", Payload: payload})
	store.stale = map[int64]bool{1: true} // would be skipped if it were asked about
	if err := newOutbox(store, &mailSender{}, time.Unix(1_800_000_000, 0)).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.asked) != 0 || !slices.Equal(store.sent, []int64{1}) {
		t.Fatalf("asked about %v, sent %v; want the rejection sent without a check", store.asked, store.sent)
	}
}

// The check is made after the lease and shutdown guards (a row left for the next run is not asked about) and a store
// that cannot answer ends the run like any store error: the rows from the one asked about on were not tried, so they
// are handed back.
func TestOutboxRunSkipCheckFailureEndsTheRunAndHandsBackTheRest(t *testing.T) {
	captureLogs(t)
	boom := errors.New("db down")
	store := newFakeOutbox(batchOf(3)...)
	store.skipErr = boom
	sender := &mailSender{}
	err := newOutbox(store, sender, time.Unix(1_800_000_000, 0)).Run(context.Background())
	if !errors.Is(err, boom) {
		t.Fatalf("Run = %v, want the store's error", err)
	}
	if len(sender.subjects) != 0 {
		t.Fatalf("%d sends, want none: the claim's state was unknown", len(sender.subjects))
	}
	if want := [][]int64{{1, 2, 3}}; !slices.EqualFunc(store.released, want, slices.Equal[[]int64]) {
		t.Fatalf("released %v, want one hand-back of %v", store.released, want[0])
	}

	// A run cancelled before its first row asks nothing.
	store = newFakeOutbox(batchOf(2)...)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := newOutbox(store, &mailSender{}, time.Unix(1_800_000_000, 0)).Run(ctx); err != nil || len(store.asked) != 0 {
		t.Fatalf("Run = %v after asking about %v, want a quiet stop", err, store.asked)
	}
}
