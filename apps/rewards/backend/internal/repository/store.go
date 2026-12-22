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

// Package repository is the MySQL access layer: one Store over a connection pool, with the sqlc queries
// of internal/store wrapped in the domain types the handlers and the claim flow use.
package repository

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// MySQL error numbers the repository handles.
const (
	errDuplicateEntry  = 1062
	errDeadlock        = 1213
	errLockWait        = 1205
	errNoReferencedRow = 1452 // a child row names a parent that does not exist ("Cannot add or update a child row")
)

// txRetries is how often a transaction is retried after a deadlock.
const txRetries = 3

// ErrNotFound is returned when a row does not exist, or is not the caller's.
var ErrNotFound = errors.New("not found")

// Store is the repository over one connection pool, plus the pool its job
// locks use.
type Store struct {
	db    *sql.DB
	locks *sql.DB // job locks; db until UseLockPool
	q     *store.Queries
	now   func() time.Time
	// categoryWait is how many seconds a write to the set of categories waits for the category lock
	// (categorySetWait; a test shortens it).
	categoryWait int
	// claimantWait is how many seconds a send waits for its claimant's lock (claimantWait; a test shortens it).
	claimantWait int

	// emailOn is whether enqueue writes outbox rows (EnableEmail). It starts off.
	emailOn atomic.Bool
	// peopleOpsEmail is where the catalog_changed and catalog_removed emails go (SetPeopleOpsEmail); "" until it is set.
	peopleOpsEmail string
}

// New wraps db.
func New(db *sql.DB) *Store {
	return &Store{db: db, locks: db, q: store.New(db), now: time.Now, categoryWait: categorySetWait, claimantWait: claimantWait}
}

// UseLockPool takes job locks on connections from pool instead of the main
// pool. A job holds its lock connection while it runs and does its work on
// the main pool, so with one pool a small DB_MAX_OPEN_CONNS stalls the jobs.
func (s *Store) UseLockPool(pool *sql.DB) { s.locks = pool }

// DB exposes the pool (health probe, job locks).
func (s *Store) DB() *sql.DB { return s.db }

// txStarter is what a transaction begins on: the pool, or one connection of it (*sql.DB and *sql.Conn).
type txStarter interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// inTx runs fn in a READ COMMITTED transaction and retries it up to txRetries times on a deadlock or
// lock-wait timeout (retryTx).
func (s *Store) inTx(ctx context.Context, fn func(q *store.Queries) error) error {
	return s.inTxOn(ctx, s.db, fn)
}

// inTxOn is inTx on a connection of the caller's choosing, for a transaction that must run on the connection
// that holds a user lock (the catalog's category lock).
func (s *Store) inTxOn(ctx context.Context, on txStarter, fn func(q *store.Queries) error) error {
	return retryTx(ctx, func() error { return s.tryTx(ctx, on, fn) })
}

// txBackoff is the first wait between two tries; the n-th retry waits n times as long.
var txBackoff = 20 * time.Millisecond

// retryTx calls try until it succeeds, fails with an error that is not a deadlock or lock-wait timeout, or
// has been retried txRetries times, and returns try's last error. Only a try that is followed by another one
// is logged as retried. The wait before a retry ends early when ctx does, and then ctx's error is returned.
func retryTx(ctx context.Context, try func() error) error {
	for attempt := 1; ; attempt++ {
		err := try()
		if !isRetryable(err) || attempt > txRetries {
			return err
		}
		slog.WarnContext(ctx, "transaction retried after deadlock", "attempt", attempt)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * txBackoff):
		}
	}
}

func (s *Store) tryTx(ctx context.Context, on txStarter, fn func(q *store.Queries) error) (err error) {
	tx, err := on.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if err = fn(s.q.WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit()
}

func mysqlNumber(err error) uint16 {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number
	}
	return 0
}

func isRetryable(err error) bool {
	n := mysqlNumber(err)
	return n == errDeadlock || n == errLockWait
}

func isDuplicate(err error) bool { return mysqlNumber(err) == errDuplicateEntry }

// fkConstraint returns the foreign key a no-referenced-row error (MySQL 1452) is about: "fk_claims_activity" for
// "Cannot add or update a child row: a foreign key constraint fails (`db`.`rw_claims`, CONSTRAINT `fk_claims_activity`
// FOREIGN KEY …)". It is "" for any other error, 1451 (a parent that a row still names cannot go) included, for a
// message that names no constraint, and for nil. The message holds table and constraint names only, never a value.
func fkConstraint(err error) string {
	var me *mysql.MySQLError
	if !errors.As(err, &me) || me.Number != errNoReferencedRow {
		return ""
	}
	const marker = "CONSTRAINT `"
	i := strings.LastIndex(me.Message, marker)
	if i < 0 {
		return ""
	}
	name, _, closed := strings.Cut(me.Message[i+len(marker):], "`")
	if !closed {
		return ""
	}
	return name
}

// duplicateKey returns the index a duplicate-entry error is about, without its table: "uq_claims_request" for
// "Duplicate entry '…' for key 'rw_claims.uq_claims_request'". It is "" for any other error, and for nil. The
// name is read from the end of the message, after the quoted entry, which holds user data.
func duplicateKey(err error) string {
	var me *mysql.MySQLError
	if !errors.As(err, &me) || me.Number != errDuplicateEntry {
		return ""
	}
	const marker = "for key '"
	i := strings.LastIndex(me.Message, marker)
	if i < 0 {
		return ""
	}
	key := strings.TrimSuffix(me.Message[i+len(marker):], "'")
	return key[strings.LastIndexByte(key, '.')+1:]
}

// notFound turns sql.ErrNoRows into ErrNotFound.
func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func newID() string { return uuid.Must(uuid.NewV7()).String() }

func nullStr(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

func nullInt(p *int) sql.NullInt32 {
	if p == nil {
		return sql.NullInt32{}
	}
	return sql.NullInt32{Int32: int32(*p), Valid: true} // #nosec G115 -- bounded by request validation
}

func intPtr(n sql.NullInt32) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int32)
	return &v
}

func timePtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

func nullTime(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: *t, Valid: true}
}

// placeholders returns "?, ?, ?" for n values.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}
