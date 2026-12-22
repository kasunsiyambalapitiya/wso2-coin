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

package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

const (
	// OutboxLease is how long a claimed email stays invisible to the next claim.
	OutboxLease = 5 * time.Minute

	// OutboxMaxAge is how long a queued email may wait to go out. A PENDING row created longer ago is stale: the
	// claim never takes it, so it is never sent, and the retention job deletes it (security review TM-11).
	OutboxMaxAge = 30 * 24 * time.Hour

	// reasonRunes is the length of rw_email_outbox.last_error, in characters.
	reasonRunes = 256
)

// OutboxEmail is one queued email, as the sender job gets it. CC is the addresses it is copied to, in address order,
// nil for none. Attempts is how many were made before this claim (the claim itself counts one more in the row).
// LeasedUntil is the end of the lease the claim took on the row, the same for the whole batch: the hand-back of a row
// the run never tried (ReleaseEmails) names it.
type OutboxEmail struct {
	ID          int64
	Template    string
	To          string
	CC          []string
	Payload     []byte
	Attempts    int
	LeasedUntil time.Time
}

// EnableEmail turns email queueing on. A new Store has it off: until this is called (the server does it when
// EMAIL_BASE_URL is set) enqueue writes nothing, so no backlog builds up while nothing sends (plan's call 21).
// Call it before the store is shared, as the server does at startup.
func (s *Store) EnableEmail() { s.emailOn.Store(true) }

// SetPeopleOpsEmail names People Operations' list (REWARDS_PEOPLE_OPS_EMAIL), which the repository addresses itself:
// the catalog writes queue a catalog_changed or catalog_removed email to it. Until it is set, or set to "", enqueue
// skips those emails as it skips any email with no recipient (problemNoRecipient, logged), and the write goes through.
// Call it before the store is shared, as the server does at startup when it turns email on (newEmail).
func (s *Store) SetPeopleOpsEmail(addr string) { s.peopleOpsEmail = addr }

// maxAddress is the width of rw_email_outbox.to_email, in characters. Every usable address is ASCII, so it is also
// the most bytes one holds.
const maxAddress = 320

// enqueue adds one outbox row in the caller's transaction q, so the email exists exactly when the change that
// causes it was committed. It writes nothing while email is off. The address is trimmed and lower-cased (the
// column compares byte for byte and refuses a capital). An address that is missing or that the outbox or the mail
// service cannot take is skipped, so the change that wanted the email can never fail because of its recipient:
// enqueue then returns the problem (problemNoRecipient or problemInvalidRecipient) and the caller logs it with
// logSkipped once its transaction has committed, so a change that is refused later, or a transaction that is
// retried after a deadlock, logs nothing for an email that never was going to exist. A dedupe key that is
// already there is ignored, so a replayed step never queues twice, and an empty one is an error. payload is
// encoded as JSON; it holds what the template needs and never evidence content (no note, link or file).
func (s *Store) enqueue(ctx context.Context, q *store.Queries, template, to string, payload any, dedupe string) (skipped string, err error) {
	_, skipped, err = s.enqueueRow(ctx, q, template, to, nil, payload, dedupe)
	return skipped, err
}

// enqueueCC is enqueue for an email that is also copied (CC) to the addresses cc, which are stored with it, in q, and
// sent with it (rw_email_outbox_cc). A copy is never a reason to skip the email: an empty address, one the outbox cannot
// take (UsableAddress; the settings that give a copy are checked by the same rule at startup, so this does not happen
// to a configured one), a repeat and the recipient's own address are left out, and with none left the email goes to its
// recipient alone. A replay of the dedupe key adds no copy.
func (s *Store) enqueueCC(ctx context.Context, q *store.Queries, template, to string, cc []string, payload any, dedupe string) (skipped string, err error) {
	_, skipped, err = s.enqueueRow(ctx, q, template, to, cc, payload, dedupe)
	return skipped, err
}

// enqueueRow is enqueue, with the copies cc (enqueueCC; nil for none), that also says whether it wrote a row: not
// while email is off, not for an address it skips (skipped says why), not for a dedupe key that is already there.
func (s *Store) enqueueRow(ctx context.Context, q *store.Queries, template, to string, cc []string, payload any, dedupe string) (queued bool, skipped string, err error) {
	if dedupe == "" {
		// The unique index on the key would queue the first such email and silently drop every later one. A bug
		// in the caller, so it is refused even while email is off, where a test would otherwise never see it.
		return false, "", fmt.Errorf("enqueue %s: an empty dedupe key", template)
	}
	if !s.emailOn.Load() {
		return false, "", nil
	}
	to = strings.ToLower(strings.TrimSpace(to))
	if !UsableAddress(to) {
		if to == "" {
			return false, problemNoRecipient, nil
		}
		return false, problemInvalidRecipient, nil
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return false, "", fmt.Errorf("encode %s payload: %w", template, err)
	}
	res, err := q.EnqueueEmail(ctx, store.EnqueueEmailParams{Template: template, ToEmail: to, PayloadJson: b, DedupeKey: dedupe})
	if err != nil {
		return false, "", err
	}
	rows, err := res.RowsAffected()
	if err != nil || rows == 0 {
		return false, "", err
	}
	copies := copyAddresses(to, cc)
	if len(copies) == 0 {
		return true, "", nil
	}
	id, err := res.LastInsertId()
	if err != nil {
		return false, "", err
	}
	for _, c := range copies {
		if err := q.InsertEmailCopy(ctx, store.InsertEmailCopyParams{OutboxID: id, CcEmail: c}); err != nil {
			return false, "", err
		}
	}
	return true, "", nil
}

// copyAddresses is cc as the outbox stores it: each address trimmed and lower-cased, and without an empty one, one
// UsableAddress refuses, a repeat or to itself (to is already trimmed and lower-cased). nil when none is left.
func copyAddresses(to string, cc []string) []string {
	var out []string
	for _, c := range cc {
		c = strings.ToLower(strings.TrimSpace(c))
		if c == "" || c == to || !UsableAddress(c) || slices.Contains(out, c) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// The problems an enqueue that skips an email reports.
const (
	problemNoRecipient      = "no_recipient"
	problemInvalidRecipient = "invalid_recipient"
)

// logSkipped warns that an email was skipped (email_skipped), naming the template and the problem enqueue
// reported and never the address. It does nothing for "", the answer of an email that was queued.
func logSkipped(ctx context.Context, template, problem string) {
	if problem != "" {
		slog.WarnContext(ctx, "email_skipped", "template", template, "problem", problem)
	}
}

// UsableAddress reports whether the outbox takes addr as a recipient, written as it is stored (trimmed and
// lower-case; the caller does both). It is the one rule for an address: enqueue skips what it refuses, and the
// server's settings (REWARDS_PEOPLE_OPS_EMAIL, REWARDS_HOUSE_APPROVER_EMAILS) refuse it at startup, so a
// configured mailbox is never skipped on every event. It is one address: an @ with something on both sides and
// none other, no list, bracket, quote or colon characters, and nothing but printable ASCII. ASCII keeps the row
// insertable whatever the server's idea of lower case is (ck_email_outbox_to_email_lower compares to MySQL's
// LOWER, which Go's ToLower matches for ASCII only), and the mail service does not carry other bytes reliably.
// At most maxAddress characters, the column's width, because a longer one is a failed insert (data too long) and
// would fail the claim's own transaction.
func UsableAddress(addr string) bool {
	at := strings.IndexByte(addr, '@')
	if at <= 0 || at >= len(addr)-1 || strings.Count(addr, "@") != 1 || len(addr) > maxAddress {
		return false
	}
	for i := 0; i < len(addr); i++ {
		c := addr[i]
		if c <= ' ' || c >= 0x7f || strings.ContainsRune(`,;:<>"()[]\`, rune(c)) {
			return false
		}
	}
	return true
}

// QueueEmail adds one outbox row outside any other change (a job's digest). See enqueue. queued says whether a row
// was written: false while email is off, for an address that is skipped (logged here) and for a dedupe key that was
// already there, so a caller that reports a queued email can tell the truth.
func (s *Store) QueueEmail(ctx context.Context, template, to string, payload any, dedupe string) (queued bool, err error) {
	queued, skipped, err := s.enqueueRow(ctx, s.q, template, to, nil, payload, dedupe)
	if err != nil {
		return false, err
	}
	logSkipped(ctx, template, skipped) // no transaction of its own to wait for
	return queued, nil
}

// ClaimDueEmails takes up to 20 due rows created within OutboxMaxAge (an older one is stale and never sent), the
// one due longest ago first, with FOR UPDATE SKIP LOCKED, reads their copies (CC), and leases
// them for OutboxLease in the same transaction, so sending happens outside it. The lease counts one attempt and
// moves next_attempt_at, so a replica that dies mid-send leaves a row that comes due again; a run that stops
// before it has tried a row gives that attempt back (ReleaseEmails). What keeps two replicas from sending the
// same row is the job lock (one replica runs the outbox job at a time) and, behind it, this lease; the lease holds
// only while the sender finishes its batch inside it, so the job stops starting sends shortly before it ends.
func (s *Store) ClaimDueEmails(ctx context.Context) ([]OutboxEmail, error) {
	var out []OutboxEmail
	now := s.now().UTC()
	// The column keeps microseconds, so the lease is cut to them here: the value the release compares with is then
	// the value the row holds, to the digit.
	leasedUntil := now.Add(OutboxLease).Truncate(time.Microsecond)
	err := s.inTx(ctx, func(q *store.Queries) error {
		out = nil // a deadlock retry starts the claim again
		rows, err := q.DueEmails(ctx, store.DueEmailsParams{NextAttemptAt: now, CreatedAt: now.Add(-OutboxMaxAge)})
		if err != nil || len(rows) == 0 {
			return err
		}
		ids := make([]int64, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		copies, err := q.ListEmailCopies(ctx, ids)
		if err != nil {
			return err
		}
		cc := make(map[int64][]string)
		for _, c := range copies {
			cc[c.OutboxID] = append(cc[c.OutboxID], c.CcEmail)
		}
		for _, r := range rows {
			out = append(out, OutboxEmail{ID: r.ID, Template: r.Template, To: r.ToEmail, CC: cc[r.ID], Payload: r.PayloadJson,
				Attempts: int(r.Attempts), LeasedUntil: leasedUntil})
		}
		return q.LeaseEmails(ctx, store.LeaseEmailsParams{NextAttemptAt: leasedUntil, Ids: ids})
	})
	return out, err
}

// ReleaseEmails hands back rows that ClaimDueEmails leased and the run never tried, because it stopped before the
// lease ended: it returns the attempt the lease counted and makes the rows due now, so the retry budget counts real
// sends only and a service that hangs cannot fail emails that were never sent. leasedUntil is the lease the run took
// (OutboxEmail.LeasedUntil). It touches only a PENDING row that has an attempt to return (a row settled meanwhile
// stays settled) and that still holds that lease: a run that resumes after its lease ran out, when another run has
// claimed the row and holds its own lease or has set a backoff, changes nothing. It does nothing for no ids.
func (s *Store) ReleaseEmails(ctx context.Context, ids []int64, leasedUntil time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	return s.q.ReleaseEmails(ctx, store.ReleaseEmailsParams{NextAttemptAt: s.now().UTC(), Ids: ids, LeasedUntil: leasedUntil.UTC()})
}

// StaleWaitingReason is what SkipStaleEmail keeps as the reason of the row it settles. The README's statement that
// re-queues FAILED rows by hand leaves out every reason that starts with "skipped:": the claim is still not waiting.
const StaleWaitingReason = "skipped: the claim is no longer waiting"

// SkipStaleEmail settles the claim_waiting row id as FAILED, with StaleWaitingReason, when its claim is no longer
// WAITING (withdrawn, rejected or approved), and reports whether it did. The job calls it just before it sends such
// a row, so an email that says a claim waits for a decision is not sent after the decision (an outage, or email
// switched back on over queued rows, can leave one PENDING for hours). It is one statement, so the check and the
// settling cannot be split by a decision in between, and it touches only a PENDING claim_waiting row whose claim it
// finds: a row of another template, a settled row, and a row whose claim is not there are left alone (false).
func (s *Store) SkipStaleEmail(ctx context.Context, id int64) (bool, error) {
	n, err := s.q.SkipStaleWaitingEmail(ctx, store.SkipStaleWaitingEmailParams{LastError: reasonColumn(StaleWaitingReason), ID: id})
	return n > 0, err
}

// The three outcomes below settle a row that is still PENDING and nothing else: a replica whose lease ran out can
// finish a send that another replica already settled, and a late outcome must not move a SENT or FAILED row.

// EmailSent marks a row sent.
func (s *Store) EmailSent(ctx context.Context, id int64) error { return s.q.MarkEmailSent(ctx, id) }

// EmailRetry schedules the next attempt after a failure. The lease already counted the attempt. reason is what
// the sender may keep: an HTTP status, a MySQL error number, or the transport error text (apierror.LogSafe), and
// never a response body.
func (s *Store) EmailRetry(ctx context.Context, id int64, next time.Time, reason string) error {
	return s.q.MarkEmailRetry(ctx, store.MarkEmailRetryParams{NextAttemptAt: next.UTC(), LastError: reasonColumn(reason), ID: id})
}

// EmailFailed gives up on a row: it is never claimed again.
func (s *Store) EmailFailed(ctx context.Context, id int64, reason string) error {
	return s.q.MarkEmailFailed(ctx, store.MarkEmailFailedParams{LastError: reasonColumn(reason), ID: id})
}

// reasonColumn fits a failure reason to last_error: bytes that are not UTF-8 are dropped, which a strict utf8mb4
// column refuses, and the text is cut to the column's 256 characters.
func reasonColumn(reason string) sql.NullString {
	reason = strings.ToValidUTF8(reason, "")
	if utf8.RuneCountInString(reason) > reasonRunes {
		reason = string([]rune(reason)[:reasonRunes])
	}
	return nullStr(reason)
}

// DeleteSettledEmails deletes up to limit SENT or FAILED rows created before the cutoff, oldest first, and returns
// how many it deleted. It is the outbox's retention: a settled row holds an address and a name, and nothing reads
// it once the email is delivered or given up on. A PENDING row is DeleteUnsentEmails'.
func (s *Store) DeleteSettledEmails(ctx context.Context, before time.Time, limit int) (int, error) {
	n, err := s.q.DeleteSettledEmails(ctx, store.DeleteSettledEmailsParams{CreatedAt: before.UTC(), Limit: int32(limit)}) // #nosec G115 -- the job passes 500
	return int(n), err
}

// DeleteUnsentEmails deletes up to limit PENDING rows created before the cutoff, oldest first, and returns how many
// it deleted: an email that has waited that long is stale, and its row holds an address and a name (security review
// TM-11). A sender that holds one of them finds no row to mark afterwards.
func (s *Store) DeleteUnsentEmails(ctx context.Context, before time.Time, limit int) (int, error) {
	n, err := s.q.DeleteUnsentEmails(ctx, store.DeleteUnsentEmailsParams{CreatedAt: before.UTC(), Limit: int32(limit)}) // #nosec G115 -- the job passes 500
	return int(n), err
}
