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
	"context"
	"log/slog"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/jobs"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/payout"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// simple adapts a job that keeps no cursor.
func simple(f func(ctx context.Context) error) func(context.Context, repository.JobState) (string, error) {
	return func(ctx context.Context, _ repository.JobState) (string, error) { return "", f(ctx) }
}

// firstCleanup is the wait before the first run of an hourly job (the evidence cleanup and retention, and the outbox
// retention).
// Stage redeploys more often than hourly, so a replica would be replaced before an hourly tick ever came; the run a
// few minutes after the start still takes the job's lock, so replicas starting together do not all run it.
const firstCleanup = 2 * time.Minute

// paymentInterval is how often payment_retry runs, and how long after the start it first does. It pays every payment an
// approval or a retry by hand made due, so it is what the approver and People Operations wait on: a due payment is
// picked up well within a minute.
const paymentInterval = 30 * time.Second

// paymentBatch is the most due payments one run of payment_retry pays. RunDue leases them one at a time, each for
// payout.Lease (2 minutes) and only when its turn comes, so the size of the batch does not decide whether a payment is
// paid under a lease that has ended; it only bounds how long one run lasts when transaction-service is slow (an attempt
// can take close to a minute). The job runs every 30 seconds, never twice at once (its lock), and payouts are low
// volume.
const paymentBatch = 10

// warnJobsDisabled is the one startup WARN of JOBS_ENABLED=false. The retry job is the only thing that pays a payment (an
// approval and a retry by hand only make one due), so with jobs off on every replica no payment is made: approvals stay
// PENDING and a retry by hand only queues, until a replica runs the jobs again, and then the next run pays them.
func warnJobsDisabled() {
	slog.Warn("jobs_disabled", "detail", "background jobs are off on this replica; payouts are paused: approved claims stay PENDING "+
		"and a retry by hand only queues, until jobs run on a replica again")
}

// warnEmailJobsDisabled is the startup WARN for email on while JOBS_ENABLED=false. Queueing does not depend on the
// jobs (they can be on for one replica only, and that replica sends what every replica queued), so a replica with
// them off still queues, and when no replica has them on nothing is sent and the emails wait; turning jobs on later
// sends all that waited at once. mailer is the email sender, nil when email is off, and then nothing is queued and
// nothing is said. The line holds no address.
func warnEmailJobsDisabled(mailer notifications.Sender) {
	if mailer == nil {
		return
	}
	slog.Warn("email_jobs_disabled", "detail", "email is on but background jobs are off on this replica: emails are queued and "+
		"this replica sends none; they wait until a replica runs the jobs (JOBS_ENABLED), and then all of them go out at once")
}

// jobStore is what the jobs read and write: the evidence cleanup's rows, the claims whose evidence is past the
// retention, the email outbox, to send from and to delete from, and the failing payments the digest reads
// (repository.Store).
type jobStore interface {
	jobs.OrphanStore
	jobs.EvidenceRetentionStore
	jobs.OutboxStore
	jobs.RetentionStore
	jobs.DigestStore
}

// jobDeps is what the jobs need: Repo the database, Blobs the evidence container, InstallID the database's install
// id (the cleanup deletes only under its prefix), Sender the email service (nil when email is not configured),
// Common what the emails need besides their payload and Payer the payout service the retry job runs (the only place a
// payment is paid).
type jobDeps struct {
	Repo      jobStore
	Blobs     *evidence.Client
	InstallID string
	Sender    notifications.Sender
	Common    notifications.Common
	Payer     *payout.Service
}

// backgroundJobs is the job table (backend-spec §9):
//   - email_outbox, every 15 seconds, sends the queued emails; it exists only when there is a sender, that is, when
//     email is configured. While it is not, nothing is queued either, so nothing waits for it.
//   - email_outbox_retention, hourly with its first run firstCleanup after the start, deletes the rows older than 30
//     days, SENT and FAILED ones and then PENDING ones (an email not sent in 30 days is dropped unsent; the sender
//     stops taking it at 30 days, repository.OutboxMaxAge). It exists
//     whenever jobs are on, with or without email: rows queued before email was turned off still hold an address and
//     a name, and the 30 days are a promise about them. It takes its own lock.
//   - evidence_cleanup, hourly with its first run firstCleanup after the start; it exists only when evidence
//     storage is set up, since without storage there are no uploads to clean.
//   - evidence_retention, hourly with its first run firstCleanup after the start, deletes the uploaded files of the
//     claims approved, rejected or withdrawn more than REWARDS_EVIDENCE_RETENTION_DAYS ago, at most
//     jobs.EvidenceRetentionBatch claims a run,
//     and queues the evidence_deleted email to each claimant with REWARDS_PEOPLE_OPS_EMAIL in CC (nothing is queued
//     while email is off; the files go all the same). Like the cleanup it exists only when evidence storage is set
//     up: without it there are no blobs to delete, and evidence_cleanup's sweep deletes a blob whose delete failed.
//   - payment_retry, every 30 seconds with its first run 30 seconds after the start, pays the payments that are due
//     (PENDING or FAILED with their next attempt come and no lease running), at most paymentBatch a run, one at a time.
//     An approval writes its payment due at once and a retry by hand only makes one due now, so this job is what pays
//     them, within the minute. It exists whenever jobs are on: a payment recorded by an approval has to be paid whether
//     or not email is set up.
//   - payments_failed_digest, daily at 03:00 UTC, queues one email to REWARDS_PEOPLE_OPS_EMAIL about the payments
//     that have been failing for a day (nothing without the address; nothing is queued while email is off).
//
// So there is always at least one job. A new job goes here and logs failures through apierror.LogSafe.
func backgroundJobs(cfg *Config, d jobDeps) []jobs.Job {
	var list []jobs.Job
	if d.Sender != nil {
		outbox := jobs.NewOutbox(d.Repo, d.Sender, d.Common, cfg.PeopleOpsEmail)
		list = append(list, jobs.Job{Name: "email_outbox", Every: 15 * time.Second, Run: simple(outbox.Run)})
	}
	retention := jobs.OutboxRetention(d.Repo, time.Now)
	list = append(list, jobs.Job{Name: "email_outbox_retention", Every: time.Hour, FirstAfter: firstCleanup, Run: simple(retention)})
	if d.Blobs.Health() != evidence.HealthNotConfigured {
		cleanup := jobs.EvidenceCleanup(d.Repo, d.Blobs, d.InstallID, cfg.Evidence.OrphanTTL, time.Now)
		evRetention := jobs.EvidenceRetention(d.Repo, d.Blobs, cfg.Evidence.RetentionDays, cfg.PeopleOpsEmail, time.Now)
		list = append(list,
			jobs.Job{Name: "evidence_cleanup", Every: time.Hour, FirstAfter: firstCleanup, Run: simple(cleanup)},
			jobs.Job{Name: "evidence_retention", Every: time.Hour, FirstAfter: firstCleanup, Run: simple(evRetention)})
	}
	list = append(list,
		jobs.Job{Name: "payment_retry", Every: paymentInterval, FirstAfter: paymentInterval, Run: simple(func(ctx context.Context) error {
			_, err := d.Payer.RunDue(ctx, paymentBatch)
			return err
		})},
		jobs.Job{Name: "payments_failed_digest", Daily: &jobs.Daily{Hour: 3, Loc: time.UTC},
			Run: simple(jobs.FailedPaymentsDigest(d.Repo, cfg.PeopleOpsEmail, time.Now))})
	return list
}
