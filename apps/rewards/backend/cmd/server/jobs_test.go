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
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/jobs"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// jobStub is the repository the jobs run against: upload rows with a listing that fails (noting the cutoff it
// was asked for), and an outbox that holds one email.
type jobStub struct {
	cutoff  time.Time
	emails  []repository.OutboxEmail
	claimed int
	sent    []int64
}

func (f *jobStub) OrphanUploads(_ context.Context, cutoff time.Time, _ int) ([]repository.Upload, error) {
	f.cutoff = cutoff
	return nil, errors.New("db down")
}
func (f *jobStub) DeleteUpload(context.Context, string) error { return nil }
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
func (f *jobStub) DeleteSettledEmails(context.Context, time.Time, int) (int, error) {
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

func jobNames(list []jobs.Job) []string {
	names := make([]string, 0, len(list))
	for _, j := range list {
		names = append(names, j.Name)
	}
	return names
}

// The job table (backend-spec §9): email_outbox every 15 seconds, only when there is a sender (email is set up);
// evidence_cleanup hourly, only when evidence storage is set up, and running with EVIDENCE_ORPHAN_TTL. With
// neither set up there are no jobs.
func TestBackgroundJobs(t *testing.T) {
	logs := captureLogs(t)
	cfg := &Config{Evidence: EvidenceConfig{OrphanTTL: 6 * time.Hour}, PeopleOpsEmail: "people-ops@wso2.com"}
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
	deps := func(blobs *evidence.Client, sender notifications.Sender) jobDeps {
		return jobDeps{Repo: stub, Blobs: blobs, InstallID: install, Sender: sender,
			Common: notifications.Common{WebURL: "https://one.example", ContactEmail: cfg.PeopleOpsEmail}}
	}

	if got := backgroundJobs(cfg, deps(off, nil)); len(got) != 0 {
		t.Fatalf("with no storage and no sender there are jobs: %+v", got)
	}

	list := backgroundJobs(cfg, deps(off, mail))
	if got := jobNames(list); !slices.Equal(got, []string{"email_outbox"}) {
		t.Fatalf("with a sender and no storage: %v, want only email_outbox", got)
	}
	outbox := list[0]
	if outbox.Every != 15*time.Second || outbox.Daily != nil {
		t.Fatalf("email_outbox = %+v, want every 15 seconds", outbox)
	}
	if outbox.FirstAfter > 0 {
		t.Fatalf("email_outbox first run %v after the start, want the plain 15 seconds", outbox.FirstAfter)
	}
	// It runs the outbox: one queued email goes to its recipient, with the sender the job was given.
	stub.emails = []repository.OutboxEmail{{ID: 9, Template: notifications.TemplateClaimWaiting, To: "lead@wso2.com",
		Payload: []byte(`{"claimNo":"RW-0001","employeeName":"Sam","activityName":"Talk","coins":5,"approverKind":"LEAD"}`)}}
	if cursor, err := outbox.Run(context.Background(), repository.JobState{}); err != nil || cursor != "" {
		t.Fatalf("Run = %q, %v", cursor, err)
	}
	if stub.claimed != 1 || !slices.Equal(stub.sent, []int64{9}) || len(mail.to) != 1 || !slices.Equal(mail.to[0], []string{"lead@wso2.com"}) {
		t.Fatalf("claimed %d, sent %v, mailed %v; want the one email sent to its recipient", stub.claimed, stub.sent, mail.to)
	}
	// The run logged the email by id and template, and nothing of the address.
	if got := logs.String(); !strings.Contains(got, "msg=outbox_sent id=9 template=claim_waiting") || strings.Contains(got, "@") {
		t.Fatalf("log = %q, want the sent email by id and template and no address", got)
	}

	list = backgroundJobs(cfg, deps(emu, nil))
	if len(list) != 1 || list[0].Name != "evidence_cleanup" || list[0].Every != time.Hour || list[0].Daily != nil {
		t.Fatalf("jobs = %+v, want evidence_cleanup every hour", list)
	}
	// Stage redeploys more often than hourly, so the first run comes minutes after the start, not an hour.
	if first := list[0].FirstAfter; first <= 0 || first > 5*time.Minute {
		t.Fatalf("first run %v after the start, want a few minutes", first)
	}
	cursor, err := list[0].Run(context.Background(), repository.JobState{})
	if err == nil || cursor != "" {
		t.Fatalf("Run = %q, %v, want the store's failure and no cursor", cursor, err)
	}
	want := time.Now().Add(-(6*time.Hour + jobs.CleanupMargin))
	if d := stub.cutoff.Sub(want); d < -5*time.Second || d > 5*time.Second {
		t.Fatalf("cleanup cutoff = %v, want about %v: EVIDENCE_ORPHAN_TTL plus the margin", stub.cutoff, want)
	}

	if got := jobNames(backgroundJobs(cfg, deps(emu, mail))); !slices.Equal(got, []string{"email_outbox", "evidence_cleanup"}) {
		t.Fatalf("with both set up: %v, want email_outbox and evidence_cleanup", got)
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
