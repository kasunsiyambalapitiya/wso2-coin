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
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

// Messages and codes of the evidence endpoints (backend-spec §6.1). A file over the size limit has no code.
const (
	ErrMsgUnsupportedFile       = "Files must be PDF, JPEG or PNG."
	ErrMsgFileTooLarge          = "The file is too large."
	ErrMsgUploadLimit           = "You have too many files waiting to be sent. Remove one, or send your claim first."
	ErrMsgEvidenceNotConfigured = "File uploads aren't set up in this environment. Add a link instead."
	ErrMsgEvidenceUnavailable   = "File storage can't be reached right now. Try again in a minute."
	errMsgNotMultipart          = "Send the file as multipart/form-data."
	errMsgOneFile               = "Send one file."
	errMsgEmptyFile             = "The file is empty."

	CodeUnsupportedFile       = "unsupported_file"
	CodeUploadLimit           = "upload_limit"
	CodeEvidenceNotConfigured = "evidence_not_configured"
	CodeEvidenceUnavailable   = "evidence_unavailable"
)

// multipartSlack is room for the form's boundaries and headers on top of the file itself.
const multipartSlack = 64 << 10

// EvidenceStore is the upload rows: a user's count, a new row, and the delete of an own, unattached one.
// CountUnattached counts the uploads created after the cutoff only (see repository.Store.CountUnattached).
type EvidenceStore interface {
	CountUnattached(ctx context.Context, email string, after time.Time) (int, error)
	CreateUpload(ctx context.Context, u repository.Upload) error
	DeleteUnattached(ctx context.Context, id, email string) (*repository.Upload, error)
}

// EvidenceBlobs is the file storage (evidence.Client). Put never overwrites and is bounded by the client's own
// timeout, whatever its context. Delete treats a file that is already gone as deleted. Health is "ok",
// "not_configured" or "key_unavailable".
type EvidenceBlobs interface {
	Put(ctx context.Context, path string, body []byte, contentType, fileName string) error
	Delete(ctx context.Context, path string) error
	Health() string
}

// EvidenceHandler serves POST /evidence and DELETE /evidence/{id}.
type EvidenceHandler struct {
	store     EvidenceStore
	blobs     EvidenceBlobs
	installID string
	maxUpload int64
	orphanTTL time.Duration
	now       func() time.Time
}

// NewEvidenceHandler builds the handler. installID is the database's install id (rw_install): every upload's
// blob goes under claims/{installID}/. maxUpload is EVIDENCE_MAX_UPLOAD_BYTES and orphanTTL is
// EVIDENCE_ORPHAN_TTL: the upload limit does not count an upload older than that, which no claim can take.
func NewEvidenceHandler(store EvidenceStore, blobs EvidenceBlobs, installID string, maxUpload int64, orphanTTL time.Duration) *EvidenceHandler {
	return &EvidenceHandler{store: store, blobs: blobs, installID: installID, maxUpload: maxUpload, orphanTTL: orphanTTL, now: time.Now}
}

// evidenceUploadJSON is the 201 body: what the form needs to show the file and to send its id with a claim.
type evidenceUploadJSON struct {
	ID          string `json:"id"`
	FileName    string `json:"fileName"`
	SizeBytes   int64  `json:"sizeBytes"`
	ContentType string `json:"contentType"`
}

// Upload stores one file (POST /evidence, multipart/form-data with one file part) and answers 201 with its
// id. The file is not part of a claim yet: the claim names it in evidenceIds when it is sent.
func (h *EvidenceHandler) Upload(c *gin.Context) {
	// The form is read before any refusal: a reply sent while the browser is still uploading can reach it as a
	// reset connection, not the message.
	name, body, ok := h.readForm(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	if h.blobs.Health() == evidence.HealthNotConfigured {
		writeErrorCode(c, http.StatusServiceUnavailable, ErrMsgEvidenceNotConfigured, CodeEvidenceNotConfigured)
		return
	}
	email := reqctx.UserFrom(ctx).Email
	// Only uploads a claim can still take count: an expired one can never be sent and the form cannot list it, so
	// it must not hold the user at the limit until the cleanup job deletes it. The count runs before the insert
	// and takes no lock, so uploads sent in parallel can pass it together and end a few over the limit. The
	// evidence rate limit bounds that, and the cleanup job removes what no claim takes: the limit stops a runaway
	// form, it is not an exact quota.
	held, err := h.store.CountUnattached(ctx, email, h.now().Add(-h.orphanTTL))
	if err != nil {
		writeInternal(c, "evidence: count uploads failed", err)
		return
	}
	if held >= evidence.MaxUnattached {
		writeErrorCode(c, http.StatusConflict, ErrMsgUploadLimit, CodeUploadLimit)
		return
	}
	// The bytes decide the type; the part's Content-Type and file name are not trusted.
	ext, contentType, ok := evidence.SniffType(body)
	if !ok {
		writeErrorCode(c, http.StatusUnsupportedMediaType, ErrMsgUnsupportedFile, CodeUnsupportedFile)
		return
	}
	id := uuid.Must(uuid.NewV7()).String()
	path := evidence.BlobPath(h.installID, id, ext, h.now())
	fileName := evidence.CleanFileName(name)
	// The browser may give up while the file is on its way to storage, and storage may keep it anyway: the put
	// goes on without the request's cancellation, so a blob is never stored that nothing records. The client's
	// own timeout (UPSTREAM_TIMEOUT) still bounds it.
	if err := h.blobs.Put(context.WithoutCancel(ctx), path, body, contentType, fileName); err != nil {
		h.writeBlobError(c, "evidence: upload failed", err)
		return
	}
	row := repository.Upload{
		ID: id, OwnerEmail: email, BlobPath: path, FileName: fileName, ContentType: contentType, SizeBytes: int64(len(body)),
	}
	if err := h.store.CreateUpload(ctx, row); err != nil {
		// Nothing would point at the file now: take it out again.
		h.removeBlob(ctx, id, path)
		writeInternal(c, "evidence: save upload failed", err)
		return
	}
	slog.InfoContext(ctx, "evidence_uploaded", "uploadID", id, "sizeBytes", row.SizeBytes)
	writeJSON(c, http.StatusCreated, evidenceUploadJSON{ID: id, FileName: fileName, SizeBytes: row.SizeBytes, ContentType: contentType})
}

// Delete removes the caller's own upload that no claim has taken (DELETE /evidence/{id}): 204. Someone else's
// upload, one already sent with a claim and an unknown id are all the same 404.
//
// The row goes first, because that single step checks the owner and "not attached" against a claim that may
// be taking the file at the same moment. The blob goes next. If that fails the row is put back (same id and
// time), so the owner can try again and the cleanup job still knows the blob.
func (h *EvidenceHandler) Delete(c *gin.Context) {
	id, ok := uuidParam(c, "id")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	up, err := h.store.DeleteUnattached(ctx, id, reqctx.UserFrom(ctx).Email)
	if errors.Is(err, repository.ErrNotFound) {
		writeError(c, http.StatusNotFound, ErrMsgNotFound)
		return
	}
	if err != nil {
		writeInternal(c, "evidence: delete upload failed", err)
		return
	}
	// The rest does not depend on the browser staying connected.
	done := context.WithoutCancel(ctx)
	if err := h.blobs.Delete(done, up.BlobPath); err != nil {
		if restoreErr := h.store.CreateUpload(done, *up); restoreErr != nil {
			slog.ErrorContext(ctx, "evidence: put back after a failed blob delete failed; the blob is left without a row",
				"uploadID", up.ID, "err", apierror.LogSafe(restoreErr))
		}
		h.writeBlobError(c, "evidence: delete failed", err)
		return
	}
	c.Status(http.StatusNoContent)
}

// writeBlobError answers a storage failure: 503 evidence_not_configured when storage is off, otherwise 503
// evidence_unavailable with the cause (its status and code, never a URL) in the log.
func (h *EvidenceHandler) writeBlobError(c *gin.Context, msg string, err error) {
	if errors.Is(err, evidence.ErrNotConfigured) {
		writeErrorCode(c, http.StatusServiceUnavailable, ErrMsgEvidenceNotConfigured, CodeEvidenceNotConfigured)
		return
	}
	slog.ErrorContext(c.Request.Context(), msg, "err", apierror.LogSafe(err))
	writeErrorCode(c, http.StatusServiceUnavailable, ErrMsgEvidenceUnavailable, CodeEvidenceUnavailable)
}

// removeBlob deletes the blob of upload id, which has no row, on a best-effort basis, and says so in the log
// when it cannot. The log names the upload id, never the path or the file name; the cleanup job's sweep of
// unrecorded blobs picks up what is left.
func (h *EvidenceHandler) removeBlob(ctx context.Context, id, path string) {
	ctx = context.WithoutCancel(ctx)
	if err := h.blobs.Delete(ctx, path); err != nil {
		slog.ErrorContext(ctx, "evidence: remove unsaved blob failed; the blob is left without a row",
			"uploadID", id, "err", apierror.LogSafe(err))
	}
}

// readForm reads exactly one file part, part by part, so nothing is written to disk. It writes the error
// response itself, always after reading the body to the end (still capped by MaxBytesReader): a reply sent
// while the browser is still uploading can reach it as a reset connection instead of the message.
func (h *EvidenceHandler) readForm(c *gin.Context) (name string, body []byte, ok bool) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, h.maxUpload+multipartSlack)
	refuse := func(reply func()) (string, []byte, bool) {
		_, _ = io.Copy(io.Discard, c.Request.Body)
		reply()
		return "", nil, false
	}
	refuseWith := func(status int, msg string) (string, []byte, bool) {
		return refuse(func() { writeError(c, status, msg) })
	}
	mr, err := c.Request.MultipartReader()
	if err != nil {
		if errors.Is(err, http.ErrNotMultipart) {
			return refuseWith(http.StatusUnsupportedMediaType, errMsgNotMultipart)
		}
		return refuseWith(http.StatusBadRequest, ErrMsgBadRequest) // multipart/form-data without a boundary
	}
	files := 0
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return refuse(func() { h.writeFormError(c, err) })
		}
		if files++; files > 1 || p.FormName() != "file" {
			return refuseWith(http.StatusBadRequest, errMsgOneFile)
		}
		b, err := io.ReadAll(io.LimitReader(p, h.maxUpload+1))
		if err != nil {
			return refuse(func() { h.writeFormError(c, err) })
		}
		if int64(len(b)) > h.maxUpload {
			return refuseWith(http.StatusRequestEntityTooLarge, ErrMsgFileTooLarge)
		}
		name, body = p.FileName(), b
		_ = p.Close()
	}
	if _, err := io.Copy(io.Discard, c.Request.Body); err != nil {
		h.writeFormError(c, err)
		return "", nil, false
	}
	switch {
	case files != 1:
		writeError(c, http.StatusBadRequest, errMsgOneFile)
	case len(body) == 0:
		writeError(c, http.StatusBadRequest, errMsgEmptyFile)
	default:
		return name, body, true
	}
	return "", nil, false
}

// writeFormError answers a failed read of the form: 413 when the body went over the cap, 400 otherwise.
func (h *EvidenceHandler) writeFormError(c *gin.Context, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(c, http.StatusRequestEntityTooLarge, ErrMsgFileTooLarge)
		return
	}
	writeError(c, http.StatusBadRequest, ErrMsgBadRequest)
}
