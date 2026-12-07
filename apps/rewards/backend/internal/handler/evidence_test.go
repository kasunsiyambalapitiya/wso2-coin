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

package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

const maxUpload = 5242880

// orphanTTL is EVIDENCE_ORPHAN_TTL in the handler tests.
const orphanTTL = 24 * time.Hour

// installID is this database's install id: every upload's blob lives under claims/{installID}/.
const installID = "6ccd780c-baba-1026-9564-5b8c656024db"

var (
	pdfBytes  = append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte{0x11}, 64)...)
	jpegBytes = append([]byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00"), bytes.Repeat([]byte{0x11}, 64)...)
	pngBytes  = append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), bytes.Repeat([]byte{0x22}, 64)...)
)

type part struct {
	name, filename, contentType string
	body                        []byte
}

func formBody(t *testing.T, parts ...part) (body, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, p := range parts {
		h := textproto.MIMEHeader{}
		if p.filename != "" {
			h.Set("Content-Disposition", `form-data; name="`+p.name+`"; filename="`+p.filename+`"`)
			h.Set("Content-Type", p.contentType)
		} else {
			h.Set("Content-Disposition", `form-data; name="`+p.name+`"`)
		}
		pw, err := w.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = pw.Write(p.body)
	}
	_ = w.Close()
	return buf.String(), w.FormDataContentType()
}

// file is a "file" part that claims to be a PNG called receipt.png, whatever its bytes are.
func file(b []byte) part {
	return part{name: "file", filename: "receipt.png", contentType: "image/png", body: b}
}

type fakeEvidenceStore struct {
	count      int
	countErr   error
	held       []time.Time // when set, the held uploads' created times; the count is those after the cutoff
	countAfter time.Time   // the cutoff of the last count
	created    []repository.Upload
	createErr  []error // answers for CreateUpload, in order; nil entries and a short list mean success
	rows       map[string]repository.Upload
	deleted    []string
	deleteErr  error
	asked      []string // "<op> <email>" for every call
}

func (f *fakeEvidenceStore) CountUnattached(_ context.Context, email string, after time.Time) (int, error) {
	f.asked = append(f.asked, "count "+email)
	f.countAfter = after
	if f.held != nil {
		n := 0
		for _, created := range f.held {
			if created.After(after) {
				n++
			}
		}
		return n, f.countErr
	}
	return f.count, f.countErr
}

func (f *fakeEvidenceStore) CreateUpload(_ context.Context, u repository.Upload) error {
	f.asked = append(f.asked, "create "+u.OwnerEmail)
	var err error
	if len(f.createErr) > 0 {
		err, f.createErr = f.createErr[0], f.createErr[1:]
	}
	if err == nil {
		f.created = append(f.created, u)
	}
	return err
}

func (f *fakeEvidenceStore) DeleteUnattached(_ context.Context, id, email string) (*repository.Upload, error) {
	f.asked = append(f.asked, "delete "+email)
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	u, ok := f.rows[id]
	if !ok || u.OwnerEmail != email || u.ClaimID != nil {
		return nil, repository.ErrNotFound
	}
	delete(f.rows, id)
	f.deleted = append(f.deleted, id)
	return &u, nil
}

type fakeBlobs struct {
	health    string
	puts      []fakePut
	putErr    error
	putCtxErr error // the context's error when Put was called
	deletes   []string
	deleteErr error
	deleteCtx []error // the context's error at each Delete
}

type fakePut struct {
	path, contentType, fileName string
	body                        []byte
}

func (f *fakeBlobs) Put(ctx context.Context, path string, body []byte, contentType, fileName string) error {
	f.putCtxErr = ctx.Err()
	if f.putErr != nil {
		return f.putErr
	}
	f.puts = append(f.puts, fakePut{path, contentType, fileName, body})
	return nil
}

func (f *fakeBlobs) Delete(ctx context.Context, path string) error {
	f.deletes = append(f.deletes, path)
	f.deleteCtx = append(f.deleteCtx, ctx.Err())
	return f.deleteErr
}

func (f *fakeBlobs) Health() string {
	if f.health == "" {
		return evidence.HealthOK
	}
	return f.health
}

// uploadRouter mounts Upload and reports whether the request was ever parsed into a MultipartForm (which
// spills large parts to disk).
func uploadRouter(h *EvidenceHandler, parsed *bool) *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(reqctx.WithUser(c.Request.Context(), employee))
		c.Next()
		if parsed != nil {
			// MultipartReader leaves an empty sentinel form; ParseMultipartForm would have filled File
			// (and spilled big parts to temp files).
			f := c.Request.MultipartForm
			*parsed = f != nil && (len(f.File) > 0 || len(f.Value) > 0)
		}
	})
	r.POST("/evidence", h.Upload)
	r.DELETE("/evidence/:id", h.Delete)
	return r
}

func upload(r *gin.Engine, body, contentType string) *httptest.ResponseRecorder {
	return do(r, http.MethodPost, "/evidence", body, "Content-Type", contentType)
}

type uploadedJSON struct {
	ID          string `json:"id"`
	FileName    string `json:"fileName"`
	SizeBytes   int64  `json:"sizeBytes"`
	ContentType string `json:"contentType"`
}

func newEvidenceHandler(store *fakeEvidenceStore, blobs *fakeBlobs) *EvidenceHandler {
	return NewEvidenceHandler(store, blobs, installID, maxUpload, orphanTTL)
}

func TestEvidenceUploadStoresTheFile(t *testing.T) {
	store, blobs := &fakeEvidenceStore{}, &fakeBlobs{}
	h := newEvidenceHandler(store, blobs)
	h.now = func() time.Time { return time.Date(2027, 3, 10, 9, 0, 0, 0, time.UTC) }
	body, ct := formBody(t, part{name: "file", filename: `C:\fakepath\Q1 receipt.pdf`, contentType: "application/pdf", body: pdfBytes})
	rec := upload(uploadRouter(h, nil), body, ct)
	got := decode[uploadedJSON](t, rec)
	if rec.Code != http.StatusCreated || got.ID == "" || got.FileName != "Q1 receipt.pdf" || got.SizeBytes != int64(len(pdfBytes)) || got.ContentType != "application/pdf" {
		t.Fatalf("upload = %d %s", rec.Code, rec.Body)
	}
	if len(rec.Body.String()) > 250 || strings.Contains(rec.Body.String(), "blob") || strings.Contains(rec.Body.String(), "claims/") {
		t.Fatalf("the response says more than {id, fileName, sizeBytes, contentType}: %s", rec.Body)
	}
	wantPath := "claims/" + installID + "/2027/03/" + got.ID + ".pdf"
	if len(blobs.puts) != 1 || blobs.puts[0].path != wantPath || blobs.puts[0].contentType != "application/pdf" ||
		blobs.puts[0].fileName != "Q1 receipt.pdf" || !bytes.Equal(blobs.puts[0].body, pdfBytes) {
		t.Fatalf("blob put = %+v", blobs.puts)
	}
	if len(store.created) != 1 {
		t.Fatalf("rows = %+v", store.created)
	}
	row := store.created[0]
	if row.ID != got.ID || row.OwnerEmail != employee.Email || row.BlobPath != wantPath || row.FileName != "Q1 receipt.pdf" ||
		row.ContentType != "application/pdf" || row.SizeBytes != int64(len(pdfBytes)) || row.ClaimID != nil {
		t.Fatalf("row = %+v", row)
	}
	// Two uploads get two ids and two blobs.
	rec2 := upload(uploadRouter(h, nil), body, ct)
	if rec2.Code != http.StatusCreated || decode[uploadedJSON](t, rec2).ID == got.ID || blobs.puts[1].path == blobs.puts[0].path {
		t.Fatalf("second upload = %d %s", rec2.Code, rec2.Body)
	}
	// A part with no file name is stored as "file".
	body, ct = formBody(t, part{name: "file", body: pngBytes})
	if rec := upload(uploadRouter(h, nil), body, ct); rec.Code != http.StatusCreated || decode[uploadedJSON](t, rec).FileName != "file" {
		t.Fatalf("no file name = %d %s", rec.Code, rec.Body)
	}
}

func TestEvidenceUploadSniffsType(t *testing.T) {
	store, blobs := &fakeEvidenceStore{}, &fakeBlobs{}
	r := uploadRouter(newEvidenceHandler(store, blobs), nil)
	// The part always says image/png and is called receipt.png: the bytes decide.
	for want, tc := range map[string]struct {
		body []byte
		ct   string
	}{
		"pdf": {pdfBytes, "application/pdf"},
		"jpg": {jpegBytes, "image/jpeg"},
		"png": {pngBytes, "image/png"},
	} {
		body, ct := formBody(t, file(tc.body))
		rec := upload(r, body, ct)
		got := decode[uploadedJSON](t, rec)
		if rec.Code != http.StatusCreated || got.ContentType != tc.ct {
			t.Errorf("%s = %d %s", want, rec.Code, rec.Body)
			continue
		}
		if p := blobs.puts[len(blobs.puts)-1]; !strings.HasSuffix(p.path, "."+want) || p.contentType != tc.ct {
			t.Errorf("%s stored as %+v", want, p)
		}
	}
	before := len(blobs.puts)
	for name, b := range map[string][]byte{
		"gif":  []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00"),
		"svg":  []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"html": []byte("<html><body>hi</body></html>"),
		"text": []byte("this is not a picture"),
		"webp": []byte("RIFF\x40\x00\x00\x00WEBPVP8 " + strings.Repeat("x", 64)),
	} {
		body, ct := formBody(t, file(b)) // named receipt.png, typed image/png
		rec := upload(r, body, ct)
		if rec.Code != http.StatusUnsupportedMediaType || decode[errorBody](t, rec).ErrorCode != CodeUnsupportedFile ||
			!strings.Contains(rec.Body.String(), ErrMsgUnsupportedFile) {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(blobs.puts) != before || len(store.created) != 3 {
		t.Fatalf("a refused file reached storage: %d puts, %d rows", len(blobs.puts), len(store.created))
	}
}

func TestEvidenceUploadMultipart(t *testing.T) {
	store, blobs := &fakeEvidenceStore{}, &fakeBlobs{}
	var parsed bool
	r := uploadRouter(newEvidenceHandler(store, blobs), &parsed)

	if rec := upload(r, `{"file":"x"}`, "application/json"); rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("json = %d", rec.Code)
	}
	if rec := upload(r, "x", ""); rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("no content type = %d", rec.Code)
	}
	for name, parts := range map[string][]part{
		"no parts":     {},
		"only a field": {{name: "note", body: []byte("hi")}},
		"two files":    {file(pngBytes), file(pngBytes)},
		"extra field":  {file(pngBytes), {name: "note", body: []byte("hi")}},
		"extra first":  {{name: "note", body: []byte("hi")}, file(pngBytes)},
		"other name":   {{name: "upload", filename: "a.png", contentType: "image/png", body: pngBytes}},
		"empty file":   {file(nil)},
	} {
		body, ct := formBody(t, parts...)
		rec := upload(r, body, ct)
		if rec.Code != http.StatusBadRequest || decode[errorBody](t, rec).ErrorCode != "" {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body)
		}
	}
	// multipart/form-data with no boundary, and a body that is not a form at all, are bad requests.
	if rec := upload(r, "x", "multipart/form-data"); rec.Code != http.StatusBadRequest {
		t.Errorf("no boundary = %d", rec.Code)
	}
	if rec := upload(r, "--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.png\"\r\n\r\n"+string(pngBytes), "multipart/form-data; boundary=b"); rec.Code != http.StatusBadRequest {
		t.Errorf("truncated form = %d", rec.Code)
	}
	if rec := upload(r, "garbage\r\nmore garbage", "multipart/form-data; boundary=b"); rec.Code != http.StatusBadRequest {
		t.Errorf("garbage form = %d", rec.Code)
	}

	// 5,242,880 bytes is the most a file may be; one more is 413 with the fixed message and no error code.
	big := func(n int) []byte {
		return append(append([]byte(nil), pdfBytes...), bytes.Repeat([]byte{7}, n-len(pdfBytes))...)
	}
	body, ct := formBody(t, file(big(maxUpload+1)))
	rec := upload(r, body, ct)
	if rec.Code != http.StatusRequestEntityTooLarge || decode[errorBody](t, rec).ErrorCode != "" || !strings.Contains(rec.Body.String(), ErrMsgFileTooLarge) {
		t.Errorf("over the limit = %d %s", rec.Code, rec.Body)
	}
	if len(blobs.puts) != 0 || len(store.created) != 0 {
		t.Fatalf("a refused upload reached storage: %v %v", blobs.puts, store.created)
	}
	body, ct = formBody(t, file(big(maxUpload)))
	if rec := upload(r, body, ct); rec.Code != http.StatusCreated || decode[uploadedJSON](t, rec).SizeBytes != maxUpload {
		t.Errorf("exactly the limit = %d %.200s", rec.Code, rec.Body)
	}
	// Nothing was ever parsed into a MultipartForm, which is what would put a big part on disk.
	if parsed {
		t.Error("the upload was parsed into a MultipartForm")
	}
	// The limit follows the handler's setting.
	small := uploadRouter(NewEvidenceHandler(store, blobs, installID, 1024, orphanTTL), nil)
	body, ct = formBody(t, file(big(1025)))
	if rec := upload(small, body, ct); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("over a 1 KiB limit = %d", rec.Code)
	}
}

func TestEvidenceUploadNeverParsesToDisk(t *testing.T) {
	var parsed bool
	h := newEvidenceHandler(&fakeEvidenceStore{}, &fakeBlobs{})
	body, ct := formBody(t, file(append(append([]byte(nil), pdfBytes...), bytes.Repeat([]byte{7}, 4<<20)...)))
	if rec := upload(uploadRouter(h, &parsed), body, ct); rec.Code != http.StatusCreated || parsed {
		t.Fatalf("4 MiB upload = %d, parsed into a MultipartForm: %v", rec.Code, parsed)
	}
}

func TestEvidenceUploadLimit(t *testing.T) {
	store, blobs := &fakeEvidenceStore{count: evidence.MaxUnattached}, &fakeBlobs{}
	r := uploadRouter(newEvidenceHandler(store, blobs), nil)
	body, ct := formBody(t, file(pdfBytes))
	rec := upload(r, body, ct)
	if rec.Code != http.StatusConflict || decode[errorBody](t, rec).ErrorCode != CodeUploadLimit || !strings.Contains(rec.Body.String(), ErrMsgUploadLimit) {
		t.Fatalf("10 held = %d %s", rec.Code, rec.Body)
	}
	if len(blobs.puts) != 0 || len(store.created) != 0 {
		t.Fatalf("a refused upload reached storage: %v %v", blobs.puts, store.created)
	}
	if want := "count " + employee.Email; len(store.asked) != 1 || store.asked[0] != want {
		t.Fatalf("asked %v, want only %q (the caller's own count)", store.asked, want)
	}
	store.count = evidence.MaxUnattached - 1
	if rec := upload(r, body, ct); rec.Code != http.StatusCreated {
		t.Fatalf("9 held = %d %s", rec.Code, rec.Body)
	}
	store.count = 0
	store.countErr = errors.New("db down")
	rec = upload(r, body, ct)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "db down") {
		t.Fatalf("count failed = %d %s", rec.Code, rec.Body)
	}
}

// The limit counts the uploads a claim can still take: an upload older than EVIDENCE_ORPHAN_TTL can never be
// sent and the form cannot list it, so it must not hold the user at the limit. Ten expired uploads do not block
// an 11th; ten fresh ones do. The cutoff is asked for as now minus the TTL, the same line a send draws.
func TestEvidenceUploadLimitIgnoresExpiredUploads(t *testing.T) {
	now := time.Date(2027, 3, 10, 9, 0, 0, 0, time.UTC)
	body, ct := formBody(t, file(pdfBytes))
	held := func(age time.Duration) []time.Time {
		times := make([]time.Time, evidence.MaxUnattached)
		for i := range times {
			times[i] = now.Add(-age).Add(time.Duration(i) * time.Minute)
		}
		return times
	}
	for name, tc := range map[string]struct {
		held   []time.Time
		status int
	}{
		"ten expired":         {held(orphanTTL + time.Hour), http.StatusCreated},
		"ten fresh":           {held(time.Hour), http.StatusConflict},
		"nine fresh, one old": {append(held(time.Hour)[1:], now.Add(-orphanTTL-time.Second)), http.StatusCreated},
		"ten, the oldest on the cutoff": {
			append(held(time.Hour)[1:], now.Add(-orphanTTL)), http.StatusCreated, // a send refuses it too
		},
	} {
		store := &fakeEvidenceStore{held: tc.held}
		h := newEvidenceHandler(store, &fakeBlobs{})
		h.now = func() time.Time { return now }
		if rec := upload(uploadRouter(h, nil), body, ct); rec.Code != tc.status {
			t.Errorf("%s = %d %s, want %d", name, rec.Code, rec.Body, tc.status)
		}
		if want := now.Add(-orphanTTL); !store.countAfter.Equal(want) {
			t.Errorf("%s: counted uploads after %v, want %v", name, store.countAfter, want)
		}
	}
}

func TestEvidenceNotConfigured(t *testing.T) {
	store := &fakeEvidenceStore{}
	body, ct := formBody(t, file(pdfBytes))
	for name, blobs := range map[string]*fakeBlobs{
		"health says so": {health: evidence.HealthNotConfigured},
		"put says so":    {putErr: evidence.ErrNotConfigured},
		"put wraps it":   {putErr: fmt.Errorf("put: %w", evidence.ErrNotConfigured)},
	} {
		rec := upload(uploadRouter(newEvidenceHandler(store, blobs), nil), body, ct)
		if rec.Code != http.StatusServiceUnavailable || decode[errorBody](t, rec).ErrorCode != CodeEvidenceNotConfigured ||
			!strings.Contains(rec.Body.String(), ErrMsgEvidenceNotConfigured) {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(store.created) != 0 {
		t.Fatalf("rows = %v", store.created)
	}
	// With storage off, the database is not asked either.
	off := &fakeEvidenceStore{}
	upload(uploadRouter(newEvidenceHandler(off, &fakeBlobs{health: evidence.HealthNotConfigured}), nil), body, ct)
	if len(off.asked) != 0 {
		t.Fatalf("the store was called while storage is off: %v", off.asked)
	}
}

func TestEvidenceStorageDown(t *testing.T) {
	logs := captureLogs(t)
	store := &fakeEvidenceStore{}
	blobs := &fakeBlobs{putErr: errors.New("evidence: upload failed: 503 ServerBusy")}
	body, ct := formBody(t, part{name: "file", filename: "secret-name.pdf", contentType: "application/pdf", body: pdfBytes})
	rec := upload(uploadRouter(newEvidenceHandler(store, blobs), nil), body, ct)
	if rec.Code != http.StatusServiceUnavailable || decode[errorBody](t, rec).ErrorCode != CodeEvidenceUnavailable ||
		!strings.Contains(rec.Body.String(), ErrMsgEvidenceUnavailable) || strings.Contains(rec.Body.String(), "ServerBusy") {
		t.Fatalf("storage down = %d %s", rec.Code, rec.Body)
	}
	if len(store.created) != 0 {
		t.Fatalf("a row was written for a file that was not stored: %v", store.created)
	}
	out := logs.String()
	if !strings.Contains(out, "ServerBusy") {
		t.Errorf("the failure was not logged: %q", out)
	}
	for _, leak := range []string{"secret-name", employee.Email, "sig="} {
		if strings.Contains(out, leak) {
			t.Errorf("the log carries %q: %s", leak, out)
		}
	}
}

// The file is stored before its row. If the row cannot be written the blob is removed again, so no file is
// left that nothing points at.
func TestEvidenceRowFailureRemovesTheBlob(t *testing.T) {
	store := &fakeEvidenceStore{createErr: []error{errors.New("db down")}}
	blobs := &fakeBlobs{}
	body, ct := formBody(t, file(pdfBytes))
	rec := upload(uploadRouter(newEvidenceHandler(store, blobs), nil), body, ct)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "db down") {
		t.Fatalf("row failed = %d %s", rec.Code, rec.Body)
	}
	if len(blobs.puts) != 1 || len(blobs.deletes) != 1 || blobs.deletes[0] != blobs.puts[0].path {
		t.Fatalf("puts %v, deletes %v", blobs.puts, blobs.deletes)
	}
}

// A blob that is left without a row is named in the log by its upload id: the path and the file name never
// appear there, and the id is what finds the blob again.
func TestEvidenceRemoveBlobFailureLogsTheUploadID(t *testing.T) {
	logs := captureLogs(t)
	store := &fakeEvidenceStore{createErr: []error{errors.New("db down")}}
	blobs := &fakeBlobs{deleteErr: errors.New("evidence: delete failed: 503 ServerBusy")}
	body, ct := formBody(t, part{name: "file", filename: "secret-name.pdf", contentType: "application/pdf", body: pdfBytes})
	rec := upload(uploadRouter(newEvidenceHandler(store, blobs), nil), body, ct)
	if rec.Code != http.StatusInternalServerError || len(blobs.puts) != 1 {
		t.Fatalf("row failed = %d %s, puts %d", rec.Code, rec.Body, len(blobs.puts))
	}
	id := strings.TrimSuffix(path.Base(blobs.puts[0].path), ".pdf")
	out := logs.String()
	if !strings.Contains(out, "uploadID="+id) || !strings.Contains(out, "ServerBusy") {
		t.Errorf("the log does not name the upload and the cause: %q", out)
	}
	for _, leak := range []string{"claims/", "secret-name", employee.Email} {
		if strings.Contains(out, leak) {
			t.Errorf("the log carries %q: %s", leak, out)
		}
	}
}

// A browser that gives up while the file is going to storage must not leave a blob that no row points at: the
// storage call goes on without the request's cancellation, and the client's own timeout still bounds it.
func TestEvidenceUploadPutSurvivesAClientAbort(t *testing.T) {
	store, blobs := &fakeEvidenceStore{}, &fakeBlobs{}
	body, ct := formBody(t, file(pdfBytes))
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the browser is already gone when the file reaches storage
	req := httptest.NewRequest(http.MethodPost, "/evidence", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Content-Type", ct)
	uploadRouter(newEvidenceHandler(store, blobs), nil).ServeHTTP(httptest.NewRecorder(), req)
	if len(blobs.puts) != 1 || blobs.putCtxErr != nil {
		t.Fatalf("puts %d, the context at Put = %v, want it live", len(blobs.puts), blobs.putCtxErr)
	}
}

func TestEvidenceLogsNoNamesOrEmails(t *testing.T) {
	logs := captureLogs(t)
	body, ct := formBody(t, part{name: "file", filename: "secret-name.pdf", contentType: "application/pdf", body: pdfBytes})
	rec := upload(uploadRouter(newEvidenceHandler(&fakeEvidenceStore{}, &fakeBlobs{}), nil), body, ct)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload = %d %s", rec.Code, rec.Body)
	}
	out := logs.String()
	if !strings.Contains(out, "evidence_uploaded") || !strings.Contains(out, decode[uploadedJSON](t, rec).ID) {
		t.Errorf("the upload was not logged with its id: %q", out)
	}
	for _, leak := range []string{"secret-name", employee.Email, "wso2.com"} {
		if strings.Contains(out, leak) {
			t.Errorf("the log carries %q: %s", leak, out)
		}
	}
}

func TestEvidenceIDParam(t *testing.T) {
	store, blobs := &fakeEvidenceStore{}, &fakeBlobs{}
	r := uploadRouter(newEvidenceHandler(store, blobs), nil)
	for _, id := range []string{"abc", "not-a-uuid", "0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c4", "0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c4dd", "%27%20OR%201=1", "RW-0012"} {
		rec := do(r, http.MethodDelete, "/evidence/"+id, "")
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), ErrMsgInvalidUUID) {
			t.Errorf("DELETE /evidence/%s = %d %s", id, rec.Code, rec.Body)
		}
	}
	if len(store.asked) != 0 || len(blobs.deletes) != 0 {
		t.Fatalf("a bad id reached the store or the blobs: %v %v", store.asked, blobs.deletes)
	}
}

func TestEvidenceDelete(t *testing.T) {
	const own = "0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c4d"
	const theirs = "0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c4e"
	const sent = "0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c4f"
	claim := "claim-1"
	rows := func() map[string]repository.Upload {
		return map[string]repository.Upload{
			own:    {ID: own, OwnerEmail: employee.Email, BlobPath: "claims/2027/03/" + own + ".pdf", FileName: "a.pdf", ContentType: "application/pdf", SizeBytes: 9},
			theirs: {ID: theirs, OwnerEmail: "other@wso2.com", BlobPath: "claims/2027/03/" + theirs + ".pdf"},
			sent:   {ID: sent, OwnerEmail: employee.Email, BlobPath: "claims/2027/03/" + sent + ".pdf", ClaimID: &claim},
		}
	}

	// Own and unattached: the row goes, the blob goes, 204 with no body.
	store, blobs := &fakeEvidenceStore{rows: rows()}, &fakeBlobs{}
	r := uploadRouter(newEvidenceHandler(store, blobs), nil)
	rec := do(r, http.MethodDelete, "/evidence/"+strings.ToUpper(own), "")
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("own = %d %q", rec.Code, rec.Body)
	}
	if len(blobs.deletes) != 1 || blobs.deletes[0] != "claims/2027/03/"+own+".pdf" || len(store.deleted) != 1 || store.deleted[0] != own {
		t.Fatalf("deleted rows %v, blobs %v", store.deleted, blobs.deletes)
	}
	if store.asked[0] != "delete "+employee.Email {
		t.Fatalf("asked %v: the caller's email must scope the delete", store.asked)
	}
	// Again: gone, so 404 and no second blob call.
	if rec := do(r, http.MethodDelete, "/evidence/"+own, ""); rec.Code != http.StatusNotFound || len(blobs.deletes) != 1 {
		t.Fatalf("twice = %d, blob deletes %v", rec.Code, blobs.deletes)
	}

	// Someone else's, and one already sent with a claim: 404 (never 403), and nothing is deleted anywhere.
	store, blobs = &fakeEvidenceStore{rows: rows()}, &fakeBlobs{}
	r = uploadRouter(newEvidenceHandler(store, blobs), nil)
	for name, id := range map[string]string{"someone else's": theirs, "attached": sent, "unknown": "0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c99"} {
		rec := do(r, http.MethodDelete, "/evidence/"+id, "")
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), ErrMsgNotFound) || decode[errorBody](t, rec).ErrorCode != "" {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(blobs.deletes) != 0 || len(store.deleted) != 0 || len(store.rows) != 3 {
		t.Fatalf("a refused delete changed something: blobs %v, rows %v", blobs.deletes, store.rows)
	}

	// A blob that is already gone is fine: the client reports it as success.
	store, blobs = &fakeEvidenceStore{rows: rows()}, &fakeBlobs{}
	if rec := do(uploadRouter(newEvidenceHandler(store, blobs), nil), http.MethodDelete, "/evidence/"+own, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("blob gone = %d", rec.Code)
	}

	// The store failing is a 500 that says nothing of why.
	store = &fakeEvidenceStore{deleteErr: errors.New("db down")}
	rec = do(uploadRouter(newEvidenceHandler(store, &fakeBlobs{}), nil), http.MethodDelete, "/evidence/"+own, "")
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "db down") {
		t.Fatalf("store failed = %d %s", rec.Code, rec.Body)
	}
}

// If the blob cannot be removed the row is put back, so the owner can try again and the cleanup job still
// knows the blob. Without it the file would stay in storage with nothing pointing at it.
func TestEvidenceDeleteBlobFailureKeepsTheRow(t *testing.T) {
	const own = "0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c4d"
	created := time.Date(2027, 3, 10, 8, 0, 0, 0, time.UTC)
	row := repository.Upload{ID: own, OwnerEmail: employee.Email, BlobPath: "claims/2027/03/" + own + ".pdf",
		FileName: "a.pdf", ContentType: "application/pdf", SizeBytes: 9, CreatedAt: created}
	store := &fakeEvidenceStore{rows: map[string]repository.Upload{own: row}}
	blobs := &fakeBlobs{deleteErr: errors.New("evidence: delete failed: 503 ServerBusy")}
	rec := do(uploadRouter(newEvidenceHandler(store, blobs), nil), http.MethodDelete, "/evidence/"+own, "")
	if rec.Code != http.StatusServiceUnavailable || decode[errorBody](t, rec).ErrorCode != CodeEvidenceUnavailable || strings.Contains(rec.Body.String(), "ServerBusy") {
		t.Fatalf("blob down = %d %s", rec.Code, rec.Body)
	}
	if len(store.created) != 1 || store.created[0] != row {
		t.Fatalf("the row was not put back as it was: %+v, want %+v", store.created, row)
	}

	// Storage switched off after the upload: same answer as for an upload, and the row stays too.
	store = &fakeEvidenceStore{rows: map[string]repository.Upload{own: row}}
	rec = do(uploadRouter(newEvidenceHandler(store, &fakeBlobs{deleteErr: evidence.ErrNotConfigured}), nil), http.MethodDelete, "/evidence/"+own, "")
	if rec.Code != http.StatusServiceUnavailable || decode[errorBody](t, rec).ErrorCode != CodeEvidenceNotConfigured || len(store.created) != 1 {
		t.Fatalf("storage off = %d %s, rows put back %d", rec.Code, rec.Body, len(store.created))
	}
}

// eofReader reports whether the handler read the whole upload.
type eofReader struct {
	r    io.Reader
	done bool
}

func (e *eofReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err == io.EOF {
		e.done = true
	}
	return n, err
}

// Every refusal waits for the whole upload first, the late ones (storage off, too many uploads, a type that
// is not accepted) and the early ones (not multipart, an extra field, a file over the limit): a reply sent
// mid-upload can reach the browser as a reset connection instead of the message.
func TestEvidenceUploadReadsBodyBeforeRefusing(t *testing.T) {
	const limit = 1 << 10
	tooBig, tooBigCT := formBody(t, file(append(append([]byte(nil), pdfBytes...), bytes.Repeat([]byte{9}, limit)...)), part{name: "note", body: []byte("x")})
	extra, extraCT := formBody(t, part{name: "note", body: []byte("hi")}, file(pdfBytes))
	twoFiles, twoFilesCT := formBody(t, file(pdfBytes), file(pdfBytes))
	valid, validCT := formBody(t, file(append(append([]byte(nil), pdfBytes...), bytes.Repeat([]byte{9}, 512)...)))
	notPDF, notPDFCT := formBody(t, file(append([]byte("hello"), bytes.Repeat([]byte{9}, 512)...)))
	for _, tc := range []struct {
		name, body, contentType string
		store                   *fakeEvidenceStore
		blobs                   *fakeBlobs
		status                  int
	}{
		{"file over the limit", tooBig, tooBigCT, &fakeEvidenceStore{}, &fakeBlobs{}, http.StatusRequestEntityTooLarge},
		{"unknown field", extra, extraCT, &fakeEvidenceStore{}, &fakeBlobs{}, http.StatusBadRequest},
		{"two files", twoFiles, twoFilesCT, &fakeEvidenceStore{}, &fakeBlobs{}, http.StatusBadRequest},
		{"not multipart", "plain text body", "text/plain", &fakeEvidenceStore{}, &fakeBlobs{}, http.StatusUnsupportedMediaType},
		{"storage off", valid, validCT, &fakeEvidenceStore{}, &fakeBlobs{health: evidence.HealthNotConfigured}, http.StatusServiceUnavailable},
		{"too many uploads", valid, validCT, &fakeEvidenceStore{count: evidence.MaxUnattached}, &fakeBlobs{}, http.StatusConflict},
		{"unsupported type", notPDF, notPDFCT, &fakeEvidenceStore{}, &fakeBlobs{}, http.StatusUnsupportedMediaType},
		{"storage down", valid, validCT, &fakeEvidenceStore{}, &fakeBlobs{putErr: errors.New("down")}, http.StatusServiceUnavailable},
	} {
		src := &eofReader{r: strings.NewReader(tc.body)}
		req := httptest.NewRequest(http.MethodPost, "/evidence", src)
		req.Header.Set("Content-Type", tc.contentType)
		rec := httptest.NewRecorder()
		uploadRouter(NewEvidenceHandler(tc.store, tc.blobs, installID, limit, orphanTTL), nil).ServeHTTP(rec, req)
		if rec.Code != tc.status || !src.done {
			t.Errorf("%s = %d (want %d), upload read to the end: %v", tc.name, rec.Code, tc.status, src.done)
		}
	}
}
