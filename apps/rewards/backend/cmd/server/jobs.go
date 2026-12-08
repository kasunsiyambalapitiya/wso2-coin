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
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// simple adapts a job that keeps no cursor.
func simple(f func(ctx context.Context) error) func(context.Context, repository.JobState) (string, error) {
	return func(ctx context.Context, _ repository.JobState) (string, error) { return "", f(ctx) }
}

// firstCleanup is the wait before the first run of an hourly job (the evidence cleanup and the outbox retention).
// Stage redeploys more often than hourly, so a replica would be replaced before an hourly tick ever came; the run a
// few minutes after the start still takes the job's lock, so replicas starting together do not all run it.
const firstCleanup = 2 * time.Minute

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

// jobStore is what the jobs read and write: the evidence cleanup's rows and the email outbox, to send from and to
// delete from (repository.Store).
type jobStore interface {
	jobs.OrphanStore
	jobs.OutboxStore
	jobs.RetentionStore
}

// jobDeps is what the jobs need: Repo the database, Blobs the evidence container, InstallID the database's install
// id (the cleanup deletes only under its prefix), Sender the email service (nil when email is not configured) and
// Common what the emails need besides their payload.
type jobDeps struct {
	Repo      jobStore
	Blobs     *evidence.Client
	InstallID string
	Sender    notifications.Sender
	Common    notifications.Common
}

// backgroundJobs is the job table (backend-spec §9):
//   - email_outbox, every 15 seconds, sends the queued emails; it exists only when there is a sender, that is, when
//     email is configured. While it is not, nothing is queued either, so nothing waits for it.
//   - email_outbox_retention, hourly with its first run firstCleanup after the start, deletes the SENT and FAILED
//     rows older than 30 days. It exists whenever jobs are on, with or without email: rows queued before email was
//     turned off still hold an address and a name, and the 30 days are a promise about them. It takes its own lock.
//   - evidence_cleanup, hourly with its first run firstCleanup after the start; it exists only when evidence
//     storage is set up, since without storage there are no uploads to clean.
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
		list = append(list, jobs.Job{Name: "evidence_cleanup", Every: time.Hour, FirstAfter: firstCleanup, Run: simple(cleanup)})
	}
	return list
}
