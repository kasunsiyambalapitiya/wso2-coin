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
			u := repository.Upload{ID: id, OwnerEmail: "you@wso2.com", BlobPath: evidence.BlobPath(e.install, id, "pdf", now),
				FileName: "receipt.pdf", ContentType: "application/pdf", SizeBytes: 100}
			if err := s.CreateUpload(ctx, u); err != nil {
				t.Fatal(err)
			}
			return u
		}
		orphan, claimed := mk(), mk()
		if _, err := s.InsertClaim(ctx, repository.NewClaim{
			UserEmail: "you@wso2.com", UserID: "u-1", ClientRequestID: uuid.NewString(), ActivityID: "fire-marshal",
			ActivityName: "Fire Marshal", CategoryName: "Safety", SubcategoryName: "Fire", Coins: 5,
			Approver: catalog.Resolved{Kind: catalog.ApproverPeopleOps}, DateCompleted: time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC),
			Note: "Did it.", WalletAddress: "0xAbC1",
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
		u := repository.Upload{ID: id, OwnerEmail: "you@wso2.com", BlobPath: evidence.BlobPath(install, id, "pdf", now),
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
	u := repository.Upload{ID: id, OwnerEmail: "you@wso2.com", BlobPath: evidence.BlobPath(install, id, "pdf", now),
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
			UserEmail: "you@wso2.com", UserID: "u-1", ClientRequestID: uuid.NewString(), ActivityID: "fire-marshal",
			ActivityName: "Fire Marshal", CategoryName: "Safety", SubcategoryName: "Fire", Coins: 5,
			Approver: catalog.Resolved{Kind: catalog.ApproverPeopleOps}, DateCompleted: time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC),
			Note: "Did it.", WalletAddress: "0xAbC1",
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
// run through the runner and its MySQL lock, deletes the SENT and FAILED rows created more than 30 days ago (500 a
// run). A row that is PENDING stays however old, and so does a settled row of 29 days.
func TestOutboxRetentionOnMySQL(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	s.EnableEmail()
	s.UseLockPool(testdb.SecondPool(t, db))
	ctx := context.Background()

	queue := func(key string) int64 {
		t.Helper()
		if err := s.QueueEmail(ctx, notifications.TemplateClaimWaiting, key+"@example.com", notifications.ClaimWaitingEmail{ClaimNo: "RW-0001", ApproverKind: "LEAD"}, key); err != nil {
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
	oldPending := queue("old-pending")
	settle(oldSent, "SENT", 31*day)
	settle(oldFailed, "FAILED", 40*day)
	settle(recentSent, "SENT", 29*day)
	settle(recentFailed, "FAILED", 29*day)
	if _, err := db.Exec(`UPDATE rw_email_outbox SET created_at = ?, next_attempt_at = ? WHERE id = ?`,
		time.Now().UTC().Add(-60*day), time.Now().UTC().Add(time.Hour), oldPending); err != nil { // old, but not due yet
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

	// The sender job sends the due email and deletes nothing, however old a settled row is.
	sender := &sentTo{}
	if err := NewOutbox(s, sender, notifications.Common{WebURL: "https://one.example"}, "").Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sender.to) != 1 || sender.to[0] != "due@example.com" {
		t.Fatalf("sent to %v, want only the due email", sender.to)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM rw_email_outbox WHERE id = ?`, due).Scan(&status); err != nil || status != "SENT" {
		t.Fatalf("the due email is %q, %v; want SENT", status, err)
	}
	if want := []int64{oldSent, oldFailed, recentSent, recentFailed, oldPending, due}; !slices.Equal(left(), want) {
		t.Fatalf("after the sender job: rows %v, want all of %v: it deletes nothing", left(), want)
	}

	// The retention job, through the runner under its own lock, deletes the two old settled rows.
	job := Job{Name: "email_outbox_retention", Every: time.Hour, Run: func(ctx context.Context, _ repository.JobState) (string, error) {
		return "", OutboxRetention(s, time.Now)(ctx)
	}}
	NewRunner(s).tick(ctx, job)
	if want := []int64{recentSent, recentFailed, oldPending, due}; !slices.Equal(left(), want) {
		t.Fatalf("rows left %v, want %v: the two old settled rows are gone", left(), want)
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
		if err := s.QueueEmail(ctx, notifications.TemplateClaimWaiting, "lead@example.com", notifications.ClaimWaitingEmail{ClaimNo: "RW-0001", ApproverKind: "LEAD"}, key); err != nil {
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
			DateCompleted: time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC), Note: "Did it.", WalletAddress: "0xAbC1",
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
