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

-- Rewards schema, milestone 1: the activity catalog, claims with their evidence, yearly quotas, the job
-- state and the install id (backend-spec §7). Every table carries the rw_ prefix (database team rule); constraint and
-- index names leave it out: uq_ unique, idx_ plain, fk_ foreign key, ck_ check. Constraint names are unique
-- per schema in MySQL, so each names its table.
-- Slugs (catalog ids) are ASCII and compared byte for byte; claim, upload and request ids are CHAR(36) ascii
-- generated in Go. Times are DATETIME(6) in UTC. Rows that claims point at are never hard-deleted: a retired
-- activity is set active = false.
-- Every stored email (user_email, owner_email, approver_email, organizer_email, decided_by_email, actor_email)
-- compares byte for byte (utf8mb4_0900_bin, a NO PAD collation: a trailing space is a difference too, which
-- utf8mb4_bin, PAD SPACE in MySQL 8.4, would ignore): an accent-insensitive collation would let two different
-- addresses share a claim list, a quota or a hackathon name, and milestone 2 authorizes leads, organizers and
-- deciders by comparing these columns, so a look-alike address must not match. event_key is the same: Go has
-- already folded case, accents and punctuation (claims.EventKey), so MySQL must not fold any further.
-- Because they compare byte for byte, every email is stored lower-cased, as the signed-in user's email is: a
-- ck_<table>_<column>_lower CHECK on each column refuses a capital, so a stray one fails the write instead of
-- hiding the row from its owner or approver.
-- Text lengths count characters, not bytes (utf8mb4): a 500-character note of emoji, Sinhala or Tamil fits.
-- rw_applied_migrations is created by the migrator itself, not here.
-- The whole milestone 1 schema is in this one file; later milestones add new numbered files. Until the first
-- deploy this file is still edited in place. Once it has been applied anywhere it is never edited again:
-- rw_applied_migrations records file names, not contents, so an edited applied file would go unnoticed (and
-- CREATE TABLE IF NOT EXISTS would hide it). Every change after that is a new numbered file.

CREATE TABLE IF NOT EXISTS rw_categories (
    id         VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    name       VARCHAR(120) NOT NULL,
    caption    VARCHAR(200) NOT NULL DEFAULT '',
    sort_order INT          NOT NULL DEFAULT 0,
    active     BOOLEAN      NOT NULL DEFAULT TRUE,
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS rw_subcategories (
    id          VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    category_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    name        VARCHAR(120) NOT NULL,
    sort_order  INT          NOT NULL DEFAULT 0,
    active      BOOLEAN      NOT NULL DEFAULT TRUE,
    PRIMARY KEY (id),
    KEY idx_subcategories_category_sort (category_id, sort_order),
    CONSTRAINT fk_subcategories_category FOREIGN KEY (category_id) REFERENCES rw_categories (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS rw_activities (
    id             VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    subcategory_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    name           VARCHAR(200) NOT NULL,
    hint           VARCHAR(300) NULL,
    coins          INT          NOT NULL,
    max_per_year   TINYINT      NULL,
    limit_text     VARCHAR(60)  NULL, -- overrides the UI's limit wording ("Once", "Every anniversary")
    approver       ENUM('LEAD','PEOPLE_OPS','HOUSE_OR_PEOPLE_OPS','ORGANIZER','ORGANIZER_OR_PEOPLE_OPS','AUTOMATIC') NOT NULL,
    event_group    VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL, -- 'hackathon' on both hackathon rows
    automatic      BOOLEAN      NOT NULL DEFAULT FALSE,
    sort_order     INT          NOT NULL DEFAULT 0,
    active         BOOLEAN      NOT NULL DEFAULT TRUE,
    created_at     DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at     DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    KEY idx_activities_subcategory_sort (subcategory_id, sort_order),
    CONSTRAINT fk_activities_subcategory FOREIGN KEY (subcategory_id) REFERENCES rw_subcategories (id),
    CONSTRAINT ck_activities_coins CHECK (coins > 0),
    CONSTRAINT ck_activities_max_per_year CHECK (max_per_year IS NULL OR max_per_year > 0),
    CONSTRAINT ck_activities_automatic CHECK (automatic = (approver = 'AUTOMATIC'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- A claim carries a snapshot of its activity, approver and House, so it stays readable and its coins stay
-- fixed when the catalog changes (design D6). claim_no is NULL for the instant between the insert, which
-- gives the row its seq, and the update that sets RW- + seq in the same transaction; a unique index allows
-- any number of NULLs.
CREATE TABLE IF NOT EXISTS rw_claims (
    id                CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    seq               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    claim_no          VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NULL,
    user_email        VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL,
    user_id           VARCHAR(128) NOT NULL,
    client_request_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    activity_id       VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    activity_name     VARCHAR(200) NOT NULL,
    category_name     VARCHAR(120) NOT NULL,
    subcategory_name  VARCHAR(120) NOT NULL,
    coins             INT          NOT NULL,
    approver_kind     ENUM('LEAD','ORGANIZER','PEOPLE_OPS','HOUSE_OR_PEOPLE_OPS') NOT NULL,
    approver_email    VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NULL,
    approver_name     VARCHAR(200) NULL,
    house_id          INT          NULL,
    house_name        VARCHAR(120) NULL,
    event_name        VARCHAR(120) NULL,
    event_key         VARCHAR(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NULL,
    date_completed    DATE         NOT NULL,
    note              VARCHAR(500) NOT NULL,
    wallet_address    VARCHAR(128) NOT NULL,
    -- Set when the claim took a rw_claim_quota slot at send time. Withdraw and reject give the slot back only
    -- when it is set, so a catalog change after the send cannot unbalance the count: it snapshots the limit
    -- the way coins snapshots the value.
    counts_toward_limit BOOLEAN    NOT NULL DEFAULT FALSE,
    organizer_email   VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NULL,
    status            ENUM('WAITING','APPROVED','REJECTED','WITHDRAWN') NOT NULL,
    decision_reason   VARCHAR(500) NULL,
    decided_by_email  VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NULL,
    decided_by_name   VARCHAR(200) NULL,
    decided_at        DATETIME(6)  NULL,
    version           INT          NOT NULL DEFAULT 1,
    created_at        DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at        DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    UNIQUE KEY uq_claims_seq (seq),
    UNIQUE KEY uq_claims_claim_no (claim_no),
    UNIQUE KEY uq_claims_request (user_email, client_request_id),
    KEY idx_claims_user_created (user_email, created_at),
    KEY idx_claims_user_status (user_email, status),
    KEY idx_claims_activity (activity_id),
    -- The approver queues of milestone 2, waiting claims oldest first: a lead's or an organizer's by the email on
    -- the claim; People Operations' (every waiting claim, or one approver kind) and a House's by status and kind;
    -- and an approver's own past decisions, newest first.
    KEY idx_claims_approver_status_created (approver_email, status, created_at),
    KEY idx_claims_organizer_status_created (organizer_email, status, created_at),
    KEY idx_claims_status_kind_created (status, approver_kind, created_at),
    KEY idx_claims_decided_by_decided (decided_by_email, decided_at),
    CONSTRAINT fk_claims_activity FOREIGN KEY (activity_id) REFERENCES rw_activities (id),
    CONSTRAINT ck_claims_coins CHECK (coins > 0),
    CONSTRAINT ck_claims_version CHECK (version > 0),
    -- A House exists exactly when the House approves; with no House on the HR record the claim falls back to
    -- PEOPLE_OPS (backend-spec §8).
    CONSTRAINT ck_claims_house CHECK ((approver_kind = 'HOUSE_OR_PEOPLE_OPS') = (house_id IS NOT NULL)),
    -- A Lead or Organizer claim names the person who decides it, and an Organizer claim keeps the organizer the
    -- employee named: without them it would wait in nobody's queue. The claim flow falls back to PEOPLE_OPS
    -- rather than store either kind without its email.
    CONSTRAINT ck_claims_approver_named CHECK (approver_kind NOT IN ('LEAD', 'ORGANIZER') OR approver_email IS NOT NULL),
    CONSTRAINT ck_claims_organizer_named CHECK (approver_kind <> 'ORGANIZER' OR organizer_email IS NOT NULL),
    -- A claim has a decision time exactly when it is decided. WAITING and WITHDRAWN carry none, so a withdrawal
    -- must leave decided_at NULL, and a decision sets it in the same statement as the status.
    CONSTRAINT ck_claims_decided CHECK ((status IN ('APPROVED', 'REJECTED')) = (decided_at IS NOT NULL)),
    CONSTRAINT ck_claims_user_email_lower CHECK (user_email = LOWER(user_email)),
    CONSTRAINT ck_claims_approver_email_lower CHECK (approver_email = LOWER(approver_email)),
    CONSTRAINT ck_claims_organizer_email_lower CHECK (organizer_email = LOWER(organizer_email)),
    CONSTRAINT ck_claims_decided_by_email_lower CHECK (decided_by_email = LOWER(decided_by_email))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS rw_claim_links (
    id         BIGINT NOT NULL AUTO_INCREMENT,
    claim_id   CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    url        VARCHAR(2048) NOT NULL,
    sort_order INT NOT NULL DEFAULT 0,
    PRIMARY KEY (id),
    KEY idx_claim_links_claim_sort (claim_id, sort_order),
    CONSTRAINT fk_claim_links_claim FOREIGN KEY (claim_id) REFERENCES rw_claims (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS rw_claim_events (
    id          BIGINT NOT NULL AUTO_INCREMENT,
    claim_id    CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    type        ENUM('SUBMITTED','WITHDRAWN','APPROVED','REJECTED') NOT NULL,
    actor_email VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL,
    actor_name  VARCHAR(200) NULL,
    at          DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    detail      JSON         NULL,
    PRIMARY KEY (id),
    KEY idx_claim_events_claim (claim_id, id),
    CONSTRAINT fk_claim_events_claim FOREIGN KEY (claim_id) REFERENCES rw_claims (id),
    CONSTRAINT ck_claim_events_actor_email_lower CHECK (actor_email = LOWER(actor_email))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- Yearly limits: the single count of waiting and approved claims per user, activity and year. It changes only
-- in the same transaction as the claim's state change (backend-spec §8.3).
CREATE TABLE IF NOT EXISTS rw_claim_quota (
    user_email  VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL,
    activity_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    year        SMALLINT NOT NULL,
    used        TINYINT  NOT NULL DEFAULT 0,
    PRIMARY KEY (user_email, activity_id, year),
    CONSTRAINT fk_claim_quota_activity FOREIGN KEY (activity_id) REFERENCES rw_activities (id),
    CONSTRAINT ck_claim_quota_used CHECK (used >= 0),
    CONSTRAINT ck_claim_quota_user_email_lower CHECK (user_email = LOWER(user_email))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- One row per waiting or approved claim that has an event name (a hackathon). The primary key is what
-- stops two parallel claims for one hackathon in a year (design §5.9).
CREATE TABLE IF NOT EXISTS rw_claim_event_keys (
    user_email  VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL,
    event_group VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    event_key   VARCHAR(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL,
    year        SMALLINT NOT NULL,
    claim_id    CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    PRIMARY KEY (user_email, event_group, event_key, year),
    KEY idx_claim_event_keys_claim (claim_id),
    CONSTRAINT fk_claim_event_keys_claim FOREIGN KEY (claim_id) REFERENCES rw_claims (id),
    CONSTRAINT ck_claim_event_keys_user_email_lower CHECK (user_email = LOWER(user_email))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- An upload is unattached (claim_id and attached_at NULL) until a claim is sent with it; the cleanup job
-- deletes unattached rows and their blobs after the orphan TTL.
CREATE TABLE IF NOT EXISTS rw_evidence_files (
    id           CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    owner_email  VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL,
    claim_id     CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NULL,
    blob_path    VARCHAR(255) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    file_name    VARCHAR(255) NOT NULL,
    content_type VARCHAR(100) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    size_bytes   BIGINT      NOT NULL,
    created_at   DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    attached_at  DATETIME(6) NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_evidence_files_blob_path (blob_path),
    KEY idx_evidence_files_owner_claim (owner_email, claim_id),
    KEY idx_evidence_files_claim_created (claim_id, created_at),
    CONSTRAINT fk_evidence_files_claim FOREIGN KEY (claim_id) REFERENCES rw_claims (id),
    CONSTRAINT ck_evidence_files_size CHECK (size_bytes > 0),
    CONSTRAINT ck_evidence_files_attached CHECK ((claim_id IS NULL) = (attached_at IS NULL)),
    CONSTRAINT ck_evidence_files_owner_email_lower CHECK (owner_email = LOWER(owner_email))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS rw_job_state (
    job         VARCHAR(40)  NOT NULL,
    job_cursor  VARCHAR(100) NULL,
    last_run_at DATETIME(6)  NULL,
    last_status VARCHAR(20)  NULL,
    PRIMARY KEY (job)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- One row: this database's install id, made once by MySQL's UUID() (lower-case, with dashes). Every evidence
-- blob of this database lives under claims/{install_id}/, and the cleanup job lists and deletes nothing else, so
-- two databases pointed at one container never delete each other's files. A replay keeps the row (and the id);
-- the server refuses to start without it. A restored database keeps its id; a recreated one gets a new id and
-- leaves the old one's files alone.
CREATE TABLE IF NOT EXISTS rw_install (
    id         TINYINT UNSIGNED NOT NULL DEFAULT 1,
    install_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    CONSTRAINT ck_install_single CHECK (id = 1)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

INSERT INTO rw_install (id, install_id) VALUES (1, UUID()) ON DUPLICATE KEY UPDATE id = id;
