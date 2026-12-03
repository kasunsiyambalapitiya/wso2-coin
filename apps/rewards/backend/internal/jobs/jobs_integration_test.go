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
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
)

// memBlobs is a container in memory: path to the time it last changed.
type memBlobs struct {
	mu    sync.Mutex
	blobs map[string]time.Time
}

func (m *memBlobs) put(path string, modified time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.blobs[path] = modified
}

func (m *memBlobs) Delete(_ context.Context, path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.blobs, path) // a blob already gone counts as deleted
	return nil
}

func (m *memBlobs) List(_ context.Context, prefix string) ([]evidence.StoredBlob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []evidence.StoredBlob
	for p, at := range m.blobs {
		if strings.HasPrefix(p, prefix) {
			out = append(out, evidence.StoredBlob{Path: p, Modified: at})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (m *memBlobs) paths() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.blobs))
	for p := range m.blobs {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// The whole job on MySQL, run by the runner under its lock: old unattached uploads lose blob and row, a stray
// old blob loses itself, and attached uploads, young ones and the blobs of both stay.
func TestEvidenceCleanupOnMySQL(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	s.UseLockPool(testdb.SecondPool(t, db))
	ctx := context.Background()
	if err := s.SyncCatalog(ctx, repository.CatalogSeed{
		Categories:    []repository.SeedCategory{{ID: "safety", Name: "Safety"}},
		Subcategories: []repository.SeedSubcategory{{ID: "fire", CategoryID: "safety", Name: "Fire"}},
		Activities: []repository.SeedActivity{{ID: "fire-marshal", SubcategoryID: "fire", Name: "Fire Marshal",
			Coins: 5, Approver: catalog.ApproverPeopleOps}},
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	blobs := &memBlobs{blobs: map[string]time.Time{}}
	mk := func(n int, age time.Duration) repository.Upload {
		id := uuid.NewString()
		u := repository.Upload{ID: id, OwnerEmail: "you@wso2.com", BlobPath: "claims/2027/03/" + id + ".pdf",
			FileName: "receipt.pdf", ContentType: "application/pdf", SizeBytes: int64(100 + n)}
		if err := s.CreateUpload(ctx, u); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE rw_evidence_files SET created_at = ? WHERE id = ?`, now.Add(-age), id); err != nil {
			t.Fatal(err)
		}
		blobs.put(u.BlobPath, now.Add(-age))
		return u
	}
	old1, old2 := mk(1, 48*time.Hour), mk(2, 30*time.Hour)
	inMargin := mk(3, 24*time.Hour+30*time.Minute) // past the TTL, inside the margin: stays this run
	young := mk(4, time.Hour)
	taken := mk(5, time.Hour)
	if _, err := s.InsertClaim(ctx, repository.NewClaim{
		UserEmail: "you@wso2.com", UserID: "u-1", ClientRequestID: uuid.NewString(), ActivityID: "fire-marshal",
		ActivityName: "Fire Marshal", CategoryName: "Safety", SubcategoryName: "Fire", Coins: 5,
		Approver: catalog.Resolved{Kind: catalog.ApproverPeopleOps}, DateCompleted: time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC),
		Note: "Did it.", WalletAddress: "0xAbC1",
	}, []string{taken.ID}, []string{"https://example.com/x"}, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE rw_evidence_files SET created_at = ? WHERE id = ?`, now.Add(-90*24*time.Hour), taken.ID); err != nil {
		t.Fatal(err)
	}
	blobs.put(taken.BlobPath, now.Add(-90*24*time.Hour))
	strayPath := "claims/2027/03/" + uuid.NewString() + ".png"
	blobs.put(strayPath, now.Add(-72*time.Hour))
	recentStray := "claims/2027/03/" + uuid.NewString() + ".png" // an upload in flight: its row is about to be written
	blobs.put(recentStray, now.Add(-time.Minute))

	job := Job{Name: "evidence_cleanup", Every: time.Hour, Run: func(ctx context.Context, _ repository.JobState) (string, error) {
		return "", EvidenceCleanup(s, blobs, 24*time.Hour, time.Now)(ctx)
	}}
	NewRunner(s).tick(ctx, job)

	var rows []string
	r, err := db.Query(`SELECT id FROM rw_evidence_files ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		var id string
		if err := r.Scan(&id); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, id)
	}
	_ = r.Close()
	wantRows := []string{inMargin.ID, young.ID, taken.ID}
	slices.Sort(wantRows)
	if !slices.Equal(rows, wantRows) {
		t.Fatalf("rows left = %v, want %v", rows, wantRows)
	}
	wantBlobs := []string{inMargin.BlobPath, young.BlobPath, taken.BlobPath, recentStray}
	slices.Sort(wantBlobs)
	if got := blobs.paths(); !slices.Equal(got, wantBlobs) {
		t.Fatalf("blobs left = %v, want %v", got, wantBlobs)
	}
	for _, gone := range []string{old1.BlobPath, old2.BlobPath, strayPath} {
		if slices.Contains(blobs.paths(), gone) {
			t.Errorf("%s is still stored", gone)
		}
	}
	st, err := s.GetJobState(ctx, "evidence_cleanup")
	if err != nil || st.Status != "ok" || st.LastRunAt == nil {
		t.Fatalf("job state = %+v, %v", st, err)
	}
}
