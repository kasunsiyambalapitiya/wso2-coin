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
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
)

// maxWaiting is the waiting cap the claims of these tests are sent under: REWARDS_MAX_WAITING_CLAIMS' default, which no
// test here comes near.
const maxWaiting = 20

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

// installID is the test database's install id, as the server reads it at startup.
func installID(t *testing.T, s *repository.Store) string {
	t.Helper()
	id, err := s.InstallID(context.Background())
	if err != nil || !evidence.ValidInstallID(id) {
		t.Fatalf("install id = %q, %v", id, err)
	}
	return id
}

// fireMarshal is the one activity the job tests send claims for.
var fireMarshal = repository.CatalogSeed{
	Categories:    []repository.SeedCategory{{ID: "safety", Name: "Safety"}},
	Subcategories: []repository.SeedSubcategory{{ID: "fire", CategoryID: "safety", Name: "Fire"}},
	Activities: []repository.SeedActivity{{ID: "fire-marshal", SubcategoryID: "fire", Name: "Fire Marshal",
		Coins: 5, Approver: catalog.ApproverPeopleOps}},
}

// Two databases pointed at one container (copied settings, or a database recreated next to an old container):
// each database's job deletes only under its own claims/{installId}/, so neither touches the other's files,
// not even a claim's file, which the other database has no row for.
func TestEvidenceCleanupKeepsToItsOwnDatabase(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	blobs := &memBlobs{blobs: map[string]time.Time{}}
	type env struct {
		db                     *sql.DB
		s                      *repository.Store
		install                string
		orphan, claimed, stray string
	}
	setUp := func() env {
		db := testdb.Open(t)
		s := repository.New(db)
		s.UseLockPool(testdb.SecondPool(t, db))
		if err := s.SyncCatalog(ctx, fireMarshal); err != nil {
			t.Fatal(err)
		}
		e := env{db: db, s: s, install: installID(t, s)}
		mk := func() repository.Upload {
			id := uuid.NewString()
			u := repository.Upload{ID: id, OwnerEmail: "you@example.com", BlobPath: evidence.BlobPath(e.install, id, "pdf", now),
				FileName: "receipt.pdf", ContentType: "application/pdf", SizeBytes: 100}
			if err := s.CreateUpload(ctx, u); err != nil {
				t.Fatal(err)
			}
			return u
		}
		orphan, claimed := mk(), mk()
		if _, err := s.InsertClaim(ctx, repository.NewClaim{
			UserEmail: "you@example.com", UserID: "u-1", ClientRequestID: uuid.NewString(), ActivityID: "fire-marshal",
			ActivityName: "Fire Marshal", CategoryName: "Safety", SubcategoryName: "Fire", Coins: 5,
			Approver: catalog.Resolved{Kind: catalog.ApproverPeopleOps}, DateCompleted: time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC),
			Note: "Did it.", WalletAddress: "0xAbC1", MaxWaiting: maxWaiting,
		}, []string{claimed.ID}, nil, 24*time.Hour); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE rw_evidence_files SET created_at = ?`, now.Add(-90*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		e.orphan, e.claimed = orphan.BlobPath, claimed.BlobPath
		e.stray = evidence.BlobPath(e.install, uuid.NewString(), "png", now)
		for _, p := range []string{e.orphan, e.claimed, e.stray} {
			blobs.put(p, now.Add(-90*24*time.Hour))
		}
		return e
	}
	a, b := setUp(), setUp()
	if a.install == b.install {
		t.Fatalf("two databases share the install id %s", a.install)
	}
	run := func(e env) {
		t.Helper()
		if err := EvidenceCleanup(e.s, blobs, e.install, 24*time.Hour, time.Now)(ctx); err != nil {
			t.Fatal(err)
		}
	}

	run(a)
	want := []string{a.claimed, b.orphan, b.claimed, b.stray}
	slices.Sort(want)
	if got := blobs.paths(); !slices.Equal(got, want) {
		t.Fatalf("after A's run, blobs = %v\nwant %v: A deletes its own orphan and stray, and nothing of B's", got, want)
	}
	run(b)
	want = []string{a.claimed, b.claimed}
	slices.Sort(want)
	if got := blobs.paths(); !slices.Equal(got, want) {
		t.Fatalf("after B's run, blobs = %v\nwant %v: only the two claims' files are left", got, want)
	}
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

	install := installID(t, s)
	now := time.Now().UTC()
	blobs := &memBlobs{blobs: map[string]time.Time{}}
	mk := func(n int, age time.Duration) repository.Upload {
		id := uuid.NewString()
		u := repository.Upload{ID: id, OwnerEmail: "you@example.com", BlobPath: evidence.BlobPath(install, id, "pdf", now),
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
		UserEmail: "you@example.com", UserID: "u-1", ClientRequestID: uuid.NewString(), ActivityID: "fire-marshal",
		ActivityName: "Fire Marshal", CategoryName: "Safety", SubcategoryName: "Fire", Coins: 5,
		Approver: catalog.Resolved{Kind: catalog.ApproverPeopleOps}, DateCompleted: time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC),
		Note: "Did it.", WalletAddress: "0xAbC1", MaxWaiting: maxWaiting,
	}, []string{taken.ID}, []string{"https://example.com/x"}, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE rw_evidence_files SET created_at = ? WHERE id = ?`, now.Add(-90*24*time.Hour), taken.ID); err != nil {
		t.Fatal(err)
	}
	blobs.put(taken.BlobPath, now.Add(-90*24*time.Hour))
	strayPath := evidence.BlobPath(install, uuid.NewString(), "png", now)
	blobs.put(strayPath, now.Add(-72*time.Hour))
	recentStray := evidence.BlobPath(install, uuid.NewString(), "png", now) // an upload in flight: its row is about to be written
	blobs.put(recentStray, now.Add(-time.Minute))

	job := Job{Name: "evidence_cleanup", Every: time.Hour, Run: func(ctx context.Context, _ repository.JobState) (string, error) {
		return "", EvidenceCleanup(s, blobs, install, 24*time.Hour, time.Now)(ctx)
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

// attachingStore is the real store, except that a claim takes the upload at the moment the job has chosen it:
// the claim is sent by a replica whose EVIDENCE_ORPHAN_TTL is longer than the job's (72 h against 24 h, as in a
// rolling deploy that raises it). The job's cutoff no longer protects the upload.
type attachingStore struct {
	*repository.Store
	attach func(uploadID string)
}

func (a attachingStore) OrphanUploads(ctx context.Context, cutoff time.Time, limit int) ([]repository.Upload, error) {
	ups, err := a.Store.OrphanUploads(ctx, cutoff, limit)
	for _, u := range ups {
		a.attach(u.ID)
	}
	return ups, err
}

// When a claim takes an upload after the job chose it, the row delete finds the row attached before any blob is
// touched, so the claim keeps its file. The job still says so: the row and the blob stay, the log names the
// upload id, and the job's saved status is failed, so the TTL mismatch is seen.
func TestEvidenceCleanupSaysSoWhenAClaimTakesAnUpload(t *testing.T) {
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
	install := installID(t, s)
	now := time.Now().UTC()
	blobs := &memBlobs{blobs: map[string]time.Time{}}
	id := uuid.NewString()
	u := repository.Upload{ID: id, OwnerEmail: "you@example.com", BlobPath: evidence.BlobPath(install, id, "pdf", now),
		FileName: "receipt.pdf", ContentType: "application/pdf", SizeBytes: 100}
	if err := s.CreateUpload(ctx, u); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE rw_evidence_files SET created_at = ? WHERE id = ?`, now.Add(-30*time.Hour), id); err != nil {
		t.Fatal(err)
	}
	blobs.put(u.BlobPath, now.Add(-30*time.Hour))

	store := attachingStore{Store: s, attach: func(uploadID string) {
		if _, err := s.InsertClaim(ctx, repository.NewClaim{
			UserEmail: "you@example.com", UserID: "u-1", ClientRequestID: uuid.NewString(), ActivityID: "fire-marshal",
			ActivityName: "Fire Marshal", CategoryName: "Safety", SubcategoryName: "Fire", Coins: 5,
			Approver: catalog.Resolved{Kind: catalog.ApproverPeopleOps}, DateCompleted: time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC),
			Note: "Did it.", WalletAddress: "0xAbC1", MaxWaiting: maxWaiting,
		}, []string{uploadID}, []string{"https://example.com/x"}, 72*time.Hour); err != nil {
			t.Errorf("the other replica's send: %v", err)
		}
	}}
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	job := Job{Name: "evidence_cleanup", Every: time.Hour, Run: func(ctx context.Context, _ repository.JobState) (string, error) {
		return "", EvidenceCleanup(store, blobs, install, 24*time.Hour, time.Now)(ctx)
	}}
	NewRunner(s).tick(ctx, job)

	var claimID sql.NullString
	if err := db.QueryRow(`SELECT claim_id FROM rw_evidence_files WHERE id = ?`, id).Scan(&claimID); err != nil || !claimID.Valid {
		t.Fatalf("the attached row = %v, %v: it must stay with its claim", claimID, err)
	}
	if !slices.Contains(blobs.paths(), u.BlobPath) {
		t.Fatal("the attached upload's blob was deleted: the claim lost its file")
	}
	out := logs.String()
	for _, want := range []string{"level=WARN", "its file is kept", "uploadID=" + id, "rowsAttached=1", "rowsDeleted=0", "status=failed"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	st, err := s.GetJobState(ctx, "evidence_cleanup")
	if err != nil || st.Status != "failed" {
		t.Fatalf("job state = %+v, %v; want failed", st, err)
	}
}

// The outbox and its retention on MySQL. The sender job sends what is due and deletes nothing. The retention job,
// run through the runner and its MySQL lock, deletes the rows created more than 30 days ago (500 settled and 500
// unsent a run), PENDING ones included (TM-11). A row of 29 days stays, settled or PENDING.
func TestOutboxRetentionOnMySQL(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	s.EnableEmail()
	s.UseLockPool(testdb.SecondPool(t, db))
	ctx := context.Background()

	queue := func(key string) int64 {
		t.Helper()
		if _, err := s.QueueEmail(ctx, notifications.TemplateClaimWaiting, key+"@example.com", notifications.ClaimWaitingEmail{ClaimNo: "RW-0001", ApproverKind: "LEAD"}, key); err != nil {
			t.Fatal(err)
		}
		var id int64
		if err := db.QueryRow(`SELECT id FROM rw_email_outbox WHERE dedupe_key = ?`, key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	day := 24 * time.Hour
	settle := func(id int64, status string, age time.Duration) {
		t.Helper()
		if _, err := db.Exec(`UPDATE rw_email_outbox SET status = ?, created_at = ?, next_attempt_at = ? WHERE id = ?`,
			status, time.Now().UTC().Add(-age), time.Now().UTC().Add(-age), id); err != nil {
			t.Fatal(err)
		}
	}
	oldSent, oldFailed, recentSent, recentFailed := queue("old-sent"), queue("old-failed"), queue("recent-sent"), queue("recent-failed")
	oldPending, recentPending := queue("old-pending"), queue("recent-pending")
	settle(oldSent, "SENT", 31*day)
	settle(oldFailed, "FAILED", 40*day)
	settle(recentSent, "SENT", 29*day)
	settle(recentFailed, "FAILED", 29*day)
	if _, err := db.Exec(`UPDATE rw_email_outbox SET created_at = ?, next_attempt_at = ? WHERE id = ?`,
		time.Now().UTC().Add(-60*day), time.Now().UTC().Add(time.Hour), oldPending); err != nil { // old, but not due yet
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE rw_email_outbox SET created_at = ?, next_attempt_at = ? WHERE id = ?`,
		time.Now().UTC().Add(-29*day), time.Now().UTC().Add(time.Hour), recentPending); err != nil { // recent, not due yet
		t.Fatal(err)
	}
	// Due, but queued 31 days ago: stale, so the sender never takes it (security review TM-11).
	stalePending := queue("stale-pending")
	if _, err := db.Exec(`UPDATE rw_email_outbox SET created_at = ?, next_attempt_at = '2000-01-01 00:00:00' WHERE id = ?`,
		time.Now().UTC().Add(-31*day), stalePending); err != nil {
		t.Fatal(err)
	}
	due := queue("due")
	if _, err := db.Exec(`UPDATE rw_email_outbox SET next_attempt_at = '2000-01-01 00:00:00' WHERE id = ?`, due); err != nil { // due whatever the clocks say
		t.Fatal(err)
	}
	left := func() []int64 {
		t.Helper()
		var ids []int64
		rows, err := db.Query(`SELECT id FROM rw_email_outbox ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		return ids
	}
	captureLogs(t)

	// The sender job sends the due email, not the stale one, and deletes nothing, however old a settled row is.
	sender := &sentTo{}
	if err := NewOutbox(s, sender, notifications.Common{WebURL: "https://one.example"}, "").Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sender.to) != 1 || sender.to[0] != "due@example.com" {
		t.Fatalf("sent to %v, want only the due email (never the stale one)", sender.to)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM rw_email_outbox WHERE id = ?`, due).Scan(&status); err != nil || status != "SENT" {
		t.Fatalf("the due email is %q, %v; want SENT", status, err)
	}
	if err := db.QueryRow(`SELECT status FROM rw_email_outbox WHERE id = ?`, stalePending).Scan(&status); err != nil || status != "PENDING" {
		t.Fatalf("the stale email is %q, %v; want PENDING, untouched", status, err)
	}
	if want := []int64{oldSent, oldFailed, recentSent, recentFailed, oldPending, recentPending, stalePending, due}; !slices.Equal(left(), want) {
		t.Fatalf("after the sender job: rows %v, want all of %v: it deletes nothing", left(), want)
	}

	// The retention job, through the runner under its own lock, deletes the two old settled rows and the two old
	// unsent ones.
	job := Job{Name: "email_outbox_retention", Every: time.Hour, Run: func(ctx context.Context, _ repository.JobState) (string, error) {
		return "", OutboxRetention(s, time.Now)(ctx)
	}}
	NewRunner(s).tick(ctx, job)
	if want := []int64{recentSent, recentFailed, recentPending, due}; !slices.Equal(left(), want) {
		t.Fatalf("rows left %v, want %v: the two old settled rows and the two old unsent ones are gone", left(), want)
	}
	if st, err := s.GetJobState(ctx, "email_outbox_retention"); err != nil || st.Status != "ok" || st.LastRunAt == nil {
		t.Fatalf("job state = %+v, %v; want ok with a run time", st, err)
	}
}

// A run that stops before the lease ends hands the rows it never tried back with the attempt the lease counted,
// so they keep their retry budget and are due at once; the rows it did send are SENT. (Without the hand-back a
// service that hangs would use up the six tries of emails that were never sent.)
func TestOutboxJobHandsBackRowsItNeverTriedOnMySQL(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	s.EnableEmail()
	ctx := context.Background()
	for i := range 5 {
		key := "claim_waiting:" + string(rune('a'+i))
		if _, err := s.QueueEmail(ctx, notifications.TemplateClaimWaiting, "lead@example.com", notifications.ClaimWaitingEmail{ClaimNo: "RW-0001", ApproverKind: "LEAD"}, key); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE rw_email_outbox SET next_attempt_at = '2000-01-01 00:00:00'`); err != nil { // due whatever the clocks say
		t.Fatal(err)
	}
	captureLogs(t)

	clock := time.Now()
	sender := &slowSender{onSend: func() { clock = clock.Add(90 * time.Second) }} // a slow email service
	job := NewOutbox(s, sender, notifications.Common{WebURL: "https://one.example"}, "")
	job.now = func() time.Time { return clock }
	if err := job.Run(ctx); err != nil {
		t.Fatal(err)
	}
	// Sends start at 0, 90 and 180 s; the cut is at 4 minutes, so the 4th and 5th rows are left.
	if sender.n != 3 {
		t.Fatalf("%d sends, want 3 before the cut", sender.n)
	}
	// Due by the clock of the process that claims (the store's), not the database server's, as the claim compares them.
	rows, err := db.Query(`SELECT status, attempts, next_attempt_at <= ? FROM rw_email_outbox ORDER BY id`, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type row struct {
		status   string
		attempts int
		due      bool
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.status, &r.attempts, &r.due); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	// The three sent rows keep the attempt their send used; the two never tried have none, and are due now.
	want := []row{{"SENT", 1, false}, {"SENT", 1, false}, {"SENT", 1, false}, {"PENDING", 0, true}, {"PENDING", 0, true}}
	for i := range want {
		if i >= len(got) || got[i].status != want[i].status || got[i].attempts != want[i].attempts || (want[i].status == "PENDING" && !got[i].due) {
			t.Fatalf("rows = %+v, want %+v", got, want)
		}
	}
}

// slowSender is an email service that counts its sends and runs onSend after each.
type slowSender struct {
	n      int
	onSend func()
}

func (m *slowSender) SendEmail(context.Context, []string, []string, []string, []string, string, string, []notifications.EmailAttachment) error {
	m.n++
	m.onSend()
	return nil
}

// sentTo is a sender that keeps the recipients of what it was asked to send.
type sentTo struct{ to []string }

func (m *sentTo) SendEmail(_ context.Context, to, _, _, _ []string, _, _ string, _ []notifications.EmailAttachment) error {
	m.to = append(m.to, to...)
	return nil
}

// failedClaim sends a claim for the job tests, approves it and fails its payment with code; its current run of failures
// is set to have begun at since (the clock of the store is not the test's to move).
func failedClaim(t *testing.T, s *repository.Store, db *sql.DB, code string, since time.Time) *repository.Payment {
	t.Helper()
	ctx := context.Background()
	c, err := s.InsertClaim(ctx, repository.NewClaim{
		UserEmail: "sam@example.com", UserID: "u-1", ClientRequestID: uuid.NewString(), ActivityID: "fire-marshal",
		ActivityName: "Fire Marshal", CategoryName: "Safety", SubcategoryName: "Fire", Coins: 5,
		Approver: catalog.Resolved{Kind: catalog.ApproverPeopleOps}, DateCompleted: time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC),
		Note: "Did it.", WalletAddress: "0xAbC1", MaxWaiting: maxWaiting,
	}, nil, nil, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	approved, err := s.ApproveClaim(ctx, c.ID, c.Version, repository.Decider{Email: "po@example.com", Name: "Pat Ops"}, "rewards:claim:"+c.ID)
	if err != nil {
		t.Fatal(err)
	}
	p := approved.Payment
	if code == "" {
		return p
	}
	if _, err := s.MarkFailed(ctx, p.ClaimID, code, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE rw_payments SET failed_since = ? WHERE claim_id = ?`, since.UTC(), p.ClaimID); err != nil {
		t.Fatal(err)
	}
	return p
}

// The failed-payments digest on MySQL: only payments that have been failing for 24 hours (to the second) are in it; one
// email a day, whatever the number of runs; none for no such payment, or without an address to send to.
func TestFailedDigest(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	s.EnableEmail()
	ctx := context.Background()
	captureLogs(t)
	if err := s.SyncCatalog(ctx, fireMarshal); err != nil {
		t.Fatal(err)
	}
	type digest struct {
		to, dedupe string
		items      []notifications.FailedPayment
		raw        string
	}
	digests := func() []digest {
		t.Helper()
		rows, err := db.Query(`SELECT to_email, dedupe_key, CAST(payload_json AS CHAR) FROM rw_email_outbox WHERE template = 'payments_failed' ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []digest
		for rows.Next() {
			var d digest
			if err := rows.Scan(&d.to, &d.dedupe, &d.raw); err != nil {
				t.Fatal(err)
			}
			var payload notifications.PaymentsFailedDigest
			if err := json.Unmarshal([]byte(d.raw), &payload); err != nil {
				t.Fatal(err)
			}
			d.items = payload.Items
			out = append(out, d)
		}
		return out
	}
	claimNos := func(d digest) []string {
		var out []string
		for _, it := range d.items {
			out = append(out, it.ClaimNo)
		}
		return out
	}
	now := time.Date(2027, 3, 5, 3, 0, 0, 0, time.UTC)
	run := func(to string, clock time.Time) {
		t.Helper()
		if err := FailedPaymentsDigest(s, to, func() time.Time { return clock })(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// No payment at all, then a payment that is PENDING and one that failed an hour ago: nothing is queued.
	run("po@example.com", now)
	failedClaim(t, s, db, "", time.Time{})
	recent := failedClaim(t, s, db, "service_unavailable", now.Add(-time.Hour))
	run("po@example.com", now)
	if got := digests(); len(got) != 0 {
		t.Fatalf("a digest was queued with nothing failing for a day: %+v", got)
	}

	// One payment failing for 30 hours, one for exactly a day, one for a minute short of a day, and one that failed
	// for 50 hours and was paid since (it is no longer failing).
	old := failedClaim(t, s, db, "insufficient_funds", now.Add(-30*time.Hour))
	exactly := failedClaim(t, s, db, "wallet_not_found", now.Add(-24*time.Hour))
	almost := failedClaim(t, s, db, "rejected", now.Add(-24*time.Hour+time.Minute))
	paid := failedClaim(t, s, db, "service_unavailable", now.Add(-50*time.Hour))
	if _, err := s.MarkPaid(ctx, paid.ClaimID, "0xTreasury"); err != nil {
		t.Fatal(err)
	}

	run("", now) // nobody to tell
	if got := digests(); len(got) != 0 {
		t.Fatalf("a digest was queued with no recipient: %+v", got)
	}
	run("po@example.com", now)
	got := digests()
	if len(got) != 1 {
		t.Fatalf("%d digests, want 1: %+v", len(got), got)
	}
	// The longest-failing first, then the one of exactly a day; not the recent, the almost, or the paid.
	if d := got[0]; d.to != "po@example.com" || d.dedupe != "payments_failed:2027-03-05" || !slices.Equal(claimNos(d), []string{old.ClaimNo, exactly.ClaimNo}) {
		t.Fatalf("digest = %+v, want to po@example.com, dedupe payments_failed:2027-03-05, claims %s and %s", got[0], old.ClaimNo, exactly.ClaimNo)
	}
	if it := got[0].items[0]; it.Coins != 5 || it.FailureCode != "insufficient_funds" || !it.FailedSince.Equal(now.Add(-30*time.Hour)) {
		t.Errorf("first line = %+v", it)
	}
	if strings.Contains(got[0].raw, "0xAbC1") || strings.Contains(got[0].raw, "sam@example.com") || strings.Contains(got[0].raw, "Sam") {
		t.Errorf("the payload names the claimant or the wallet: %s", got[0].raw)
	}

	// Another run the same day queues nothing more, however the clock moved; the next day's does, and by then the
	// payment that was a minute short of a day is in it.
	run("po@example.com", now)
	run("po@example.com", now.Add(time.Minute))
	run("po@example.com", now.Add(10*time.Hour))
	if n := len(digests()); n != 1 {
		t.Fatalf("%d digests after more runs on the same day, want 1", n)
	}
	run("po@example.com", now.Add(24*time.Hour))
	got = digests()
	if len(got) != 2 || got[1].dedupe != "payments_failed:2027-03-06" ||
		!slices.Equal(claimNos(got[1]), []string{old.ClaimNo, exactly.ClaimNo, almost.ClaimNo, recent.ClaimNo}) {
		t.Fatalf("digests = %+v, want a second for the next day with all four failing payments (oldest first)", got)
	}
}

// The same, end to end on MySQL: a claim that was withdrawn while its email waited (an outage) gets no email, its row
// is settled FAILED with the reason, and the email of a claim that still waits goes out as usual.
func TestOutboxJobSkipsTheWaitingEmailOfAWithdrawnClaimOnMySQL(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	s.EnableEmail()
	ctx := context.Background()
	if err := s.SyncCatalog(ctx, fireMarshal); err != nil {
		t.Fatal(err)
	}
	send := func(email string) *repository.Claim {
		t.Helper()
		c, err := s.InsertClaim(ctx, repository.NewClaim{
			UserEmail: email, UserID: "u-" + email, UserName: "Sam Fernando", ClientRequestID: uuid.NewString(), ActivityID: "fire-marshal",
			ActivityName: "Fire Marshal", CategoryName: "Safety", SubcategoryName: "Fire", Coins: 5,
			Approver: catalog.Resolved{Kind: catalog.ApproverPeopleOps}, NotifyTo: "people-ops@example.com",
			DateCompleted: time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC), Note: "Did it.", WalletAddress: "0xAbC1", MaxWaiting: maxWaiting,
		}, nil, []string{"https://example.com/x"}, 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	withdrawn, waiting := send("sam@example.com"), send("kim@example.com")
	if _, err := s.WithdrawClaim(ctx, "sam@example.com", withdrawn.ClaimNo, "Sam Fernando"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE rw_email_outbox SET next_attempt_at = '2000-01-01 00:00:00'`); err != nil { // due whatever the clocks say
		t.Fatal(err)
	}
	captureLogs(t)

	sender := &sentTo{}
	if err := NewOutbox(s, sender, notifications.Common{WebURL: "https://one.example"}, "").Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sender.to) != 1 {
		t.Fatalf("%d emails sent, want 1: the withdrawn claim's is skipped", len(sender.to))
	}
	state := func(c *repository.Claim) (status, reason string) {
		t.Helper()
		var r sql.NullString
		if err := db.QueryRow(`SELECT status, last_error FROM rw_email_outbox WHERE dedupe_key = ?`, "claim_waiting:"+c.ID).Scan(&status, &r); err != nil {
			t.Fatal(err)
		}
		return status, r.String
	}
	if st, reason := state(withdrawn); st != "FAILED" || reason != repository.StaleWaitingReason {
		t.Errorf("the withdrawn claim's row is %s with %q, want FAILED with %q", st, reason, repository.StaleWaitingReason)
	}
	if st, _ := state(waiting); st != "SENT" {
		t.Errorf("the waiting claim's row is %s, want SENT", st)
	}
}

// The same for an approved claim, which exists once payouts do (the approval queues the payment, and its own email
// comes only with the payment): the waiting email that sat in the outbox while the claim was approved is not sent, its
// row is settled FAILED with the reason, and the email of a claim that still waits goes out as usual.
func TestOutboxJobSkipsTheWaitingEmailOfAnApprovedClaimOnMySQL(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	s.EnableEmail()
	ctx := context.Background()
	if err := s.SyncCatalog(ctx, fireMarshal); err != nil {
		t.Fatal(err)
	}
	send := func(email string) *repository.Claim {
		t.Helper()
		c, err := s.InsertClaim(ctx, repository.NewClaim{
			UserEmail: email, UserID: "u-" + email, UserName: "Sam Fernando", ClientRequestID: uuid.NewString(), ActivityID: "fire-marshal",
			ActivityName: "Fire Marshal", CategoryName: "Safety", SubcategoryName: "Fire", Coins: 5,
			Approver: catalog.Resolved{Kind: catalog.ApproverPeopleOps}, NotifyTo: "people-ops@example.com",
			DateCompleted: time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC), Note: "Did it.", WalletAddress: "0xAbC1", MaxWaiting: maxWaiting,
		}, nil, []string{"https://example.com/x"}, 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	approved, waiting := send("sam@example.com"), send("kim@example.com")
	got, err := s.ApproveClaim(ctx, approved.ID, approved.Version, repository.Decider{Email: "po@example.com", Name: "Pat Ops"}, "rewards:claim:"+approved.ID)
	if err != nil || got.Status != "APPROVED" {
		t.Fatalf("approve = %+v, %v", got, err)
	}
	if _, err := db.Exec(`UPDATE rw_email_outbox SET next_attempt_at = '2000-01-01 00:00:00'`); err != nil { // due whatever the clocks say
		t.Fatal(err)
	}
	captureLogs(t)

	sender := &sentTo{}
	if err := NewOutbox(s, sender, notifications.Common{WebURL: "https://one.example"}, "").Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sender.to) != 1 {
		t.Fatalf("%d emails sent, want 1: the approved claim's waiting email is skipped", len(sender.to))
	}
	state := func(c *repository.Claim) (status, reason string) {
		t.Helper()
		var r sql.NullString
		if err := db.QueryRow(`SELECT status, last_error FROM rw_email_outbox WHERE dedupe_key = ?`, "claim_waiting:"+c.ID).Scan(&status, &r); err != nil {
			t.Fatal(err)
		}
		return status, r.String
	}
	if st, reason := state(approved); st != "FAILED" || reason != repository.StaleWaitingReason {
		t.Errorf("the approved claim's row is %s with %q, want FAILED with %q", st, reason, repository.StaleWaitingReason)
	}
	if st, _ := state(waiting); st != "SENT" {
		t.Errorf("the waiting claim's row is %s, want SENT", st)
	}
}

// someBlobsFail is the container, except that deleting one of the paths in fail answers an error, as a
// container that is briefly unreachable does.
type someBlobsFail struct {
	*memBlobs
	fail map[string]bool
}

func (f someBlobsFail) Delete(ctx context.Context, path string) error {
	if f.fail[path] {
		return errors.New("blob: 503")
	}
	return f.memBlobs.Delete(ctx, path)
}

// copiesTo records each email's subject, recipients and copies, and its body by recipient.
type copiesTo struct {
	mu     sync.Mutex
	sent   []string          // "subject|to|cc"
	bodies map[string]string // by "to"
}

func (m *copiesTo) SendEmail(_ context.Context, to, cc, _, _ []string, subject, body string, _ []notifications.EmailAttachment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, subject+"|"+strings.Join(to, ",")+"|"+strings.Join(cc, ","))
	if m.bodies == nil {
		m.bodies = map[string]string{}
	}
	m.bodies[strings.Join(to, ",")] = body
	return nil
}

// The evidence retention end to end, for the three states it covers: the files of the claims approved, rejected and
// withdrawn 31 days ago go (rows, blobs, and the blob whose delete failed, which evidence_cleanup's sweep removes once
// its row is gone); the claims approved, rejected and withdrawn 10 days ago keep theirs. A withdrawal counts from its
// WITHDRAWN event: the recent one's row was last updated 40 days ago and still keeps its file. Each claimant of an old
// claim gets the evidence_deleted email with People Operations in CC, once (a second run finds nothing to do), worded
// for the claim's state. The run with a failed blob delete is saved as failed; the next one as ok.
func TestEvidenceRetentionOnMySQL(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	s.UseLockPool(testdb.SecondPool(t, db))
	s.EnableEmail()
	ctx := context.Background()
	if err := s.SyncCatalog(ctx, fireMarshal); err != nil {
		t.Fatal(err)
	}
	install := installID(t, s)
	now := time.Now().UTC()
	blobs := &memBlobs{blobs: map[string]time.Time{}}
	claimWith := func(email string, files int, status string, ago time.Duration) (*repository.Claim, []string) {
		t.Helper()
		var ids, paths []string
		for range files {
			id := uuid.NewString()
			u := repository.Upload{ID: id, OwnerEmail: email, BlobPath: evidence.BlobPath(install, id, "pdf", now),
				FileName: "receipt.pdf", ContentType: "application/pdf", SizeBytes: 100}
			if err := s.CreateUpload(ctx, u); err != nil {
				t.Fatal(err)
			}
			blobs.put(u.BlobPath, now.Add(-ago-time.Hour))
			ids, paths = append(ids, id), append(paths, u.BlobPath)
		}
		c, err := s.InsertClaim(ctx, repository.NewClaim{
			UserEmail: email, UserID: "u-" + email, UserName: "Sam Fernando", ClientRequestID: uuid.NewString(), ActivityID: "fire-marshal",
			ActivityName: "Fire Marshal", CategoryName: "Safety", SubcategoryName: "Fire", Coins: 5,
			Approver: catalog.Resolved{Kind: catalog.ApproverPeopleOps}, NotifyTo: "people-ops@example.com",
			DateCompleted: time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC), Note: "Did it.", WalletAddress: "0xAbC1", MaxWaiting: maxWaiting,
		}, ids, []string{"https://example.com/x"}, 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		po := repository.Decider{Email: "po@example.com", Name: "Pat Ops"}
		switch status {
		case "APPROVED":
			c, err = s.ApproveClaim(ctx, c.ID, c.Version, po, "rewards:claim:"+c.ID)
		case "REJECTED":
			c, err = s.RejectClaim(ctx, c.ID, c.Version, po, "Not this time.")
		case "WITHDRAWN":
			c, err = s.WithdrawClaim(ctx, email, c.ClaimNo, "Sam Fernando")
		}
		if err != nil {
			t.Fatal(err)
		}
		if status == "WITHDRAWN" {
			_, err = db.Exec(`UPDATE rw_claim_events SET at = ? WHERE claim_id = ? AND type = 'WITHDRAWN'`, now.Add(-ago), c.ID)
			if err == nil {
				_, err = db.Exec(`UPDATE rw_claims SET updated_at = ? WHERE id = ?`, now.Add(-40*24*time.Hour), c.ID)
			}
		} else {
			_, err = db.Exec(`UPDATE rw_claims SET decided_at = ? WHERE id = ?`, now.Add(-ago), c.ID)
		}
		if err != nil {
			t.Fatal(err)
		}
		return c, paths
	}
	old, oldPaths := claimWith("sam@example.com", 2, "APPROVED", 31*24*time.Hour)
	rejected, _ := claimWith("ria@example.com", 1, "REJECTED", 31*24*time.Hour)
	withdrawn, _ := claimWith("wes@example.com", 1, "WITHDRAWN", 31*24*time.Hour)
	recent, recentPaths := claimWith("kim@example.com", 1, "APPROVED", 10*24*time.Hour)
	recentRejected, recentRejectedPaths := claimWith("rex@example.com", 1, "REJECTED", 10*24*time.Hour)
	recentWithdrawn, recentWithdrawnPaths := claimWith("wil@example.com", 1, "WITHDRAWN", 10*24*time.Hour)
	kept := append(append(slices.Clone(recentPaths), recentRejectedPaths...), recentWithdrawnPaths...)
	captureLogs(t)

	retention := func(b BlobDeleter) Job {
		return Job{Name: "evidence_retention", Every: time.Hour, Run: func(ctx context.Context, _ repository.JobState) (string, error) {
			return "", EvidenceRetention(s, b, 30, "people-ops@example.com", time.Now)(ctx)
		}}
	}
	state := func(name string) string {
		t.Helper()
		st, err := s.GetJobState(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		return st.Status
	}
	NewRunner(s).tick(ctx, retention(someBlobsFail{memBlobs: blobs, fail: map[string]bool{oldPaths[1]: true}}))
	if st := state("evidence_retention"); st != "failed" {
		t.Fatalf("the run with a failed blob delete is %q, want failed", st)
	}
	for _, c := range []*repository.Claim{old, rejected, withdrawn} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM rw_evidence_files WHERE claim_id = ?`, c.ID).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%d file rows left on %s, %s 31 days ago (%v), want none", n, c.ClaimNo, c.Status, err)
		}
	}
	if want := append([]string{oldPaths[1]}, kept...); !slices.Equal(blobs.paths(), sorted(want)) {
		t.Fatalf("blobs left = %v, want the one whose delete failed and the recent claims' %v", blobs.paths(), sorted(want))
	}

	NewRunner(s).tick(ctx, Job{Name: "evidence_cleanup", Every: time.Hour, Run: func(ctx context.Context, _ repository.JobState) (string, error) {
		return "", EvidenceCleanup(s, blobs, install, 24*time.Hour, time.Now)(ctx)
	}})
	if !slices.Equal(blobs.paths(), sorted(kept)) {
		t.Fatalf("blobs left after the sweep = %v, want only the recent claims' %v", blobs.paths(), sorted(kept))
	}

	NewRunner(s).tick(ctx, retention(blobs))
	if st := state("evidence_retention"); st != "ok" {
		t.Fatalf("the second run is %q, want ok", st)
	}
	if _, err := db.Exec(`UPDATE rw_email_outbox SET next_attempt_at = '2000-01-01 00:00:00'`); err != nil { // due whatever the clocks say
		t.Fatal(err)
	}
	sender := &copiesTo{}
	if err := NewOutbox(s, sender, notifications.Common{WebURL: "https://one.example"}, "").Run(ctx); err != nil {
		t.Fatal(err)
	}
	var deleted []string
	for _, e := range sender.sent {
		if strings.HasPrefix(e, "The evidence files of your Rewards claim") {
			deleted = append(deleted, e)
		}
	}
	want := []string{
		"The evidence files of your Rewards claim " + old.ClaimNo + " were deleted|sam@example.com|people-ops@example.com",
		"The evidence files of your Rewards claim " + rejected.ClaimNo + " were deleted|ria@example.com|people-ops@example.com",
		"The evidence files of your Rewards claim " + withdrawn.ClaimNo + " were deleted|wes@example.com|people-ops@example.com",
	}
	if !slices.Equal(sorted(deleted), sorted(want)) {
		t.Fatalf("evidence_deleted emails sent = %v, want %v (all sent: %v)", deleted, want, sender.sent)
	}
	for to, sentence := range map[string]string{
		"sam@example.com": "were deleted after the retention period, which ends 30 days after it was approved. Your claim and its coins are not affected.",
		"ria@example.com": "were deleted after the retention period, which ends 30 days after it was rejected. Your claim is not affected.",
		"wes@example.com": "were deleted after the retention period, which ends 30 days after you withdrew it. Your claim is not affected.",
	} {
		if body := sender.bodies[to]; !strings.Contains(body, sentence) {
			t.Errorf("the email to %s does not say %q: %s", to, sentence, body)
		}
	}
	for _, c := range []*repository.Claim{recent, recentRejected, recentWithdrawn} {
		read, err := s.ClaimDetail(ctx, c.UserEmail, c.ClaimNo)
		if err != nil || len(read.Evidence) != 1 || read.EvidenceDeletedAt != nil {
			t.Fatalf("%s, %s 10 days ago: %+v, %v; want its file and no deletion", c.ClaimNo, c.Status, read, err)
		}
	}
}

func sorted(s []string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return out
}
