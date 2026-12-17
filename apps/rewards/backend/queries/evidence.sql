-- Copyright (c) 2026 WSO2 LLC. (https://www.wso2.com).
--
-- WSO2 LLC. licenses this file to you under the Apache License,
-- Version 2.0 (the "License"); you may not use this file except
-- in compliance with the License.
-- You may obtain a copy of the License at
--
-- http://www.apache.org/licenses/LICENSE-2.0
--
-- Unless required by applicable law or agreed to in writing,
-- software distributed under the License is distributed on an
-- "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
-- KIND, either express or implied.  See the License for the
-- specific language governing permissions and limitations
-- under the License.

-- Evidence uploads (backend-spec §7.2, §8.4). A row is unattached (claim_id and attached_at NULL) from the
-- upload until a claim is sent with it.

-- name: CreateEvidenceFile :exec
INSERT INTO rw_evidence_files (id, owner_email, blob_path, file_name, content_type, size_bytes, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: CountUnattachedEvidence :one
-- How many uploads a user holds that a claim can still take: unattached and created after the cutoff (now minus
-- EVIDENCE_ORPHAN_TTL, the line a send draws: an upload on it is refused too). Behind the 10-upload limit. An
-- expired upload can never be sent and the form cannot list it, so it must not count until the cleanup job runs.
SELECT COUNT(*) FROM rw_evidence_files WHERE owner_email = ? AND claim_id IS NULL AND created_at > ?;

-- name: GetUnattachedEvidenceForUpdate :one
-- The caller's own unattached upload, locked: a claim that wants to take it waits until the delete is done,
-- then finds it gone. Someone else's, an attached one and an unknown id all give no row.
SELECT id, owner_email, claim_id, blob_path, file_name, content_type, size_bytes, created_at, attached_at
FROM rw_evidence_files
WHERE id = ? AND owner_email = ? AND claim_id IS NULL
FOR UPDATE;

-- name: DeleteEvidenceFile :exec
DELETE FROM rw_evidence_files WHERE id = ?;

-- name: LockEvidenceForClaim :many
-- The caller's uploads among ids, locked for the send: a delete of one of them waits until the claim is stored,
-- then finds it attached. Someone else's and unknown ids give no row; the caller checks the rest.
SELECT id, claim_id, created_at
FROM rw_evidence_files
WHERE owner_email = sqlc.arg(owner_email) AND id IN (sqlc.slice('ids'))
ORDER BY id
FOR UPDATE;

-- name: AttachEvidence :exec
UPDATE rw_evidence_files SET claim_id = sqlc.arg(claim_id), attached_at = sqlc.arg(attached_at)
WHERE id IN (sqlc.slice('ids'));

-- name: ListClaimEvidence :many
-- A claim's files, in upload order.
SELECT id, owner_email, claim_id, blob_path, file_name, content_type, size_bytes, created_at, attached_at
FROM rw_evidence_files
WHERE claim_id = ?
ORDER BY created_at, id;

-- name: ListOrphanUploads :many
-- The cleanup job's candidates: unattached uploads created before the cutoff, oldest first.
SELECT id, owner_email, claim_id, blob_path, file_name, content_type, size_bytes, created_at, attached_at
FROM rw_evidence_files
WHERE claim_id IS NULL AND created_at < ?
ORDER BY created_at, id
LIMIT ?;

-- name: DeleteOrphanUpload :execrows
-- The cleanup's delete of a row, before its blob. It removes the row only while it is unattached: a row a claim
-- took is left, with its blob, and 0 rows is for the caller to report, not hide.
DELETE FROM rw_evidence_files WHERE id = ? AND claim_id IS NULL;

-- name: UploadIsAttached :one
-- Whether a claim has taken the upload: told apart from "already deleted" after DeleteOrphanUpload removed 0 rows.
SELECT COUNT(*) FROM rw_evidence_files WHERE id = ? AND claim_id IS NOT NULL;

-- name: ListKnownBlobPaths :many
-- Which of these blob paths have a row, attached or not.
SELECT blob_path FROM rw_evidence_files WHERE blob_path IN (sqlc.slice('paths'));

-- name: ListClaimsPastRetention :many
-- The evidence retention (migration 0006). The evidence_retention job's candidates: claims in one of the statuses (repository.retentionStatuses, the one place
-- that says which) decided before the cutoff that still have an uploaded file, the oldest decision first. Once its
-- files are gone a claim is never chosen again. The scan reads the claims of those statuses
-- (idx_claims_status_kind_created) and each one's files by idx_evidence_files_claim_created; it runs once an hour.
SELECT c.id, c.claim_no
FROM rw_claims c
WHERE c.status IN (sqlc.slice('statuses')) AND c.decided_at < sqlc.arg(decided_before)
  AND EXISTS (SELECT 1 FROM rw_evidence_files f WHERE f.claim_id = c.id)
ORDER BY c.decided_at, c.id
LIMIT ?;

-- name: LockClaimEvidence :many
-- A claim's files, locked, in upload order, for the retention's delete: a second run that reaches the same claim waits,
-- then finds none.
SELECT id, blob_path FROM rw_evidence_files WHERE claim_id = ? ORDER BY created_at, id FOR UPDATE;

-- name: DeleteClaimEvidence :exec
-- The retention's delete of a claim's file rows, before their blobs: a blob whose row is gone is the cleanup sweep's
-- to delete when the job's own delete fails.
DELETE FROM rw_evidence_files WHERE claim_id = ?;

-- name: InsertEvidenceDeletion :exec
-- Records that the claim's files were deleted at the end of the retention. A claim that already has its row keeps its
-- first time.
INSERT INTO rw_claim_evidence_deletions (claim_id, deleted_at) VALUES (?, ?) ON DUPLICATE KEY UPDATE claim_id = claim_id;

-- name: GetEvidenceDeletion :one
-- When the claim's files were deleted at the end of the retention; no row for a claim whose files were not.
SELECT deleted_at FROM rw_claim_evidence_deletions WHERE claim_id = ?;
