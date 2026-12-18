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

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/jobs"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/payout"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// jobStub is the repository the jobs run against: upload rows with a listing that fails (noting the cutoff it
// was asked for), an outbox that holds one email and notes the cutoff and limit of its retention delete, and the
// failing payments the digest reads, with the emails it queues.
type jobStub struct {
	cutoff       time.Time
	emails       []repository.OutboxEmail
	claimed      int
	sent         []int64
	pruneBefore  time.Time
	pruneLimit   int
	prunes       int
	expireBefore time.Time
	expireLimit  int
	expires      int
	failing      []repository.Payment
	failedAsked  []time.Time
	queued       []queuedEmail
	retainBefore time.Time
	retainLimit  int
	retained     []string // "claim id|days|cc" of each DeleteRetainedEvidence
}

type queuedEmail struct{ template, to, dedupe string }

func (f *jobStub) FailedPaymentsSince(_ context.Context, before time.Time) ([]repository.Payment, error) {
	f.failedAsked = append(f.failedAsked, before)
	return f.failing, nil
}
func (f *jobStub) QueueEmail(_ context.Context, template, to string, _ any, dedupe string) (bool, error) {
	f.queued = append(f.queued, queuedEmail{template, to, dedupe})
	return true, nil
}

// payStub is the payments store of the payout service: no payment is due, and it notes how many each of the retry
// job's claims asked for and the lease it asked them under.
type payStub struct {
	asked []int
	lease time.Duration
}

func (p *payStub) MarkPaid(context.Context, string, string) (*repository.Payment, error) {
	return nil, nil
}
func (p *payStub) MarkFailed(context.Context, string, string, *time.Time) (*repository.Payment, error) {
	return nil, nil
}
func (p *payStub) MarkHeld(context.Context, string, string, time.Time) (*repository.Payment, error) {
	return nil, nil
}
func (p *payStub) DuePayments(_ context.Context, _ time.Time, limit int, lease time.Duration) ([]repository.Payment, error) {
	p.asked, p.lease = append(p.asked, limit), lease
	return nil, nil
}

func (f *jobStub) OrphanUploads(_ context.Context, cutoff time.Time, _ int) ([]repository.Upload, error) {
	f.cutoff = cutoff
	return nil, errors.New("db down")
}
func (f *jobStub) DeleteUpload(context.Context, string) error { return nil }
func (f *jobStub) ClaimsPastRetention(_ context.Context, before time.Time, limit int) ([]repository.RetentionClaim, error) {
	f.retainBefore, f.retainLimit = before, limit
	return []repository.RetentionClaim{{ID: "c-1", ClaimNo: "RW-0001"}}, nil
}
func (f *jobStub) DeleteRetainedEvidence(_ context.Context, claimID string, days int, cc string) ([]string, error) {
	f.retained = append(f.retained, fmt.Sprintf("%s|%d|%s", claimID, days, cc))
	return nil, nil
}
func (f *jobStub) KnownBlobPaths(context.Context, []string) (map[string]bool, error) {
	return nil, nil
}
func (f *jobStub) ClaimDueEmails(context.Context) ([]repository.OutboxEmail, error) {
	f.claimed++
	return f.emails, nil
}
func (f *jobStub) EmailSent(_ context.Context, id int64) error {
	f.sent = append(f.sent, id)
	return nil
}
func (f *jobStub) EmailRetry(context.Context, int64, time.Time, string) error { return nil }
func (f *jobStub) EmailFailed(context.Context, int64, string) error           { return nil }
func (f *jobStub) ReleaseEmails(context.Context, []int64, time.Time) error    { return nil }
func (f *jobStub) SkipStaleEmail(context.Context, int64) (bool, error)        { return false, nil }
func (f *jobStub) DeleteSettledEmails(_ context.Context, before time.Time, limit int) (int, error) {
	f.prunes++
	f.pruneBefore, f.pruneLimit = before, limit
	return 0, nil
}
func (f *jobStub) DeleteUnsentEmails(_ context.Context, before time.Time, limit int) (int, error) {
	f.expires++
	f.expireBefore, f.expireLimit = before, limit
	return 0, nil
}

// mailer is a sender that keeps what it was asked to send.
type mailer struct{ to [][]string }

func (m *mailer) SendEmail(_ context.Context, to, _, _, _ []string, _, _ string, _ []notifications.EmailAttachment) error {
	m.to = append(m.to, to)
	return nil
}

// captureLogs keeps what the test logs, so the run's own lines (the outbox logs each email it sends) do not reach
// the test output.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// With email on and JOBS_ENABLED=false, every claim and rejection still queues an email (jobs can be on for one
// replica only, and that one sends them), but this replica sends none, and if no replica does they pile up and go out
// together when jobs are next turned on. Startup says so in one WARN, email_jobs_disabled, with no address. With email
// off nothing is queued, so there is nothing to say.
func TestEmailJobsDisabledWarning(t *testing.T) {
	logs := captureLogs(t)
	warnEmailJobsDisabled(nil) // email is off: no sender
	if logs.Len() != 0 {
		t.Fatalf("email is off, yet warned: %s", logs.String())
	}

	warnEmailJobsDisabled(&mailer{}) // email is on
	out := logs.String()
	if n := strings.Count(out, "\n"); n != 1 {
		t.Fatalf("%d log lines, want 1: %s", n, out)
	}
	for _, want := range []string{"level=WARN", "msg=email_jobs_disabled", "queued", "JOBS_ENABLED"} {
		if !strings.Contains(out, want) {
			t.Errorf("the warning lacks %q: %s", want, out)
		}
	}
	if strings.Contains(out, "@") {
		t.Errorf("the warning carries an address: %s", out)
	}
}

func jobNames(list []jobs.Job) []string {
	names := make([]string, 0, len(list))
	for _, j := range list {
		names = append(names, j.Name)
	}
	return names
}

// The job table (backend-spec §9): email_outbox every 15 seconds, only when there is a sender (email is set up);
// email_outbox_retention hourly, whenever jobs are on (rows already queued are deleted after 30 days, sent or not,
// even when email is later turned off, and a row holds an address and a name); evidence_cleanup and evidence_retention
// hourly, only when evidence storage is set up, running with EVIDENCE_ORPHAN_TTL and REWARDS_EVIDENCE_RETENTION_DAYS;
// and, whenever jobs are on, payment_retry every minute and payments_failed_digest daily at 03:00 UTC.
func TestBackgroundJobs(t *testing.T) {
	logs := captureLogs(t)
	cfg := &Config{Evidence: EvidenceConfig{OrphanTTL: 6 * time.Hour, RetentionDays: 45}, PeopleOpsEmail: "people-ops@example.com"}
	stub := &jobStub{}
	const install = "6ccd780c-baba-1026-9564-5b8c656024db"

	off, err := newEvidenceClient(EvidenceConfig{Container: "rewards-evidence"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	emu, err := newEvidenceClient(EvidenceConfig{
		AccountURL: "http://127.0.0.1:10000/devstoreaccount1", Container: "rewards-evidence", AccountKey: emulatorKey,
	}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	mail := &mailer{}
	pays := &payStub{}
	deps := func(blobs *evidence.Client, sender notifications.Sender) jobDeps {
		return jobDeps{Repo: stub, Blobs: blobs, InstallID: install, Sender: sender,
			Common: notifications.Common{WebURL: "https://one.example", ContactEmail: cfg.PeopleOpsEmail},
			Payer:  payout.New(pays, nil, nil, time.Now)}
	}
	payments := []string{"payment_retry", "payments_failed_digest"}

	// With neither a sender nor storage the retention is still there: only it.
	list := backgroundJobs(cfg, deps(off, nil))
	if got := jobNames(list); !slices.Equal(got, append([]string{"email_outbox_retention"}, payments...)) {
		t.Fatalf("with no storage and no sender: %v, want email_outbox_retention and the payment jobs", got)
	}
	retention := list[0]
	if retention.Every != time.Hour || retention.Daily != nil {
		t.Fatalf("email_outbox_retention = %+v, want every hour", retention)
	}
	// Stage redeploys more often than hourly, so like the cleanup its first run comes minutes after the start.
	if first := retention.FirstAfter; first <= 0 || first > 5*time.Minute {
		t.Fatalf("email_outbox_retention first run %v after the start, want a few minutes", first)
	}
	// It deletes the rows older than 30 days, settled and unsent, 500 of each a run, and nothing is sent or claimed by it.
	if cursor, err := retention.Run(context.Background(), repository.JobState{}); err != nil || cursor != "" {
		t.Fatalf("Run = %q, %v", cursor, err)
	}
	if want := time.Now().Add(-30 * 24 * time.Hour); stub.prunes != 1 || stub.pruneLimit != 500 || stub.pruneBefore.Sub(want).Abs() > 5*time.Second {
		t.Fatalf("pruned %d times before %v, limit %d; want once, before about %v, limit 500", stub.prunes, stub.pruneBefore, stub.pruneLimit, want)
	}
	if want := stub.pruneBefore.Add(-repository.OutboxLease); stub.expires != 1 || stub.expireLimit != 500 || !stub.expireBefore.Equal(want) {
		t.Fatalf("expired unsent rows %d times before %v, limit %d; want once, before %v (a lease before the settled cutoff), limit 500", stub.expires, stub.expireBefore, stub.expireLimit, want)
	}
	if stub.claimed != 0 {
		t.Fatalf("the retention claimed %d batches of emails, want none", stub.claimed)
	}

	list = backgroundJobs(cfg, deps(off, mail))
	if got := jobNames(list); !slices.Equal(got, append([]string{"email_outbox", "email_outbox_retention"}, payments...)) {
		t.Fatalf("with a sender and no storage: %v, want email_outbox, email_outbox_retention and the payment jobs", got)
	}
	outbox := list[0]
	if outbox.Every != 15*time.Second || outbox.Daily != nil {
		t.Fatalf("email_outbox = %+v, want every 15 seconds", outbox)
	}
	if outbox.FirstAfter > 0 {
		t.Fatalf("email_outbox first run %v after the start, want the plain 15 seconds", outbox.FirstAfter)
	}
	// It runs the outbox: one queued email goes to its recipient, with the sender the job was given. It does not
	// delete anything: the retention is a job of its own.
	stub.prunes, stub.expires = 0, 0
	stub.emails = []repository.OutboxEmail{{ID: 9, Template: notifications.TemplateClaimWaiting, To: "lead@example.com",
		Payload: []byte(`{"claimNo":"RW-0001","employeeName":"Sam","activityName":"Talk","coins":5,"approverKind":"LEAD"}`)}}
	if cursor, err := outbox.Run(context.Background(), repository.JobState{}); err != nil || cursor != "" {
		t.Fatalf("Run = %q, %v", cursor, err)
	}
	if stub.claimed != 1 || !slices.Equal(stub.sent, []int64{9}) || len(mail.to) != 1 || !slices.Equal(mail.to[0], []string{"lead@example.com"}) {
		t.Fatalf("claimed %d, sent %v, mailed %v; want the one email sent to its recipient", stub.claimed, stub.sent, mail.to)
	}
	if stub.prunes != 0 || stub.expires != 0 {
		t.Fatalf("the email_outbox run deleted settled rows %d times and unsent ones %d times, want none (email_outbox_retention does)", stub.prunes, stub.expires)
	}
	// The run logged the email by id and template, and nothing of the address.
	if got := logs.String(); !strings.Contains(got, "msg=outbox_sent id=9 template=claim_waiting") || strings.Contains(got, "@") {
		t.Fatalf("log = %q, want the sent email by id and template and no address", got)
	}

	list = backgroundJobs(cfg, deps(emu, nil))
	if got := jobNames(list); !slices.Equal(got, append([]string{"email_outbox_retention", "evidence_cleanup", "evidence_retention"}, payments...)) {
		t.Fatalf("with storage and no sender: %v, want email_outbox_retention, evidence_cleanup, evidence_retention and the payment jobs", got)
	}
	cleanup := list[1]
	if cleanup.Every != time.Hour || cleanup.Daily != nil {
		t.Fatalf("evidence_cleanup = %+v, want every hour", cleanup)
	}
	// Stage redeploys more often than hourly, so the first run comes minutes after the start, not an hour.
	if first := cleanup.FirstAfter; first <= 0 || first > 5*time.Minute {
		t.Fatalf("first run %v after the start, want a few minutes", first)
	}
	cursor, err := cleanup.Run(context.Background(), repository.JobState{})
	if err == nil || cursor != "" {
		t.Fatalf("Run = %q, %v, want the store's failure and no cursor", cursor, err)
	}
	want := time.Now().Add(-(6*time.Hour + jobs.CleanupMargin))
	if d := stub.cutoff.Sub(want); d < -5*time.Second || d > 5*time.Second {
		t.Fatalf("cleanup cutoff = %v, want about %v: EVIDENCE_ORPHAN_TTL plus the margin", stub.cutoff, want)
	}
	// evidence_retention runs hourly, its first run minutes after the start like the cleanup's. It asks for the claims
	// approved, rejected or withdrawn more than REWARDS_EVIDENCE_RETENTION_DAYS ago, 50 a run, and has their files
	// deleted with that number of days in the email and People Operations in CC.
	evRetention := list[2]
	if evRetention.Every != time.Hour || evRetention.Daily != nil {
		t.Fatalf("evidence_retention = %+v, want every hour", evRetention)
	}
	if first := evRetention.FirstAfter; first <= 0 || first > 5*time.Minute {
		t.Fatalf("evidence_retention first run %v after the start, want a few minutes", first)
	}
	if cursor, err := evRetention.Run(context.Background(), repository.JobState{}); err != nil || cursor != "" {
		t.Fatalf("evidence_retention Run = %q, %v", cursor, err)
	}
	if want := time.Now().Add(-45 * 24 * time.Hour); stub.retainBefore.Sub(want).Abs() > 5*time.Second || stub.retainLimit != 50 {
		t.Fatalf("evidence_retention asked for claims decided before %v, limit %d; want about %v, limit 50", stub.retainBefore, stub.retainLimit, want)
	}
	if !slices.Equal(stub.retained, []string{"c-1|45|people-ops@example.com"}) {
		t.Fatalf("evidence_retention deleted %v, want c-1 with 45 days and People Operations in CC", stub.retained)
	}

	both := backgroundJobs(cfg, deps(emu, mail))
	if got := jobNames(both); !slices.Equal(got, append([]string{"email_outbox", "email_outbox_retention", "evidence_cleanup", "evidence_retention"}, payments...)) {
		t.Fatalf("with both set up: %v, want email_outbox, email_outbox_retention, evidence_cleanup, evidence_retention and the payment jobs", got)
	}

	// payment_retry runs every 30 seconds, its first run 30 seconds after the start (an approval and a retry by hand
	// only make a payment due: this job pays it, so it has to come round well within a minute), and pays at most 10
	// due payments a run, leasing one at a time under the payout's lease (each attempt has the whole lease to itself).
	job := func(name string) jobs.Job {
		i := slices.IndexFunc(both, func(j jobs.Job) bool { return j.Name == name })
		if i < 0 {
			t.Fatalf("no %s job in %v", name, jobNames(both))
		}
		return both[i]
	}
	retry, digest := job("payment_retry"), job("payments_failed_digest")
	if retry.Every != 30*time.Second || retry.FirstAfter != 30*time.Second || retry.Daily != nil {
		t.Fatalf("payment_retry = %+v, want every 30 seconds with its first run 30 seconds after the start", retry)
	}
	if cursor, err := retry.Run(context.Background(), repository.JobState{}); err != nil || cursor != "" {
		t.Fatalf("payment_retry Run = %q, %v", cursor, err)
	}
	if !slices.Equal(pays.asked, []int{1}) || pays.lease != payout.Lease || paymentBatch != 10 {
		t.Fatalf("payment_retry asked for %v due payments under a lease of %v (batch %d), want one claim of 1 under %v and a batch of 10", pays.asked, pays.lease, paymentBatch, payout.Lease)
	}

	// payments_failed_digest runs daily at 03:00 UTC (checked on the minute tick the runner gives a daily job). It asks
	// for the payments failing since 24 hours ago, and queues one email to People Operations when there are any.
	if d := digest.Daily; d == nil || d.Hour != 3 || d.Minute != 0 || d.Loc != time.UTC || digest.Every != 0 {
		t.Fatalf("payments_failed_digest = %+v, want daily at 03:00 UTC", digest)
	}
	if cursor, err := digest.Run(context.Background(), repository.JobState{}); err != nil || cursor != "" || len(stub.queued) != 0 {
		t.Fatalf("payments_failed_digest Run with nothing failing = %q, %v, queued %v; want nothing queued", cursor, err, stub.queued)
	}
	since := time.Now().Add(-48 * time.Hour)
	stub.failing = []repository.Payment{{ClaimNo: "RW-0012", Amount: 5, FailureCode: "rejected", FailedSince: &since}}
	if _, err := digest.Run(context.Background(), repository.JobState{}); err != nil {
		t.Fatal(err)
	}
	if want := time.Now().Add(-24 * time.Hour); len(stub.failedAsked) != 2 || stub.failedAsked[1].Sub(want).Abs() > 5*time.Second {
		t.Fatalf("the digest asked for failures since %v, want about %v", stub.failedAsked, want)
	}
	if len(stub.queued) != 1 || stub.queued[0].template != notifications.TemplatePaymentsFailed || stub.queued[0].to != "people-ops@example.com" ||
		!strings.HasPrefix(stub.queued[0].dedupe, "payments_failed:") {
		t.Fatalf("queued %+v, want one payments_failed email to People Operations", stub.queued)
	}
	stub.failing, stub.queued = nil, nil
}

// Both payment jobs are there with no email and no storage, and a job's lock name (rewards:<16 hex>:job:<name>) is at
// most 64 characters, so a name has 35.
func TestPaymentJobsNeedNeitherEmailNorStorage(t *testing.T) {
	cfg := &Config{}
	off, err := newEvidenceClient(EvidenceConfig{Container: "rewards-evidence"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	list := backgroundJobs(cfg, jobDeps{Repo: &jobStub{}, Blobs: off, InstallID: "x", Payer: payout.New(&payStub{}, nil, nil, time.Now)})
	for _, name := range []string{"payment_retry", "payments_failed_digest"} {
		if !slices.Contains(jobNames(list), name) {
			t.Errorf("%s is missing with no email and no storage: %v", name, jobNames(list))
		}
	}
	for _, j := range list {
		if len(j.Name) > 35 {
			t.Errorf("job name %q has %d characters, want at most 35", j.Name, len(j.Name))
		}
	}
}

// With JOBS_ENABLED=false the retry job is off too, and it is the only thing that pays a payment, so the one startup WARN
// says so: jobs_disabled, that payouts are paused, and what that means for an approval and a retry by hand. It is one
// line and holds no address, name, wallet or balance.
func TestJobsDisabledWarning(t *testing.T) {
	logs := captureLogs(t)
	warnJobsDisabled()
	out := logs.String()
	if n := strings.Count(out, "\n"); n != 1 {
		t.Fatalf("%d log lines, want 1: %s", n, out)
	}
	for _, want := range []string{"level=WARN", "msg=jobs_disabled", "payouts are paused", "PENDING", "retry by hand only queues"} {
		if !strings.Contains(out, want) {
			t.Errorf("the warning lacks %q: %s", want, out)
		}
	}
	for _, private := range []string{"@", "0x", "example.com", "wso2.com"} {
		if strings.Contains(out, private) {
			t.Errorf("the warning carries %q: %s", private, out)
		}
	}
}

// JOBS_ENABLED goes through the same boolean reader as the other switches: unset is on, and a value that is
// not a boolean stops startup instead of leaving the jobs on.
func TestJobsEnabledSetting(t *testing.T) {
	for value, want := range map[string]bool{
		"": true, "true": true, "TRUE": true, "1": true, "yes": true,
		"false": false, "False": false, "0": false, "no": false,
	} {
		env := baseEnv()
		env["JOBS_ENABLED"] = value
		cfg, err := loadConfig(envFunc(env))
		if err != nil || cfg.JobsEnabled != want {
			t.Errorf("JOBS_ENABLED=%q: enabled = %v, err = %v; want %v", value, cfg != nil && cfg.JobsEnabled, err, want)
		}
	}
	env := baseEnv()
	env["JOBS_ENABLED"] = "maybe"
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "JOBS_ENABLED") {
		t.Errorf("JOBS_ENABLED=maybe: err = %v, want it named", err)
	}
}
