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

-- Rewards database: creation script for a new, empty database.
--
-- Run it once, in one session, as the schema owner (a user that may create tables) against the empty Rewards
-- database, before deploying the service. Use the mysql client or a tool that keeps one session (the catalog
-- guard below is a session variable), and not with --force: with it, a failed statement would be followed by the
-- tracking row of its migration. The service refuses to start until the newest migration of the Go code
-- (migrations/) is recorded in rw_applied_migrations and rw_install holds the install id; this script records
-- every migration it contains, and 0001 makes the install id.
--
-- It creates rw_applied_migrations, applies each migration in order and records it, and loads the starting
-- activity catalog right after 0001. A second run changes nothing while the catalog still has a category: every
-- table is CREATE TABLE IF NOT EXISTS, the install id is kept, and the catalog is loaded only when there is no
-- category row, so a row that was deleted or changed stays that way. The guard reads the categories only, which is
-- enough on the new database this script is for (no catalog audit rows can exist yet); make seed also reads the audit
-- and so never seeds a catalog whose items were all deleted.
--
-- A database that already exists is not created again: run the files of dbscripts/migrations that
-- rw_applied_migrations does not list yet, in order (README, "Database scripts for DevOps"). Afterwards
-- SELECT filename FROM rw_applied_migrations must list every migration of the release: the service checks only the
-- newest, so a skipped one would go unnoticed.
--
-- Every PR that changes the database adds its migration's body to this file (with its rw_applied_migrations row)
-- and a file to dbscripts/migrations, besides the Go migration in migrations/.

SET NAMES utf8mb4 COLLATE utf8mb4_0900_ai_ci;
SET time_zone = '+00:00';

CREATE TABLE IF NOT EXISTS rw_applied_migrations (
    filename   VARCHAR(255) NOT NULL,
    applied_at DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (filename)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- Migration 0001_rewards_schema.sql (migrations/0001_rewards_schema.sql; its comments are its own)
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
INSERT IGNORE INTO rw_applied_migrations (filename) VALUES ('0001_rewards_schema.sql');

-- Starting activity catalog (design section 4): exactly what make seed writes into an empty database, for the
-- schema of the first migration, so a later migration that touches the catalog runs on top of it. One
-- transaction, loaded only when rw_categories is empty, which is read once before the first insert: a run that
-- stops inside it loads nothing, and a second run never brings back a row that was deleted or changed while a
-- category is left (see the header).
START TRANSACTION;
SET @rw_catalog_empty = (SELECT COUNT(*) = 0 FROM rw_categories);
INSERT INTO rw_categories (id, name, caption, sort_order, active)
SELECT 'house', 'House', 'Roles and wins', 1, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_categories (id, name, caption, sort_order, active)
SELECT 'learning', 'Learning', 'Certifications, hackathons', 2, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_categories (id, name, caption, sort_order, active)
SELECT 'sustainability', 'Sustainability', 'Volunteering, mentoring, CSR', 3, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_categories (id, name, caption, sort_order, active)
SELECT 'culture', 'Culture', 'Onboarding, safety', 4, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_categories (id, name, caption, sort_order, active)
SELECT 'tenure', 'Tenure', 'Added automatically', 5, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_categories (id, name, caption, sort_order, active)
SELECT 'achievements', 'Achievements', 'National, titles, competitions', 6, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'house-roles', 'house', 'Roles', 1, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'house-wins', 'house', 'Wins', 2, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'certifications', 'learning', 'Certifications', 3, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'hackathons', 'learning', 'Hackathons', 4, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'volunteering', 'sustainability', 'Volunteering', 5, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'mentoring', 'sustainability', 'Mentoring', 6, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'green-office', 'sustainability', 'Green office', 7, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'csr-leadership', 'sustainability', 'CSR leadership', 8, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'onboarding', 'culture', 'Onboarding', 9, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'safety', 'culture', 'Safety', 10, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'tenure-fixed-term', 'tenure', 'Interns and 1-year fixed-term', 11, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'tenure-permanent', 'tenure', 'Permanent employees', 12, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'national-level', 'achievements', 'National level', 13, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'titles-awards', 'achievements', 'Titles and awards', 14, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'competitions', 'achievements', 'Competitions', 15, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'house-role', 'house-roles', 'House Captain or Committee role (for the year)', NULL, 5, 1, NULL, 'HOUSE_OR_PEOPLE_OPS', NULL, FALSE, 1, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'house-win', 'house-wins', 'Member of the winning House in a global House activity', NULL, 3, NULL, NULL, 'HOUSE_OR_PEOPLE_OPS', NULL, FALSE, 2, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'external-certification', 'certifications', 'External certification passed (job-related)', NULL, 10, NULL, NULL, 'LEAD', NULL, FALSE, 3, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'hackathon-take-part', 'hackathons', 'Take part in a hackathon', 'Won it? Claim "Win a hackathon" instead. One claim per hackathon.', 8, NULL, NULL, 'PEOPLE_OPS', 'hackathon', FALSE, 4, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'hackathon-win', 'hackathons', 'Win a hackathon', NULL, 10, NULL, NULL, 'PEOPLE_OPS', 'hackathon', FALSE, 5, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'volunteer', 'volunteering', 'Take part in a CSR, community, environmental or blood donation activity', NULL, 5, NULL, NULL, 'ORGANIZER', NULL, FALSE, 6, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'mentor', 'mentoring', 'Mentor students or a community group', NULL, 8, NULL, NULL, 'HOUSE_OR_PEOPLE_OPS', NULL, FALSE, 7, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'green-office-lead', 'green-office', 'Lead a green office or sustainability initiative', NULL, 10, NULL, NULL, 'PEOPLE_OPS', NULL, FALSE, 8, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'csr-lead', 'csr-leadership', 'Organize or lead a CSR activity', NULL, 15, NULL, NULL, 'ORGANIZER_OR_PEOPLE_OPS', NULL, FALSE, 9, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'onboarding-buddy', 'onboarding', 'Onboarding buddy for a new joiner (up to twice a year)', NULL, 5, 2, NULL, 'PEOPLE_OPS', NULL, FALSE, 10, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'fire-marshal', 'safety', 'Fire Marshal (for the year)', NULL, 5, 1, NULL, 'PEOPLE_OPS', NULL, FALSE, 11, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'tenure-3-months', 'tenure-fixed-term', '3 months of service (once)', NULL, 3, NULL, 'Once', 'AUTOMATIC', NULL, TRUE, 12, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'tenure-anniversary', 'tenure-permanent', 'Every work anniversary from 12 months', NULL, 5, NULL, 'Every anniversary', 'AUTOMATIC', NULL, TRUE, 13, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'national-representation', 'national-level', 'Represent your country at national level', NULL, 25, NULL, NULL, 'PEOPLE_OPS', NULL, FALSE, 14, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'title-or-award', 'titles-awards', 'Win a national or international title or award outside work', NULL, 25, NULL, NULL, 'PEOPLE_OPS', NULL, FALSE, 15, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'inter-company-competition', 'competitions', 'Represent WSO2 in a mercantile or inter-company competition', NULL, 10, NULL, NULL, 'PEOPLE_OPS', NULL, FALSE, 16, TRUE
FROM DUAL WHERE @rw_catalog_empty;
COMMIT;

-- Migration 0002_rewards_email_outbox.sql (migrations/0002_rewards_email_outbox.sql; its comments are its own)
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
INSERT IGNORE INTO rw_applied_migrations (filename) VALUES ('0002_rewards_email_outbox.sql');

-- Migration 0003_rewards_catalog_audit.sql (migrations/0003_rewards_catalog_audit.sql; its comments are its own)
-- Rewards schema, milestone 2: the catalog audit. Every write a catalog manager makes to a category, a sub-category
-- or an activity adds one row, in the transaction of the write, so a change exists exactly when its audit row does.
-- The number of an item's rows is its version (plan's call 4): an edit names the version it read and is refused when
-- another has written since, and a seeded item has no row and so is at version 0. That needs no column on the three
-- catalog tables, which this milestone does not alter. This file only adds a table (CREATE TABLE IF NOT EXISTS, so a
-- run stopped halfway can be replayed in full); 0001 and 0002 are never edited.
-- There is no foreign key: the row outlives the item it describes, which a delete removes. entity_id is the slug of
-- the item, ASCII and compared byte for byte, and entity_type tells a category from a sub-category of the same slug.
-- action is created, updated, moved_up, moved_down, retired, restored or deleted, and ck_catalog_audit_action refuses
-- any other word (the column compares byte for byte, so a capital is another word). before_json and after_json hold
-- the item's editable fields, active and sort_order as they were and as they became (NULL before a create and after a
-- delete, which ck_catalog_audit_before_json and ck_catalog_audit_after_json hold to: before is NULL exactly for a
-- create, after exactly for a delete); they are database data for the people who manage the catalog, never log output.
-- actor_email compares byte for byte like every stored email (utf8mb4_0900_bin, NO PAD) and is stored lower-cased,
-- which ck_catalog_audit_actor_email_lower enforces.
-- idx_catalog_audit_entity serves the item's version (a count) and its history. The list of every change, newest first,
-- reads the primary key backwards (id orders it, not at), so the table has no index on the time.

CREATE TABLE IF NOT EXISTS rw_catalog_audit (
    id          BIGINT       NOT NULL AUTO_INCREMENT,
    entity_type ENUM('CATEGORY','SUBCATEGORY','ACTIVITY') NOT NULL,
    entity_id   VARCHAR(64)  CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    action      VARCHAR(20)  CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    actor_email VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL,
    actor_name  VARCHAR(200) NULL,
    at          DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    before_json JSON         NULL,
    after_json  JSON         NULL,
    PRIMARY KEY (id),
    KEY idx_catalog_audit_entity (entity_type, entity_id, id),
    CONSTRAINT ck_catalog_audit_actor_email_lower CHECK (actor_email = LOWER(actor_email)),
    CONSTRAINT ck_catalog_audit_action CHECK (action IN ('created','updated','moved_up','moved_down','retired','restored','deleted')),
    CONSTRAINT ck_catalog_audit_before_json CHECK ((before_json IS NULL) = (action = 'created')),
    CONSTRAINT ck_catalog_audit_after_json CHECK ((after_json IS NULL) = (action = 'deleted'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
INSERT IGNORE INTO rw_applied_migrations (filename) VALUES ('0003_rewards_catalog_audit.sql');

-- Migration 0004_rewards_payments.sql (migrations/0004_rewards_payments.sql; its comments are its own)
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

-- Migration 0005_rewards_category_icon.sql (migrations/0005_rewards_category_icon.sql; its comments are its own)
-- Rewards schema: a category's icon. A catalog manager may give a category a small icon, which the webapp draws by
-- its name (a Lucide icon name, such as graduation-cap); the list of icons lives in the webapp, so the table holds a
-- name only and the code checks its form (lower-case letters and digits split by single hyphens, 1 to 64 characters),
-- never a list. The icons have a table of their own so that no M1 table is altered (the service's rule: sqlc does not
-- see a guarded ALTER, and a plain one cannot be replayed). There is a row only for a category that has an icon: no
-- row is no icon, and the webapp shows its default. Nothing is backfilled, so every existing category, the seeded
-- ones included, starts with none. A category's delete takes its row with it (ON DELETE CASCADE on
-- fk_category_icons_category), so a binary that knows no icons (after a rollback, or during a rolling deploy) can still
-- delete a category that has one. category_id and icon are ASCII compared byte for byte, like the catalog ids. This
-- file only adds a table (CREATE TABLE IF NOT EXISTS, so a run stopped halfway can be replayed in full); 0001 to 0004
-- are never edited.

CREATE TABLE IF NOT EXISTS rw_category_icons (
    category_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    icon        VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    PRIMARY KEY (category_id),
    CONSTRAINT fk_category_icons_category FOREIGN KEY (category_id) REFERENCES rw_categories (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
INSERT IGNORE INTO rw_applied_migrations (filename) VALUES ('0005_rewards_category_icon.sql');

-- Migration 0006_rewards_evidence_retention.sql (migrations/0006_rewards_evidence_retention.sql; its comments are its own)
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
