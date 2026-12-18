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
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

var evidenceRetentionNow = time.Date(2027, 6, 1, 9, 30, 0, 0, time.UTC)

// fakeRetentionStore is the claims past retention and their files. ops records every call in order, shared with
// fakeBlobs, so a test can check that a claim's rows go before its blobs.
type fakeRetentionStore struct {
	ops       *[]string
	due       []repository.RetentionClaim
	dueErr    error
	paths     map[string][]string // by claim id: the blob paths DeleteRetainedEvidence returns
	deleteErr map[string]error    // by claim id
	asked     []time.Time
	limits    []int
	days      []int
	cc        []string
}

func (f *fakeRetentionStore) ClaimsPastRetention(_ context.Context, reachedBefore time.Time, limit int) ([]repository.RetentionClaim, error) {
	*f.ops = append(*f.ops, "due")
	f.asked, f.limits = append(f.asked, reachedBefore), append(f.limits, limit)
	if f.dueErr != nil {
		return nil, f.dueErr
	}
	return f.due[:min(len(f.due), limit)], nil
}

func (f *fakeRetentionStore) DeleteRetainedEvidence(_ context.Context, claimID string, days int, cc string) ([]string, error) {
	*f.ops = append(*f.ops, "rows "+claimID)
	f.days, f.cc = append(f.days, days), append(f.cc, cc)
	if err := f.deleteErr[claimID]; err != nil {
		return nil, err
	}
	return f.paths[claimID], nil
}

func retentionClaim(n int) repository.RetentionClaim {
	return repository.RetentionClaim{ID: fmt.Sprintf("0192f3c4-0000-7000-8000-%012d", n), ClaimNo: fmt.Sprintf("RW-%04d", n)}
}

func retentionPath(claim, file int) string {
	return fmt.Sprintf("claims/%s/2027/03/0192f3c4-7d1e-7a40-9b2c-%06d%06d.pdf", testInstall, claim, file)
}

func newRetention(days int) (*fakeRetentionStore, *fakeBlobs, func(context.Context) error) {
	ops := &[]string{}
	s := &fakeRetentionStore{ops: ops, paths: map[string][]string{}, deleteErr: map[string]error{}}
	b := &fakeBlobs{ops: ops, deleteErr: map[string]error{}}
	return s, b, EvidenceRetention(s, b, days, peopleOps, func() time.Time { return evidenceRetentionNow })
}

// The job asks for the claims approved, rejected or withdrawn more than the retention ago, at most
// EvidenceRetentionBatch of them, and for each one has the store delete its rows (recording the deletion and queueing
// the email, copied to People Operations, with the number of days), then deletes its blobs. A claim's rows always go
// before its blobs.
func TestEvidenceRetention(t *testing.T) {
	captureLogs(t)
	store, _, run := newRetention(30)
	a, b, empty := retentionClaim(1), retentionClaim(2), retentionClaim(3)
	store.due = []repository.RetentionClaim{a, b, empty}
	store.paths[a.ID] = []string{retentionPath(1, 1), retentionPath(1, 2)}
	store.paths[b.ID] = []string{retentionPath(2, 1)}
	// empty: a second replica's run got there first, so the store finds no file and returns none.
	if err := run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := evidenceRetentionNow.Add(-30 * 24 * time.Hour); len(store.asked) != 1 || !store.asked[0].Equal(want) || store.limits[0] != EvidenceRetentionBatch || EvidenceRetentionBatch != 50 {
		t.Fatalf("asked for claims that reached their state before %v, limit %v (batch %d); want before %v, limit 50", store.asked, store.limits, EvidenceRetentionBatch, want)
	}
	want := []string{"due", "rows " + a.ID, "blob " + retentionPath(1, 1), "blob " + retentionPath(1, 2), "rows " + b.ID, "blob " + retentionPath(2, 1), "rows " + empty.ID}
	if !slices.Equal(*store.ops, want) {
		t.Fatalf("ops = %v, want %v", *store.ops, want)
	}
	if !slices.Equal(store.days, []int{30, 30, 30}) || !slices.Equal(store.cc, []string{peopleOps, peopleOps, peopleOps}) {
		t.Fatalf("days %v, copies %v; want 30 and People Operations for each claim", store.days, store.cc)
	}
}

// The setting decides the cutoff: a year's retention asks for the claims that reached their state more than 365 days ago.
func TestEvidenceRetentionDays(t *testing.T) {
	captureLogs(t)
	store, _, run := newRetention(365)
	if err := run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := evidenceRetentionNow.Add(-365 * 24 * time.Hour); !store.asked[0].Equal(want) {
		t.Fatalf("cutoff %v, want %v", store.asked[0], want)
	}
}

// A claim the store cannot clear, or a blob that cannot be deleted, does not stop the rest; the run then ends failed,
// so the job's saved status says so. A blob whose delete failed has no row any more, and the cleanup's sweep deletes
// it. The cause stays wrapped, for the runner's LogSafe.
func TestEvidenceRetentionFailures(t *testing.T) {
	logs := captureLogs(t)
	store, blobs, run := newRetention(30)
	a, b, c := retentionClaim(1), retentionClaim(2), retentionClaim(3)
	store.due = []repository.RetentionClaim{a, b, c}
	dbErr := &mysql.MySQLError{Number: 1205, Message: "Lock wait timeout exceeded; you@example.com"}
	store.deleteErr[a.ID] = dbErr
	store.paths[b.ID] = []string{retentionPath(2, 1), retentionPath(2, 2)}
	store.paths[c.ID] = []string{retentionPath(3, 1)}
	blobs.deleteErr[retentionPath(2, 1)] = errors.New("blob: 503")
	err := run(context.Background())
	if err == nil || !errors.Is(err, dbErr) {
		t.Fatalf("run = %v, want a failure wrapping the first cause", err)
	}
	if !slices.Equal(blobs.deleted, []string{retentionPath(2, 2), retentionPath(3, 1)}) {
		t.Fatalf("deleted %v, want the blobs that could be deleted", blobs.deleted)
	}
	out := logs.String()
	for _, want := range []string{"claimNo=RW-0001 err=\"mysql error 1205\"", "claimNo=RW-0002 blobsFailed=1", "claimsFailed=1", "blobsFailed=1", "blobsDeleted=2", "claimsDeleted=2"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log does not say %q: %s", want, out)
		}
	}

	store, _, run = newRetention(30)
	store.dueErr = errors.New("db down")
	if err := run(context.Background()); err == nil || !strings.Contains(err.Error(), "db down") {
		t.Fatalf("run with the claims unreadable = %v, want the store's failure", err)
	}
	if !slices.Equal(*store.ops, []string{"due"}) {
		t.Fatalf("ops = %v, want only the read", *store.ops)
	}
}

// The log carries claim numbers and counts only: never an address, a path, an upload id or a file name.
func TestEvidenceRetentionLogsClaimNumbersAndCountsOnly(t *testing.T) {
	logs := captureLogs(t)
	store, _, run := newRetention(30)
	a := retentionClaim(1)
	store.due = []repository.RetentionClaim{a}
	store.paths[a.ID] = []string{retentionPath(1, 1)}
	if err := run(context.Background()); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	for _, want := range []string{"msg=evidence_deleted claimNo=RW-0001 files=1", "msg=evidence_retention claims=1 claimsDeleted=1 claimsFailed=0 files=1 blobsDeleted=1 blobsFailed=0"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log does not say %q: %s", want, out)
		}
	}
	for _, leak := range []string{"claims/", "@", "0192f3c4", ".pdf"} {
		if strings.Contains(out, leak) {
			t.Errorf("the log carries %q: %s", leak, out)
		}
	}
}

// A run that was cancelled (a shutdown past its deadline) stops before the next claim and reports why.
func TestEvidenceRetentionStopsWhenCancelled(t *testing.T) {
	captureLogs(t)
	store, blobs, run := newRetention(30)
	store.due = []repository.RetentionClaim{retentionClaim(1), retentionClaim(2)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("run = %v, want the cancellation", err)
	}
	if !slices.Equal(*store.ops, []string{"due"}) || len(blobs.deleted) != 0 {
		t.Fatalf("ops %v, deleted %v after the cancel; want nothing but the read", *store.ops, blobs.deleted)
	}
}
