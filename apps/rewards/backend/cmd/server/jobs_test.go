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
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/jobs"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// failingOrphans is the upload rows with a listing that fails, and notes the cutoff it was asked for.
type failingOrphans struct{ cutoff time.Time }

func (f *failingOrphans) OrphanUploads(_ context.Context, cutoff time.Time, _ int) ([]repository.Upload, error) {
	f.cutoff = cutoff
	return nil, errors.New("db down")
}
func (f *failingOrphans) DeleteUpload(context.Context, string) error { return nil }
func (f *failingOrphans) KnownBlobPaths(context.Context, []string) (map[string]bool, error) {
	return nil, nil
}

// The job table (backend-spec §9): one job, evidence_cleanup, hourly, built only when evidence storage is set
// up, and running with EVIDENCE_ORPHAN_TTL.
func TestBackgroundJobs(t *testing.T) {
	cfg := &Config{Evidence: EvidenceConfig{OrphanTTL: 6 * time.Hour}}
	store := &failingOrphans{}

	off, err := newEvidenceClient(EvidenceConfig{Container: "rewards-evidence"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got := backgroundJobs(cfg, store, off, "6ccd780c-baba-1026-9564-5b8c656024db"); len(got) != 0 {
		t.Fatalf("with storage off there are jobs: %+v", got)
	}

	emu, err := newEvidenceClient(EvidenceConfig{
		AccountURL: "http://127.0.0.1:10000/devstoreaccount1", Container: "rewards-evidence", AccountKey: emulatorKey,
	}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	list := backgroundJobs(cfg, store, emu, "6ccd780c-baba-1026-9564-5b8c656024db")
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
	if d := store.cutoff.Sub(want); d < -5*time.Second || d > 5*time.Second {
		t.Fatalf("cleanup cutoff = %v, want about %v: EVIDENCE_ORPHAN_TTL plus the margin", store.cutoff, want)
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
