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
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/coins"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/orders"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/repository"
)

func TestLastScheduled(t *testing.T) {
	colombo, _ := time.LoadLocation("Asia/Colombo")
	d := Daily{Hour: 8, Minute: 0, Loc: colombo}
	now := time.Date(2026, 11, 11, 9, 30, 0, 0, colombo)
	if got := d.Last(now); !got.Equal(time.Date(2026, 11, 11, 8, 0, 0, 0, colombo)) {
		t.Fatalf("after 08:00 = %v", got)
	}
	now = time.Date(2026, 11, 11, 7, 59, 0, 0, colombo)
	if got := d.Last(now); !got.Equal(time.Date(2026, 11, 10, 8, 0, 0, 0, colombo)) {
		t.Fatalf("before 08:00 = %v", got)
	}
}

type fakeLocks struct {
	locked  bool
	lockErr error // the lock could not be asked for
	state   repository.JobState
	saved   []repository.JobState
}

func (f *fakeLocks) WithJobLock(ctx context.Context, _ string, fn func(context.Context) error) (bool, error) {
	if f.lockErr != nil {
		return false, f.lockErr
	}
	if f.locked {
		return false, nil
	}
	return true, fn(ctx)
}
func (f *fakeLocks) GetJobState(context.Context, string) (repository.JobState, error) {
	return f.state, nil
}
func (f *fakeLocks) SaveJobState(_ context.Context, _ string, st repository.JobState) error {
	f.saved = append(f.saved, st)
	f.state = st
	return nil
}

func TestRunnerTickLockAndDaily(t *testing.T) {
	locks := &fakeLocks{}
	now := time.Date(2026, 11, 11, 2, 30, 0, 0, time.UTC)
	r := NewRunner(locks)
	r.now = func() time.Time { return now }
	runs := 0
	job := Job{Name: "treasury-reconcile", Daily: &Daily{Hour: 2, Loc: time.UTC},
		Run: func(_ context.Context, st repository.JobState) (string, error) { runs++; return "cursor-1", nil }}

	r.tick(context.Background(), job)
	r.tick(context.Background(), job)
	if runs != 1 || locks.state.Cursor != "cursor-1" || locks.state.Status != "ok" {
		t.Fatalf("daily job ran %d times, state %+v", runs, locks.state)
	}
	now = now.Add(24 * time.Hour)
	r.tick(context.Background(), job)
	if runs != 2 {
		t.Fatalf("next day not run: %d", runs)
	}

	locks.locked = true
	every := Job{Name: "outbox", Every: time.Second, Run: func(context.Context, repository.JobState) (string, error) { runs++; return "", nil }}
	r.tick(context.Background(), every)
	if runs != 2 {
		t.Fatal("ran without the lock")
	}
	locks.locked = false
	failing := Job{Name: "stats", Every: time.Second, Run: func(context.Context, repository.JobState) (string, error) {
		return "", errors.New("boom")
	}}
	r.tick(context.Background(), failing)
	if locks.state.Status != "failed" {
		t.Fatalf("failed run recorded as %q", locks.state.Status)
	}
}

// A lock that cannot be asked for (no connection, GET_LOCK failed) is a
// failed run and is logged; a lock held by another replica is a quiet skip.
func TestRunnerTickLogsLockErrors(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	job := Job{Name: "outbox", Every: time.Second, Run: func(context.Context, repository.JobState) (string, error) {
		t.Fatal("ran without the lock")
		return "", nil
	}}
	NewRunner(&fakeLocks{locked: true}).tick(context.Background(), job)
	if logs.Len() != 0 {
		t.Fatalf("a held lock was logged: %s", logs.String())
	}
	NewRunner(&fakeLocks{lockErr: errors.New("connection refused")}).tick(context.Background(), job)
	if got := logs.String(); !strings.Contains(got, "job_run") || !strings.Contains(got, "job=outbox") ||
		!strings.Contains(got, "status=failed") || !strings.Contains(got, "connection refused") {
		t.Errorf("lock error not logged as a failed run: %q", got)
	}
}

type fakeOutbox struct {
	emails  []repository.OutboxEmail
	sent    []int64
	retry   map[int64]time.Time
	failed  []int64
	reasons []string // EmailRetry and EmailFailed

	// EmailSent, like a database, refuses a context that is done; sentTimeout is the time the last one had left.
	sentTimeout time.Duration

	// ReleaseEmails does the same: it keeps the ids it was asked to hand back, and answers releaseErr.
	released       []int64
	releases       int
	releaseTimeout time.Duration
	releaseErr     error
	releasedLease  time.Time // the lease the last hand-back named

	// EmailRetry and EmailFailed also refuse a context that is done; outcomeTimeout is the time the last of either
	// had left, and outcomeLease the lease it named. beforeWrite runs as one of them starts: a test's way to cancel
	// the run just then.
	outcomeTimeout time.Duration
	outcomeLease   time.Time
	beforeWrite    func()

	writes int // every EmailSent, EmailRetry, EmailFailed and ReleaseEmails call, whatever it answered

	// A store that fails: the claim fails with claimErr; EmailSent, EmailRetry and EmailFailed fail with marked, for
	// the row markedID only (0 for every row).
	claimErr error
	marked   error
	markedID int64
}

func (f *fakeOutbox) ClaimDueEmails(context.Context) ([]repository.OutboxEmail, error) {
	return f.emails, f.claimErr
}

// markFails is the store error an outcome write for row id meets, if any.
func (f *fakeOutbox) markFails(id int64) error {
	if f.marked != nil && (f.markedID == 0 || f.markedID == id) {
		return f.marked
	}
	return nil
}
func (f *fakeOutbox) EmailSent(ctx context.Context, id int64) error {
	f.writes++
	if err := ctx.Err(); err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok {
		f.sentTimeout = time.Until(d)
	}
	if err := f.markFails(id); err != nil {
		return err
	}
	f.sent = append(f.sent, id)
	return nil
}
func (f *fakeOutbox) ReleaseEmails(ctx context.Context, ids []int64, leasedUntil time.Time) error {
	f.writes++
	f.releases++
	f.releasedLease = leasedUntil
	if err := ctx.Err(); err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok {
		f.releaseTimeout = time.Until(d)
	}
	f.released = append(f.released, ids...)
	return f.releaseErr
}
func (f *fakeOutbox) EmailRetry(ctx context.Context, id int64, leasedUntil, next time.Time, reason string) error {
	f.outcomeLease = leasedUntil
	if err := f.outcomeContext(ctx); err != nil {
		return err
	}
	if err := f.markFails(id); err != nil {
		return err
	}
	f.retry[id] = next
	f.reasons = append(f.reasons, reason)
	return nil
}
func (f *fakeOutbox) EmailFailed(ctx context.Context, id int64, leasedUntil time.Time, reason string) error {
	f.outcomeLease = leasedUntil
	if err := f.outcomeContext(ctx); err != nil {
		return err
	}
	if err := f.markFails(id); err != nil {
		return err
	}
	f.failed = append(f.failed, id)
	f.reasons = append(f.reasons, reason)
	return nil
}

// outcomeContext is a retry or a failure write meeting its context: refused when it is done, else its time left is
// kept.
func (f *fakeOutbox) outcomeContext(ctx context.Context) error {
	f.writes++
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

// fakeSender is the email service: it keeps what it was asked to send and fails with err; onSend, when set, runs
// after each send is taken (a test's way to cancel the run or move a clock).
type fakeSender struct {
	err      error
	failWith func(n int) error // when set, the error of the nth send (1-based) instead of err
	onSend   func()
	sent     []string
	to       [][]string
	rto      [][]string
}

func (f *fakeSender) SendEmail(_ context.Context, to, _, _, replyTo []string, subject, _ string, _ []notifications.EmailAttachment) error {
	if f.onSend != nil {
		defer f.onSend()
	}
	f.sent = append(f.sent, subject)
	f.to = append(f.to, to)
	f.rto = append(f.rto, replyTo)
	if f.failWith != nil {
		return f.failWith(len(f.sent))
	}
	return f.err
}

func orderPayload() []byte {
	return []byte(`{"orderNo":"SS-10001","firstName":"Your","officeName":"Colombo office","total":90,"lines":[{"name":"Hoodie","quantity":1,"unitPrice":90}],"placedAt":"2026-11-11T05:00:00Z"}`)
}

func TestOutboxSendsAndBacksOff(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	store := &fakeOutbox{retry: map[int64]time.Time{}, emails: []repository.OutboxEmail{
		{ID: 1, Template: notifications.TemplateOrderConfirmed, To: "you@wso2.com", Payload: orderPayload(), Attempts: 0},
	}}
	sender := &fakeSender{}
	o := NewOutbox(store, sender, notifications.Common{StoreURL: "https://one.example", ContactEmail: "swag@example.com"}, "swag@example.com")
	o.now = func() time.Time { return now }
	if err := o.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.sent) != 1 || !strings.Contains(sender.sent[0], "SS-10001") || sender.to[0][0] != "you@wso2.com" || sender.rto[0][0] != "swag@example.com" {
		t.Fatalf("sent = %v %v %v", store.sent, sender.sent, sender.to)
	}

	sender.err = errors.New("smtp down")
	want := []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 12 * time.Hour}
	for attempts, wait := range want {
		store.emails[0].Attempts = attempts
		store.retry = map[int64]time.Time{}
		_ = o.Run(context.Background())
		if got := store.retry[1]; !got.Equal(now.Add(wait)) {
			t.Fatalf("after attempt %d: next %v, want +%v", attempts+1, got.Sub(now), wait)
		}
	}
	store.emails[0].Attempts = 5
	store.retry = map[int64]time.Time{}
	_ = o.Run(context.Background())
	if len(store.failed) != 1 || len(store.retry) != 0 {
		t.Fatalf("sixth failure: failed=%v retry=%v", store.failed, store.retry)
	}
}

func TestOutboxBadPayloadFailsAtOnceAndUnconfiguredWaits(t *testing.T) {
	store := &fakeOutbox{retry: map[int64]time.Time{}, emails: []repository.OutboxEmail{{ID: 7, Template: "nope", To: "x@wso2.com", Payload: []byte(`{}`)}}}
	o := NewOutbox(store, &fakeSender{}, notifications.Common{}, "")
	_ = o.Run(context.Background())
	if len(store.failed) != 1 {
		t.Fatalf("unknown template not failed: %v", store.failed)
	}
	store = &fakeOutbox{retry: map[int64]time.Time{}, emails: []repository.OutboxEmail{{ID: 8}}}
	o = NewOutbox(store, nil, notifications.Common{}, "")
	_ = o.Run(context.Background())
	if len(store.sent)+len(store.failed)+len(store.retry) != 0 {
		t.Fatal("unconfigured email touched the outbox")
	}
}

func TestPaymentDue(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cases := []struct {
		age    time.Duration
		checks int
		want   bool
	}{
		{30 * time.Second, 0, false}, {61 * time.Second, 0, true},
		{3 * time.Minute, 1, false}, {5 * time.Minute, 1, true},
		{10 * time.Minute, 2, false}, {15 * time.Minute, 2, true}, {40 * time.Minute, 7, true},
	}
	for _, tc := range cases {
		o := repository.Order{PlacedAt: now.Add(-tc.age), PaymentChecks: tc.checks}
		if got := paymentDue(o, now); got != tc.want {
			t.Errorf("age %v checks %d: %v", tc.age, tc.checks, got)
		}
	}
}

// --- treasury reconcile ---

type fakeLedger struct {
	pages   []*coins.TransactionPage
	filters []coins.SearchFilter
}

func (f *fakeLedger) Search(_ context.Context, flt coins.SearchFilter) (*coins.TransactionPage, error) {
	f.filters = append(f.filters, flt)
	if len(f.pages) == 0 {
		return &coins.TransactionPage{}, nil
	}
	p := f.pages[0]
	f.pages = f.pages[1:]
	return p, nil
}

type fakeTreasuryStore struct {
	orders  map[string]*repository.Order
	late    []string
	flags   map[string]string
	actions []string
}

func (f *fakeTreasuryStore) OrderByID(_ context.Context, id string) (*repository.Order, error) {
	return f.orders[id], nil
}
func (f *fakeTreasuryStore) ConfirmLatePayment(_ context.Context, id string) error {
	f.late = append(f.late, id)
	return nil
}
func (f *fakeTreasuryStore) Flag(_ context.Context, id, reason string) error {
	f.flags[id] = reason
	return nil
}
func (f *fakeTreasuryStore) SystemAction(_ context.Context, action, _, id string, _ any) error {
	f.actions = append(f.actions, action+":"+id)
	return nil
}

type fakePendingReconciler struct{ seen []string }

func (f *fakePendingReconciler) ReconcilePending(_ context.Context, o *repository.Order) (string, error) {
	f.seen = append(f.seen, o.ID)
	return "confirmed", nil
}

func TestTreasuryReconcile(t *testing.T) {
	const (
		failedID  = "0192f3a4-0000-7000-8000-000000000001"
		pendingID = "0192f3a4-0000-7000-8000-000000000002"
		okID      = "0192f3a4-0000-7000-8000-000000000003"
		shortID   = "0192f3a4-0000-7000-8000-000000000004"
		ghostID   = "0192f3a4-0000-7000-8000-000000000005"
	)
	st := &fakeTreasuryStore{flags: map[string]string{}, orders: map[string]*repository.Order{
		failedID:  {ID: failedID, Status: orders.Failed, Total: 90},
		pendingID: {ID: pendingID, Status: orders.PendingPayment, Total: 40},
		okID:      {ID: okID, Status: orders.Confirmed, Total: 50},
		shortID:   {ID: shortID, Status: orders.Confirmed, Total: 70},
	}}
	ledger := &fakeLedger{pages: []*coins.TransactionPage{{Total: 6, Transactions: []coins.Transaction{
		{Reference: orders.PaymentReference(failedID), ToAddress: "0xTREASURY", Amount: "90", Timestamp: "2026-11-11T01:00:00Z"},
		{Reference: orders.PaymentReference(pendingID), ToAddress: "0xtreasury", Amount: "40", Timestamp: "2026-11-11T01:10:00Z"},
		{Reference: orders.PaymentReference(okID), ToAddress: "0xtreasury", Amount: "50", Timestamp: "2026-11-11T01:20:00Z"},
		{Reference: orders.PaymentReference(shortID), ToAddress: "0xtreasury", Amount: "7", Timestamp: "2026-11-11T01:30:00Z"},
		{Reference: orders.PaymentReference(ghostID), ToAddress: "0xtreasury", Amount: "10", Timestamp: "2026-11-11T01:40:00Z"},
		{Reference: "0xabc", ToAddress: "0xtreasury", Amount: "10", Timestamp: "2026-11-11T01:50:00Z"},
	}}}}
	pend := &fakePendingReconciler{}
	tr := NewTreasuryReconcile(ledger, st, pend, "0xtreasury")
	cursor, err := tr.Run(context.Background(), repository.JobState{Cursor: "2026-11-10T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if f := ledger.filters[0]; len(f.ToAddresses) != 1 || f.ToAddresses[0] != "0xtreasury" || f.DateFrom != "2026-11-08T00:00:00Z" {
		t.Fatalf("search = %+v", f)
	}
	if len(st.late) != 1 || st.late[0] != failedID {
		t.Fatalf("late = %v", st.late)
	}
	if len(pend.seen) != 1 || pend.seen[0] != pendingID {
		t.Fatalf("pending = %v", pend.seen)
	}
	if st.flags[shortID] != "payment_mismatch" || st.flags[okID] != "" {
		t.Fatalf("flags = %v", st.flags)
	}
	if len(st.actions) != 1 || !strings.HasPrefix(st.actions[0], "unknown_inflow:") {
		t.Fatalf("actions = %v", st.actions)
	}
	if cursor != "2026-11-11T01:50:00Z" {
		t.Fatalf("cursor = %q", cursor)
	}
}

func TestFailedDailyRunRetriesNextTick(t *testing.T) {
	locks := &fakeLocks{}
	now := time.Date(2026, 11, 11, 2, 30, 0, 0, time.UTC)
	r := NewRunner(locks)
	r.now = func() time.Time { return now }
	runs := 0
	job := Job{Name: "treasury-reconcile", Daily: &Daily{Hour: 2, Loc: time.UTC},
		Run: func(context.Context, repository.JobState) (string, error) { runs++; return "", errors.New("ts down") }}
	r.tick(context.Background(), job)
	now = now.Add(time.Minute)
	r.tick(context.Background(), job)
	if runs != 2 {
		t.Fatalf("a failed daily run was not retried: %d runs", runs)
	}
}

func TestTreasuryReconcileLooksBack48Hours(t *testing.T) {
	ledger := &fakeLedger{}
	tr := NewTreasuryReconcile(ledger, &fakeTreasuryStore{flags: map[string]string{}}, &fakePendingReconciler{}, "0xtreasury")
	cursor, err := tr.Run(context.Background(), repository.JobState{Cursor: "2026-11-10T02:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if got := ledger.filters[0].DateFrom; got != "2026-11-08T02:00:00Z" {
		t.Fatalf("dateFrom = %s, want the cursor minus 48 h", got)
	}
	if cursor != "2026-11-10T02:00:00Z" {
		t.Fatalf("an empty run moved the cursor: %s", cursor)
	}
}

// A daily job that has never run waits for its hour, so its first run uses the
// day's schedule (the low-stock digest's dedupe key is the day).
func TestNewDailyJobWaitsForItsHour(t *testing.T) {
	locks := &fakeLocks{}
	now := time.Date(2026, 11, 11, 7, 0, 0, 0, time.UTC)
	r := NewRunner(locks)
	r.now = func() time.Time { return now }
	runs := 0
	job := Job{Name: "low-stock-digest", Daily: &Daily{Hour: 8, Loc: time.UTC},
		Run: func(context.Context, repository.JobState) (string, error) { runs++; return "", nil }}
	r.tick(context.Background(), job)
	if runs != 0 {
		t.Fatal("a new daily job ran before its hour")
	}
	now = time.Date(2026, 11, 11, 8, 0, 0, 0, time.UTC)
	r.tick(context.Background(), job)
	now = now.Add(time.Minute)
	r.tick(context.Background(), job)
	if runs != 1 {
		t.Fatalf("runs = %d at and after 08:00, want 1", runs)
	}
}

// Shutdown stops new runs but lets a run in progress finish, so an outbox
// send can still mark its row sent.
func TestRunnerStopLetsARunInProgressFinish(t *testing.T) {
	r := NewRunner(&fakeLocks{})
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	runs := 0
	var runErr error
	job := Job{Name: "outbox", Every: time.Millisecond, Run: func(ctx context.Context, _ repository.JobState) (string, error) {
		runs++
		once.Do(func() { close(started); <-release; runErr = ctx.Err() })
		return "", nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx, []Job{job})
	<-started
	cancel()
	stopped := make(chan struct{})
	go func() { r.Stop(context.Background()); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("Stop returned while a run was in progress")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-stopped
	if runErr != nil || runs != 1 {
		t.Fatalf("run context err = %v, runs = %d; want the run to finish uncancelled and no new run", runErr, runs)
	}
}

func TestRunnerStopCancelsRunsAtTheDeadline(t *testing.T) {
	r := NewRunner(&fakeLocks{})
	started, cancelled := make(chan struct{}), make(chan struct{})
	var once sync.Once
	job := Job{Name: "treasury-reconcile", Every: time.Millisecond, Run: func(ctx context.Context, _ repository.JobState) (string, error) {
		once.Do(func() { close(started); <-ctx.Done(); close(cancelled) })
		return "", ctx.Err()
	}}
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx, []Job{job})
	<-started
	cancel()
	deadline, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	r.Stop(deadline)
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("the run was not cancelled after the shutdown deadline")
	}
}

// Stop returns only when the runs it has just cancelled have finished what they were in the middle of: main closes
// the database right after Stop, and a run cancelled at the shutdown deadline still has a write to land (the outbox
// marks a delivered email SENT on a context of its own). So Stop waits for them after cancelling, as it waits for
// them before.
func TestRunnerStopWaitsForCancelledRunsToFinish(t *testing.T) {
	captureLogs(t) // Stop warns that it is cancelling the run; this test is about the wait that follows
	r := NewRunner(&fakeLocks{})
	started := make(chan struct{})
	var finished atomic.Bool
	var once sync.Once
	job := Job{Name: "outbox", Every: time.Millisecond, Run: func(ctx context.Context, _ repository.JobState) (string, error) {
		once.Do(func() {
			close(started)
			<-ctx.Done()
			time.Sleep(100 * time.Millisecond) // the mark that must still land after the cancellation
			finished.Store(true)
		})
		return "", nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx, []Job{job})
	<-started
	cancel()
	deadline, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	r.Stop(deadline)
	if !finished.Load() {
		t.Fatal("Stop returned before the cancelled run finished its work")
	}
}

// The wait after the cancellation is bounded: a run that ignores its context must not hold the shutdown up for
// good, so Stop gives up on it after the grace and says so.
func TestRunnerStopGivesUpOnARunThatIgnoresItsContext(t *testing.T) {
	logs := captureLogs(t)
	r := NewRunner(&fakeLocks{})
	r.grace = 100 * time.Millisecond
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	job := Job{Name: "outbox", Every: time.Millisecond, Run: func(context.Context, repository.JobState) (string, error) {
		once.Do(func() { close(started); <-release }) // never looks at ctx
		return "", nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx, []Job{job})
	<-started
	cancel()
	deadline, stop := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer stop()
	begun := time.Now()
	r.Stop(deadline)
	took := time.Since(begun)
	close(release) // let the goroutine go
	if took < 100*time.Millisecond || took > 5*time.Second {
		t.Fatalf("Stop took %v, want it to wait the 100ms grace for the run and then give up", took)
	}
	if got := logs.String(); !strings.Contains(got, "giving up") {
		t.Errorf("log = %q, want a warning that Stop gave up on a run", got)
	}
}

// Stop waits StopGrace for the runs it cancelled, and main closes the database as soon as it returns, so the grace must
// cover the longest run of writes a cancelled run still lands, each on a context of its own: an outcome (the mark of
// the email whose send had just finished, or the retry or the failure of one that just failed: markTimeout) and then
// the hand-back of the rows it did not try (markTimeout again). A send the cancellation cut off is handed back without
// an outcome, one write. With a grace for one write the second was cut off and the untried rows waited out their lease
// with a try counted. The grace keeps a margin over the two, so a run that takes all of its time still finishes inside
// it. TestCancelledOutboxRunLandsAtMostTwoWrites holds the "two"; cmd/server's TestShutdownFitsThePodGrace holds the
// other side, that main's drain and this grace end inside the 30 seconds a pod is given.
func TestStopGraceCoversTheWholeFinalisation(t *testing.T) {
	longest := 2 * markTimeout
	if want := longest + time.Second; StopGrace < want {
		t.Errorf("StopGrace = %v, want at least %v (the two writes, %v, and a second)", StopGrace, want, longest)
	}
	if got := NewRunner(&fakeLocks{}).grace; got != StopGrace {
		t.Errorf("a runner's grace = %v, want StopGrace %v", got, StopGrace)
	}
}

// With nothing running, and with runs that finish inside the deadline, Stop is quick and quiet.
func TestRunnerStopIsQuickWhenNothingRuns(t *testing.T) {
	logs := captureLogs(t)
	r := NewRunner(&fakeLocks{})
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx, []Job{{Name: "outbox", Every: time.Hour, Run: func(context.Context, repository.JobState) (string, error) { return "", nil }}})
	cancel()
	begun := time.Now()
	r.Stop(context.Background())
	if took := time.Since(begun); took > time.Second {
		t.Fatalf("Stop took %v with nothing running", took)
	}
	if logs.Len() != 0 {
		t.Fatalf("log = %q, want nothing", logs.String())
	}
}

// captureLogs sends the logs to a buffer for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// The outbox is at-least-once. A shutdown that cancels the run's context right after a send went through must not
// leave the delivered row PENDING (it would go out again after the lease): the row is marked SENT on a context
// that outlives the cancellation, with a short timeout of its own.
func TestOutboxRunMarksSentAfterCancel(t *testing.T) {
	store := &fakeOutbox{retry: map[int64]time.Time{}, emails: []repository.OutboxEmail{
		{ID: 1, Template: notifications.TemplateOrderConfirmed, To: "you@wso2.com", Payload: orderPayload()},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sender := &fakeSender{onSend: cancel} // the shutdown deadline comes while the send is in flight
	o := NewOutbox(store, sender, notifications.Common{StoreURL: "https://one.example"}, "")
	if err := o.Run(ctx); err != nil {
		t.Fatalf("Run = %v, want the delivered row marked", err)
	}
	if !slices.Equal(store.sent, []int64{1}) {
		t.Fatalf("sent %v, want row 1 marked SENT although the context was cancelled", store.sent)
	}
	if store.sentTimeout <= 0 || store.sentTimeout > markTimeout {
		t.Fatalf("the mark had %v left, want a timeout of its own of at most %v", store.sentTimeout, markTimeout)
	}
}

// claimedLease is the end of the lease queuedEmails gives its rows: one claim, one lease for the whole batch.
var claimedLease = time.Unix(1_800_000_000, 0).Add(repository.OutboxLease)

// queuedEmails is n due emails with ids 1..n, none tried before, claimed together under one lease.
func queuedEmails(n int) []repository.OutboxEmail {
	var list []repository.OutboxEmail
	for i := range n {
		list = append(list, repository.OutboxEmail{ID: int64(i + 1), Template: notifications.TemplateOrderConfirmed, To: "you@wso2.com",
			Payload: orderPayload(), LeasedUntil: claimedLease})
	}
	return list
}

// A batch is leased for repository.OutboxLease from its claim, and the claim counted a try for every row in it. A
// send that would start in the last OutboxLeaseMargin of the lease is not started: another replica may take the
// row once the lease is over. The rows left were never tried, so they are handed back at once, with the try the
// lease counted: a hung email service must not spend the six tries of emails that were never sent.
func TestOutboxRunStopsBeforeTheLeaseEndsAndHandsBackWhatItNeverTried(t *testing.T) {
	logs := captureLogs(t)
	t0 := time.Unix(1_800_000_000, 0)
	clock := t0
	store := &fakeOutbox{retry: map[int64]time.Time{}, emails: queuedEmails(5)}
	sender := &fakeSender{onSend: func() { clock = clock.Add(90 * time.Second) }} // a slow email service
	o := NewOutbox(store, sender, notifications.Common{StoreURL: "https://one.example"}, "")
	o.now = func() time.Time { return clock }

	if err := o.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The cut is at the claim plus the lease less a minute: 4 minutes. Sends start at 0, 90 and 180 s; the one at
	// 270 s would end after it, so rows 4 and 5 are left.
	if want := []int64{1, 2, 3}; !slices.Equal(store.sent, want) {
		t.Fatalf("sent %v, want %v: nothing starts once claim + lease - %v has passed", store.sent, want, OutboxLeaseMargin)
	}
	if want := []int64{4, 5}; store.releases != 1 || !slices.Equal(store.released, want) {
		t.Fatalf("handed back %v in %d call(s), want %v in one", store.released, store.releases, want)
	}
	if !store.releasedLease.Equal(claimedLease) {
		t.Fatalf("the hand-back named the lease %v, want the one the claim took, %v: the store hands a row back only while it holds it", store.releasedLease, claimedLease)
	}
	if len(store.retry) != 0 || len(store.failed) != 0 {
		t.Fatalf("retry %v, failed %v: a row never tried is neither", store.retry, store.failed)
	}
	if got := logs.String(); !strings.Contains(got, "outbox_lease_nearly_over") || !strings.Contains(got, "left=2") {
		t.Errorf("log = %q, want a warning that the lease is nearly over with the 2 rows left", got)
	}
	if OutboxLeaseMargin <= 0 || OutboxLeaseMargin >= repository.OutboxLease {
		t.Fatalf("margin %v, want a part of the %v lease", OutboxLeaseMargin, repository.OutboxLease)
	}
}

// The hand-back, like the mark of a sent email, runs on a context of its own: a run that reaches the cut after the
// shutdown cancelled it must still give the rows back. A hand-back that fails is the run's error.
func TestOutboxRunHandBackOutlivesACancelAndItsErrorIsReturned(t *testing.T) {
	captureLogs(t)
	t0 := time.Unix(1_800_000_000, 0)
	clock := t0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &fakeOutbox{retry: map[int64]time.Time{}, emails: queuedEmails(3)}
	sender := &fakeSender{onSend: func() { clock = clock.Add(5 * time.Minute); cancel() }}
	o := NewOutbox(store, sender, notifications.Common{StoreURL: "https://one.example"}, "")
	o.now = func() time.Time { return clock }
	if err := o.Run(ctx); err != nil {
		t.Fatalf("Run = %v, want the rows handed back although the context was cancelled", err)
	}
	if want := []int64{2, 3}; !slices.Equal(store.released, want) || !slices.Equal(store.sent, []int64{1}) {
		t.Fatalf("sent %v, handed back %v; want row 1 sent and %v handed back", store.sent, store.released, want)
	}
	if store.releaseTimeout <= 0 || store.releaseTimeout > markTimeout {
		t.Fatalf("the hand-back had %v left, want a timeout of its own of at most %v", store.releaseTimeout, markTimeout)
	}

	boom := errors.New("db down")
	clock = t0
	store = &fakeOutbox{retry: map[int64]time.Time{}, emails: queuedEmails(3), releaseErr: boom}
	o = NewOutbox(store, sender, notifications.Common{StoreURL: "https://one.example"}, "")
	o.now = func() time.Time { return clock }
	if err := o.Run(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("Run = %v, want the failed hand-back", err)
	}
}

// The lease counted a try for every row of the batch, so a run that ends early hands back each row it did not try. A
// shutdown that cancels the run during a send is the case: the send in flight was cut off, not refused, so it was not
// tried either (a send that fails because the run's context is done is not a failed send), and it goes back with the
// rows after it, its tries as they were: no retry is written for it, and it is not failed.
func TestOutboxRunHandsBackASendTheShutdownCutOff(t *testing.T) {
	logs := captureLogs(t)
	emails := queuedEmails(5)
	emails[1].Attempts = 3 // the row the shutdown cuts off has failed three times before
	store := &fakeOutbox{retry: map[int64]time.Time{}, emails: emails}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The first send goes through; the shutdown deadline comes during the second, which then fails as cancelled.
	sender := &fakeSender{
		onSend: func() {
			if len(store.sent) == 1 { // after the first send is marked
				cancel()
			}
		},
		failWith: func(n int) error {
			if n == 2 {
				return fmt.Errorf("send: %w", context.Canceled)
			}
			return nil
		},
	}
	o := NewOutbox(store, sender, notifications.Common{StoreURL: "https://one.example"}, "")
	o.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	if err := o.Run(ctx); err != nil {
		t.Fatalf("Run = %v, want a clean stop: the rows are safe", err)
	}
	if !slices.Equal(store.sent, []int64{1}) {
		t.Fatalf("sent %v, want only row 1 marked SENT", store.sent)
	}
	if want := []int64{2, 3, 4, 5}; store.releases != 1 || !slices.Equal(store.released, want) {
		t.Fatalf("handed back %v in %d call(s), want %v in one: the cut-off send and the three after it", store.released, store.releases, want)
	}
	if !store.releasedLease.Equal(claimedLease) {
		t.Fatalf("the hand-back named the lease %v, want %v", store.releasedLease, claimedLease)
	}
	if len(store.retry) != 0 || len(store.failed) != 0 || len(store.reasons) != 0 {
		t.Fatalf("retry %v, failed %v: a send cut off by the shutdown is neither", store.retry, store.failed)
	}
	if len(sender.sent) != 2 {
		t.Fatalf("%d sends, want 2: nothing starts after the cancellation", len(sender.sent))
	}
	if store.releaseTimeout <= 0 || store.releaseTimeout > markTimeout {
		t.Fatalf("the hand-back had %v left, want a timeout of its own of at most %v", store.releaseTimeout, markTimeout)
	}
	got := logs.String()
	if strings.Contains(got, "will retry") || strings.Contains(got, "outbox_failed") {
		t.Errorf("log = %q, want no retry or failure for a send the shutdown cut off", got)
	}
	if !strings.Contains(got, "outbox_run_cancelled") || !strings.Contains(got, "left=4") {
		t.Errorf("log = %q, want a warning that the run was cancelled with the 4 rows left", got)
	}
}

// A send counts as cut off only when the email service gave no answer: the run's context is done and the error
// carries no HTTP status. A send the service answered, a 4xx or a 5xx, was tried, even when the cancellation came at
// the same moment: it keeps its retry (with its backoff and reason) or its failure, and only the rows after it are
// handed back. Otherwise the next replica would send it again at once, get the same answer, and count it only then.
func TestOutboxRunCutsOffOnlyASendTheServiceDidNotAnswer(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for name, tc := range map[string]struct {
		attempts   int
		err        error
		retried    bool
		failed     bool
		reason     string
		handedBack []int64
	}{
		"a 5xx is retried":                    {0, apierror.New(503, nil), true, false, "email-service returned 503", []int64{2, 3}},
		"a 4xx on the last try is failed":     {len(retryBackoff), apierror.New(400, nil), false, true, "email-service returned 400", []int64{2, 3}},
		"a wrapped 5xx is retried":            {2, fmt.Errorf("send: %w", apierror.New(502, nil)), true, false, "email-service returned 502", []int64{2, 3}},
		"no answer, cancelled, is cut off":    {0, fmt.Errorf("send: %w", context.Canceled), false, false, "", []int64{1, 2, 3}},
		"no answer, a network error, cut off": {0, errors.New("connection reset by peer"), false, false, "", []int64{1, 2, 3}},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			emails := queuedEmails(3)
			emails[0].Attempts = tc.attempts
			store := &fakeOutbox{retry: map[int64]time.Time{}, emails: emails}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sender := &fakeSender{onSend: cancel, err: tc.err} // the answer and the shutdown deadline come together
			o := NewOutbox(store, sender, notifications.Common{StoreURL: "https://one.example"}, "")
			o.now = func() time.Time { return now }
			if err := o.Run(ctx); err != nil {
				t.Fatalf("Run = %v, want a clean stop", err)
			}
			if _, ok := store.retry[1]; ok != tc.retried {
				t.Fatalf("retry %v, want a retry of row 1: %v", store.retry, tc.retried)
			}
			if tc.retried && !store.retry[1].Equal(now.Add(retryBackoff[tc.attempts])) {
				t.Fatalf("row 1 due at +%v, want +%v", store.retry[1].Sub(now), retryBackoff[tc.attempts])
			}
			if got := slices.Equal(store.failed, []int64{1}); got != tc.failed {
				t.Fatalf("failed %v, want row 1 failed: %v", store.failed, tc.failed)
			}
			if tc.reason != "" && !slices.Equal(store.reasons, []string{tc.reason}) {
				t.Fatalf("reasons %v, want %q", store.reasons, tc.reason)
			}
			if tc.reason == "" && len(store.reasons) != 0 {
				t.Fatalf("reasons %v, want none: a send cut off is neither retried nor failed", store.reasons)
			}
			if (tc.retried || tc.failed) && !store.outcomeLease.Equal(claimedLease) {
				t.Fatalf("the outcome named the lease %v, want the claim's, %v", store.outcomeLease, claimedLease)
			}
			if store.releases != 1 || !slices.Equal(store.released, tc.handedBack) {
				t.Fatalf("handed back %v in %d call(s), want %v in one", store.released, store.releases, tc.handedBack)
			}
			if len(sender.sent) != 1 {
				t.Fatalf("%d sends, want 1: nothing starts after the cancellation", len(sender.sent))
			}
			if got := logs.String(); !strings.Contains(got, "outbox_run_cancelled") {
				t.Errorf("log = %q, want a warning that the run was cancelled", got)
			}
		})
	}
}

// A run cancelled before its first send hands back the whole batch and sends nothing.
func TestOutboxRunCancelledBeforeTheFirstSend(t *testing.T) {
	captureLogs(t)
	store := &fakeOutbox{retry: map[int64]time.Time{}, emails: queuedEmails(3)}
	sender := &fakeSender{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	o := NewOutbox(store, sender, notifications.Common{StoreURL: "https://one.example"}, "")
	if err := o.Run(ctx); err != nil {
		t.Fatalf("Run = %v, want a clean stop", err)
	}
	if len(sender.sent) != 0 || !slices.Equal(store.released, []int64{1, 2, 3}) {
		t.Fatalf("sent %v, handed back %v; want nothing sent and all 3 handed back", sender.sent, store.released)
	}
}

// The retry and the failure of a send are written on a context of their own, as the mark of a delivered email is: the
// shutdown deadline can come just as the write starts (here, the fake cancels the run as the write begins), and the
// outcome of a send that really happened, or of an email that cannot be rendered, must still land. A send that failed
// because of the cancellation is a different case (above). The rest of the batch is then handed back: this is the
// second write a cancelled run lands after the first.
func TestOutboxRunWritesRetryAndFailureThroughACancel(t *testing.T) {
	captureLogs(t)
	for name, tc := range map[string]struct {
		attempts int
		template string
		err      error
	}{
		"retry":          {0, notifications.TemplateOrderConfirmed, apierror.New(500, nil)},
		"failure":        {5, notifications.TemplateOrderConfirmed, apierror.New(500, nil)},
		"render failure": {0, "nope", nil},
	} {
		t.Run(name, func(t *testing.T) {
			emails := queuedEmails(2)
			emails[0].Attempts, emails[0].Template = tc.attempts, tc.template
			store := &fakeOutbox{retry: map[int64]time.Time{}, emails: emails}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			store.beforeWrite = cancel
			o := NewOutbox(store, &fakeSender{err: tc.err}, notifications.Common{StoreURL: "https://one.example"}, "")
			o.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
			if err := o.Run(ctx); err != nil {
				t.Fatalf("Run = %v, want the outcome written", err)
			}
			if len(store.retry)+len(store.failed) != 1 {
				t.Fatalf("retry %v, failed %v; want the outcome of row 1", store.retry, store.failed)
			}
			if store.outcomeTimeout <= 0 || store.outcomeTimeout > markTimeout {
				t.Fatalf("the write had %v left, want a timeout of its own of at most %v", store.outcomeTimeout, markTimeout)
			}
			if !store.outcomeLease.Equal(claimedLease) {
				t.Fatalf("the write named the lease %v, want the one the claim took, %v: the store writes it only while the row holds it", store.outcomeLease, claimedLease)
			}
			// Row 2 was not tried: the cancellation came with row 1's outcome, so the run stops and hands it back.
			if want := []int64{2}; store.releases != 1 || !slices.Equal(store.released, want) {
				t.Fatalf("handed back %v in %d call(s), want %v in one", store.released, store.releases, want)
			}
		})
	}
}

// A store error ends the run, and the run hands back every row it did not try, as it does when it stops for the lease
// or for a shutdown: the lease counted a try for each, and a row that waits out its lease for a failed write of
// another row would lose a try without a send. The rows tried before the error (and the row whose own write failed,
// which was tried) are not handed back. The error is the run's, joined with a failed hand-back's if there is one.
func TestOutboxRunStoreErrorHandsBackTheRowsLeft(t *testing.T) {
	captureLogs(t)
	boom, releaseBoom := errors.New("db down"), errors.New("db still down")
	for name, tc := range map[string]struct {
		template string
		send     func(n int) error // the error of the nth send; nil for all that go through
		attempts int
	}{
		"the mark of a sent email": {notifications.TemplateOrderConfirmed, nil, 0},
		"a retry":                  {notifications.TemplateOrderConfirmed, func(n int) error { return apierror.New(503, nil) }, 0},
		"a failure":                {notifications.TemplateOrderConfirmed, func(n int) error { return apierror.New(400, nil) }, len(retryBackoff)},
		"a render failure":         {"nope", nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			emails := queuedEmails(5)
			emails[2].Template, emails[2].Attempts = tc.template, tc.attempts
			store := &fakeOutbox{retry: map[int64]time.Time{}, emails: emails, marked: boom, markedID: 3}
			sender := &fakeSender{failWith: func(n int) error {
				if n == 3 && tc.send != nil {
					return tc.send(n)
				}
				return nil
			}}
			o := NewOutbox(store, sender, notifications.Common{StoreURL: "https://one.example"}, "")
			o.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
			err := o.Run(context.Background())
			if !errors.Is(err, boom) {
				t.Fatalf("Run = %v, want the store error", err)
			}
			if errors.Is(err, releaseBoom) {
				t.Fatalf("Run = %v, but the hand-back did not fail", err)
			}
			// Rows 1 and 2 were tried and settled; row 3 was tried (or failed) and its write failed; 4 and 5 were not.
			if want := []int64{4, 5}; store.releases != 1 || !slices.Equal(store.released, want) {
				t.Fatalf("handed back %v in %d call(s), want %v in one: the rows after the error, none of the tried", store.released, store.releases, want)
			}
			if !store.releasedLease.Equal(claimedLease) {
				t.Fatalf("the hand-back named the lease %v, want %v", store.releasedLease, claimedLease)
			}
			if store.releaseTimeout <= 0 || store.releaseTimeout > markTimeout {
				t.Fatalf("the hand-back had %v left, want a timeout of its own of at most %v", store.releaseTimeout, markTimeout)
			}
			if len(sender.sent) > 3 {
				t.Fatalf("%d sends, want at most 3: nothing starts after the error", len(sender.sent))
			}
		})
	}

	// A hand-back that fails too: both errors are the run's.
	store := &fakeOutbox{retry: map[int64]time.Time{}, emails: queuedEmails(3), marked: boom, markedID: 1, releaseErr: releaseBoom}
	o := NewOutbox(store, &fakeSender{}, notifications.Common{StoreURL: "https://one.example"}, "")
	if err := o.Run(context.Background()); !errors.Is(err, boom) || !errors.Is(err, releaseBoom) {
		t.Fatalf("Run = %v, want the store error joined with the failed hand-back's", err)
	}

	// A claim that fails leased nothing: there is nothing to hand back.
	store = &fakeOutbox{retry: map[int64]time.Time{}, emails: queuedEmails(3), claimErr: boom}
	sender := &fakeSender{}
	o = NewOutbox(store, sender, notifications.Common{StoreURL: "https://one.example"}, "")
	if err := o.Run(context.Background()); !errors.Is(err, boom) || store.releases != 0 || len(sender.sent) != 0 {
		t.Fatalf("Run = %v, %d hand-backs, sent %v; want the claim's error, no hand-back and nothing sent", err, store.releases, sender.sent)
	}
}

// The grace is sized for two writes (TestStopGraceCoversTheWholeFinalisation), so a cancelled run must not land a third:
// however the cancellation comes (during a send that went through, during one that failed, at the write of a render
// failure, cutting a send off, or an outcome write that fails), it lands at most one outcome and then the hand-back of
// the rows left, and the rows after the cancellation are neither sent nor written.
func TestCancelledOutboxRunLandsAtMostTwoWrites(t *testing.T) {
	captureLogs(t)
	for name, tc := range map[string]struct {
		template string
		sender   func(cancel context.CancelFunc) *fakeSender
		onWrite  bool // the run is cancelled as the first write starts, not during the send
		want     int
		storeErr error // the first outcome write fails with this
	}{
		"a send that went through":                   {notifications.TemplateOrderConfirmed, func(cancel context.CancelFunc) *fakeSender { return &fakeSender{onSend: cancel} }, false, 2, nil},
		"a send that went through, its mark failing": {notifications.TemplateOrderConfirmed, func(cancel context.CancelFunc) *fakeSender { return &fakeSender{onSend: cancel} }, false, 2, errors.New("db down")},
		"a send that failed": {notifications.TemplateOrderConfirmed, func(context.CancelFunc) *fakeSender {
			return &fakeSender{err: apierror.New(503, nil)}
		}, true, 2, nil},
		"an email that cannot be rendered": {"nope", func(context.CancelFunc) *fakeSender { return &fakeSender{} }, true, 2, nil},
		"a send the service refused as the run was cancelled": {notifications.TemplateOrderConfirmed, func(cancel context.CancelFunc) *fakeSender {
			return &fakeSender{onSend: cancel, err: apierror.New(503, nil)}
		}, false, 2, nil},
		"a send cut off": {notifications.TemplateOrderConfirmed, func(cancel context.CancelFunc) *fakeSender {
			return &fakeSender{onSend: cancel, err: fmt.Errorf("send: %w", context.Canceled)}
		}, false, 1, nil},
	} {
		t.Run(name, func(t *testing.T) {
			emails := queuedEmails(6)
			emails[0].Template = tc.template
			store := &fakeOutbox{retry: map[int64]time.Time{}, emails: emails, marked: tc.storeErr}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.onWrite {
				store.beforeWrite = cancel
			}
			sender := tc.sender(cancel)
			o := NewOutbox(store, sender, notifications.Common{StoreURL: "https://one.example"}, "")
			o.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
			if err := o.Run(ctx); !errors.Is(err, tc.storeErr) {
				t.Fatalf("Run = %v, want %v", err, tc.storeErr)
			}
			if store.writes != tc.want {
				t.Fatalf("%d writes after the cancellation, want %d", store.writes, tc.want)
			}
			if time.Duration(store.writes)*markTimeout >= StopGrace {
				t.Fatalf("%d writes of up to %v do not fit in the grace of %v", store.writes, markTimeout, StopGrace)
			}
			if len(sender.sent) > 1 {
				t.Fatalf("%d sends, want only the first: nothing starts after the cancellation", len(sender.sent))
			}
			if store.releases != 1 || store.released[len(store.released)-1] != 6 {
				t.Fatalf("handed back %v in %d call(s), want the rows after the first, ending with row 6", store.released, store.releases)
			}
		})
	}
}

// A batch that finishes inside the lease hands nothing back, and a claim that is already past the cut hands all of
// it back without sending.
func TestOutboxRunHandsBackNothingInTimeAndEverythingWhenLate(t *testing.T) {
	captureLogs(t)
	t0 := time.Unix(1_800_000_000, 0)
	store := &fakeOutbox{retry: map[int64]time.Time{}, emails: queuedEmails(3)}
	o := NewOutbox(store, &fakeSender{}, notifications.Common{StoreURL: "https://one.example"}, "")
	o.now = func() time.Time { return t0 }
	if err := o.Run(context.Background()); err != nil || store.releases != 0 || len(store.sent) != 3 {
		t.Fatalf("Run = %v, %d hand-backs, sent %v; want a clean run of 3 and no hand-back", err, store.releases, store.sent)
	}

	// The clock is past the cut by the time the first send would start (a slow claim).
	calls := 0
	store = &fakeOutbox{retry: map[int64]time.Time{}, emails: queuedEmails(3)}
	sender := &fakeSender{}
	o = NewOutbox(store, sender, notifications.Common{StoreURL: "https://one.example"}, "")
	o.now = func() time.Time {
		calls++
		if calls == 1 {
			return t0 // before the claim
		}
		return t0.Add(repository.OutboxLease) // after it
	}
	if err := o.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 0 || !slices.Equal(store.released, []int64{1, 2, 3}) {
		t.Fatalf("sent %v, handed back %v; want nothing sent and all 3 handed back", sender.sent, store.released)
	}
}

// An email-service error body can name a recipient, so only the status is
// logged and kept as the retry reason.
func TestOutboxKeepsUpstreamBodiesOutOfLogsAndReasons(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	store := &fakeOutbox{retry: map[int64]time.Time{}, emails: []repository.OutboxEmail{
		{ID: 1, Template: notifications.TemplateOrderConfirmed, To: "you@wso2.com", Payload: orderPayload()},
	}}
	sender := &fakeSender{err: apierror.New(400, []byte(`{"message":"rejected recipient you@wso2.com"}`))}
	o := NewOutbox(store, sender, notifications.Common{StoreURL: "https://one.example"}, "")
	_ = o.Run(context.Background())
	store.emails[0].Attempts = len(retryBackoff) // the final failure path
	_ = o.Run(context.Background())
	if len(store.reasons) != 2 {
		t.Fatalf("reasons = %v", store.reasons)
	}
	for _, r := range store.reasons {
		if r != "email-service returned 400" {
			t.Errorf("reason = %q, want the status only", r)
		}
	}
	if strings.Contains(logs.String(), "@") || strings.Contains(logs.String(), "rejected") {
		t.Errorf("log has the upstream body: %s", logs.String())
	}
}

// When the page cap stops the scan with inflows left, the run fails, so the
// cursor stays and the job status shows the gap.
func TestTreasuryReconcileFailsWhenThePageCapLeavesInflows(t *testing.T) {
	ledger := &fakeLedger{}
	for p := range 50 {
		page := &coins.TransactionPage{Total: 6000}
		for i := range reconcilePage {
			page.Transactions = append(page.Transactions, coins.Transaction{Reference: fmt.Sprintf("0x%d-%d", p, i),
				ToAddress: "0xtreasury", Amount: "1", Timestamp: "2026-11-11T01:00:00Z"})
		}
		ledger.pages = append(ledger.pages, page)
	}
	tr := NewTreasuryReconcile(ledger, &fakeTreasuryStore{flags: map[string]string{}}, &fakePendingReconciler{}, "0xtreasury")
	if _, err := tr.Run(context.Background(), repository.JobState{Cursor: "2026-11-10T02:00:00Z"}); err == nil {
		t.Fatal("a scan stopped by the page cap reported success")
	}
	if len(ledger.filters) != 50 {
		t.Fatalf("pages read = %d, want the cap of 50", len(ledger.filters))
	}
}

// A store reference paid to any address but the pin never confirms an order.
func TestTreasuryReconcileChecksThePayee(t *testing.T) {
	const failedID = "0192f3a4-0000-7000-8000-000000000011"
	st := &fakeTreasuryStore{flags: map[string]string{}, orders: map[string]*repository.Order{
		failedID: {ID: failedID, Status: orders.Failed, Total: 90},
	}}
	ledger := &fakeLedger{pages: []*coins.TransactionPage{{Total: 1, Transactions: []coins.Transaction{
		{Reference: orders.PaymentReference(failedID), ToAddress: "0xelsewhere", Amount: "90", Timestamp: "2026-11-11T01:00:00Z"},
	}}}}
	tr := NewTreasuryReconcile(ledger, st, &fakePendingReconciler{}, "0xtreasury")
	if _, err := tr.Run(context.Background(), repository.JobState{}); err != nil {
		t.Fatal(err)
	}
	if len(st.late) != 0 {
		t.Fatalf("a payment to another address confirmed %v", st.late)
	}
}
