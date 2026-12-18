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

-- Rewards database update: evidence retention and email copies (PR #84; Go migration 0006_rewards_evidence_retention.sql).
--
-- For a database created from an earlier schema.sql, or updated by the earlier files of this folder: run the files
-- of dbscripts/migrations that rw_applied_migrations does not list yet, in the order of their numbers, each once,
-- as the schema owner against the Rewards database, before deploying the service version that ships this change.
-- That version refuses to start until the Go migration above is recorded in rw_applied_migrations, which the last
-- statement of this file does. Use the mysql client, and not with --force: with it, a failed statement would be
-- followed by the tracking row. If a run stops halfway, run the file again: it is safe to replay.
-- A new database does not need this file: schema.sql already contains it.

SET NAMES utf8mb4 COLLATE utf8mb4_0900_ai_ci;
SET time_zone = '+00:00';

-- Rewards schema: evidence retention, and copies (CC) of an email. The evidence_retention job deletes the uploaded
-- files of an approved, rejected or withdrawn claim once REWARDS_EVIDENCE_RETENTION_DAYS have passed since it reached
-- that state, and emails the claimant with People Operations in CC. Two tables, so that no M1 table is altered (the service's rule: sqlc does not
-- see a guarded ALTER, and a plain one cannot be replayed); this file only adds them (CREATE TABLE IF NOT EXISTS, so a
-- run stopped halfway can be replayed in full), and 0001 to 0005 are never edited.
-- rw_claim_evidence_deletions has one row per claim whose files the job deleted, written in the transaction that
-- deletes the claim's rw_evidence_files rows: deleted_at is when, and the claim's detail shows it (evidenceDeletedAt,
-- and an EVIDENCE_DELETED line in its history, made from this row: rw_claim_events.type is an M1 ENUM, so the line is
-- not a row there). It holds no file name, type or size: those went with the files. claim_id has the claim's
-- collation (ascii_bin): MySQL refuses a foreign key between columns of different collations (error 3780).
-- rw_email_outbox_cc holds the addresses an outbox row is copied to, one row each; an email with no copy has no row.
-- cc_email compares byte for byte like every stored email (utf8mb4_0900_bin, NO PAD) and is stored lower-cased, which
-- ck_email_outbox_cc_cc_email_lower enforces. A row goes with its email (ON DELETE CASCADE on
-- fk_email_outbox_cc_outbox), so the outbox retention, which deletes rows 30 days after they were queued, takes the
-- copies' addresses with them, and a binary that knows no copies (after a rollback, or during a rolling deploy) can
-- still delete an email that has one.

CREATE TABLE IF NOT EXISTS rw_claim_evidence_deletions (
    claim_id   CHAR(36)    CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    deleted_at DATETIME(6) NOT NULL,
    PRIMARY KEY (claim_id),
    CONSTRAINT fk_claim_evidence_deletions_claim FOREIGN KEY (claim_id) REFERENCES rw_claims (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS rw_email_outbox_cc (
    outbox_id BIGINT       NOT NULL,
    cc_email  VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL,
    PRIMARY KEY (outbox_id, cc_email),
    CONSTRAINT fk_email_outbox_cc_outbox FOREIGN KEY (outbox_id) REFERENCES rw_email_outbox (id) ON DELETE CASCADE,
    CONSTRAINT ck_email_outbox_cc_cc_email_lower CHECK (cc_email = LOWER(cc_email))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
INSERT IGNORE INTO rw_applied_migrations (filename) VALUES ('0006_rewards_evidence_retention.sql');
