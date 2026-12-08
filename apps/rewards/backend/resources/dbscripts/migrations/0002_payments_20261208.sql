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

-- Rewards database update: the payout payments (PR #65; Go migration 0004_rewards_payments.sql).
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

-- Rewards schema, milestone 2: the payout. An approval writes one payment row, in the transaction that approves the
-- claim, so a claim is approved exactly when its payment exists (the claim_id primary key makes it at most one). The
-- coins are sent afterwards, by the retry job, from the treasury, and the row records how that went. This file only adds a table
-- (CREATE TABLE IF NOT EXISTS, so a run stopped halfway can be replayed in full); 0001 to 0003 are never edited.
-- claim_id is the claim's id with the claim's collation (ascii_bin): MySQL refuses a foreign key between columns of
-- different collations (error 3780). reference is what transaction-service is given as the transfer's caller
-- reference ("rewards:claim:" and the claim id, 50 characters; its pattern allows 66), so one claim can never be paid
-- twice; uq_payments_reference holds that on this side too, and ck_payments_reference holds that the reference is
-- the claim's, byte for byte (the columns are ascii_bin, which ignores trailing spaces, so the comparison is made on
-- binary strings), so a payment can never be stored under another claim's reference or under none. amount and
-- to_address are the claim's coins and wallet as they were at the approval (the claim never changes after), and
-- from_address is the treasury wallet the coins left, known once the transfer is found.
-- status is PENDING until the first attempt ends, then PAID or FAILED; a FAILED row is tried again when
-- next_attempt_at comes (NULL means no retry is planned). attempts counts attempts that ended. next_attempt_at is only
-- the back-off, when the row is next due for the retry job. leased_until is only the lease the retry job holds on the
-- row while it pays (the job's claim sets it): while it is in the future the job's claim skips the row and a retry by
-- hand is refused (409 payment_in_progress), whatever the status; an outcome sets it back to NULL, and a job that died
-- leaves it to lapse. An inserted row is due at once (next_attempt_at is the approval's instant) and has no lease: the
-- approval pays nothing, the retry job does. A retry by hand makes the row due now (next_attempt_at) and changes
-- nothing else.
-- failure_code is a short code from the code (never the service's answer, which can echo an address) and is set
-- exactly while the row is FAILED (ck_payments_failed); paid_at exactly when it is PAID (ck_payments_paid).
-- failed_since is when the current run of failures began: it is kept across failures and cleared by PAID, and the
-- daily digest reads it.
-- idx_payments_due serves the retry job's claim (PENDING and FAILED rows whose next_attempt_at has come, then tested
-- against leased_until); idx_payments_status_created serves the People Operations list, oldest first or newest first
-- within a status.
-- The table holds no email column: the claimant is the claim's, and a payment is read joined to its claim.

CREATE TABLE IF NOT EXISTS rw_payments (
    claim_id        CHAR(36)     CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    reference       VARCHAR(66)  CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    amount          INT          NOT NULL,
    to_address      VARCHAR(128) NOT NULL,
    from_address    VARCHAR(128) NULL,
    status          ENUM('PENDING','PAID','FAILED') NOT NULL DEFAULT 'PENDING',
    failure_code    VARCHAR(40)  CHARACTER SET ascii COLLATE ascii_bin NULL,
    attempts        INT          NOT NULL DEFAULT 0,
    next_attempt_at DATETIME(6)  NULL,
    leased_until    DATETIME(6)  NULL,
    failed_since    DATETIME(6)  NULL,
    paid_at         DATETIME(6)  NULL,
    created_at      DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at      DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    PRIMARY KEY (claim_id),
    UNIQUE KEY uq_payments_reference (reference),
    KEY idx_payments_due (status, next_attempt_at),
    KEY idx_payments_status_created (status, created_at),
    CONSTRAINT fk_payments_claim FOREIGN KEY (claim_id) REFERENCES rw_claims (id),
    CONSTRAINT ck_payments_amount CHECK (amount > 0),
    CONSTRAINT ck_payments_reference CHECK (CAST(reference AS BINARY) = CAST(CONCAT('rewards:claim:', claim_id) AS BINARY)),
    CONSTRAINT ck_payments_paid CHECK ((status = 'PAID') = (paid_at IS NOT NULL)),
    CONSTRAINT ck_payments_failed CHECK ((status = 'FAILED') = (failure_code IS NOT NULL))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
INSERT IGNORE INTO rw_applied_migrations (filename) VALUES ('0004_rewards_payments.sql');
