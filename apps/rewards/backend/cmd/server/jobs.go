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
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/jobs"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// simple adapts a job that keeps no cursor.
func simple(f func(ctx context.Context) error) func(context.Context, repository.JobState) (string, error) {
	return func(ctx context.Context, _ repository.JobState) (string, error) { return "", f(ctx) }
}

// firstCleanup is the wait before the cleanup's first run. Stage redeploys more often than hourly, so a replica
// would be replaced before an hourly tick ever came; the run a few minutes after the start still takes the job's
// lock, so replicas starting together do not all run it.
const firstCleanup = 2 * time.Minute

// backgroundJobs is the job table (backend-spec §9): one job, the evidence cleanup, hourly with its first run
// firstCleanup after the start. It exists only when evidence storage is set up, since without storage there are
// no uploads to clean. installID is the database's install id: the cleanup deletes only under its prefix.
func backgroundJobs(cfg *Config, store jobs.OrphanStore, blobs *evidence.Client, installID string) []jobs.Job {
	if blobs.Health() == evidence.HealthNotConfigured {
		return nil
	}
	return []jobs.Job{
		{Name: "evidence_cleanup", Every: time.Hour, FirstAfter: firstCleanup, Run: simple(jobs.EvidenceCleanup(store, blobs, installID, cfg.Evidence.OrphanTTL, time.Now))},
	}
}
