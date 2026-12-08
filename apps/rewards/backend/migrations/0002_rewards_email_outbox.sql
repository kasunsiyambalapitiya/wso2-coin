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

-- Rewards schema, milestone 2: the email outbox. A row is queued in the transaction of the change that causes the
-- email (a new claim, a rejection), so an email exists exactly when its change was committed; the email_outbox job
-- sends it afterwards, retrying with a backoff. This file only adds a table (CREATE TABLE IF NOT EXISTS, so a run
-- stopped halfway can be replayed in full); 0001 is never edited.
-- dedupe_key makes a queued email idempotent (for example claim_waiting:<claim id>): a second insert with the same
-- key is ignored. template and dedupe_key are ASCII, set by the code, and compared byte for byte.
-- to_email compares byte for byte like every stored email (utf8mb4_0900_bin, NO PAD) and is stored lower-cased,
-- which ck_email_outbox_to_email_lower enforces. last_error holds the reason of a failed send, as apierror.LogSafe
-- tells it: an HTTP status, a MySQL error number or the transport error text, never the email service's response,
-- which can echo an address.
-- payload_json holds what the template needs and never evidence content (no note, link or file).
-- idx_email_outbox_due serves the sender's claim: PENDING rows whose next_attempt_at has come.

CREATE TABLE IF NOT EXISTS rw_email_outbox (
    id              BIGINT       NOT NULL AUTO_INCREMENT,
    template        VARCHAR(40)  CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    to_email        VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL,
    payload_json    JSON         NOT NULL,
    status          ENUM('PENDING','SENT','FAILED') NOT NULL DEFAULT 'PENDING',
    attempts        INT          NOT NULL DEFAULT 0,
    next_attempt_at DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    last_error      VARCHAR(256) NULL,
    dedupe_key      VARCHAR(120) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    created_at      DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    sent_at         DATETIME(6)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_email_outbox_dedupe (dedupe_key),
    KEY idx_email_outbox_due (status, next_attempt_at),
    CONSTRAINT ck_email_outbox_to_email_lower CHECK (to_email = LOWER(to_email)),
    CONSTRAINT ck_email_outbox_attempts CHECK (attempts >= 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
