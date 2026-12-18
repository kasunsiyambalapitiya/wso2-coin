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

package jobs

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// retryBackoff is the wait after the first to the fifth failed attempt; the sixth failure is final.
var retryBackoff = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 12 * time.Hour}

const (
	// outboxLeaseMargin is how long before its lease ends a batch stops starting sends: a send that begins later
	// could still be going when another replica takes the row. It is longer than the email client's own timeout,
	// which is UPSTREAM_TIMEOUT capped at 30 s (emailTimeout in cmd/server), so the send in flight at the cut has
	// finished by then.
	outboxLeaseMargin = time.Minute

	// markTimeout bounds each write of the outbox's outcomes: the mark of a delivered email SENT, the retry or the
	// failure of a send, and the hand-back of the rows a run left. Each runs on a context of its own (see Run).
	markTimeout = 5 * time.Second
)

// OutboxStore is the outbox persistence (repository.Store). ClaimDueEmails leases the rows it returns, counting
// the attempt, so a row that is sent, retried or failed here is not claimed again meanwhile. ReleaseEmails hands
// back rows the run never tried: it returns the attempt the lease counted and makes them due at once, and only while
// a row still holds the run's lease (the claim's LeasedUntil), so a late hand-back leaves another run's rows alone. SkipStaleEmail
// settles a claim_waiting row whose claim is no longer WAITING, without a send, and says whether it did.
type OutboxStore interface {
	ClaimDueEmails(ctx context.Context) ([]repository.OutboxEmail, error)
	EmailSent(ctx context.Context, id int64) error
	EmailRetry(ctx context.Context, id int64, next time.Time, reason string) error
	EmailFailed(ctx context.Context, id int64, reason string) error
	ReleaseEmails(ctx context.Context, ids []int64, leasedUntil time.Time) error
	SkipStaleEmail(ctx context.Context, id int64) (bool, error)
}

// Outbox renders and sends the emails queued in rw_email_outbox (backend-spec §9). It logs the outbox id and the
// template name and nothing else about an email: never an address, a subject or a body. A failure is logged, and
// kept as the row's reason, as apierror.LogSafe(err): an HTTP status, a MySQL error number or the transport error
// text, never an upstream body or a database message. Deleting the settled rows is the retention job's work
// (OutboxRetention), not this one's.
type Outbox struct {
	store   OutboxStore
	sender  notifications.Sender
	common  notifications.Common
	replyTo string
	now     func() time.Time
}

// NewOutbox builds the job. sender is not nil: the server builds the job only when email is set up. replyTo is the
// address replies go to, or "" for none.
func NewOutbox(s OutboxStore, sender notifications.Sender, common notifications.Common, replyTo string) *Outbox {
	return &Outbox{store: s, sender: sender, common: common, replyTo: replyTo, now: time.Now}
}

// Run sends one batch of due emails. An email that cannot be rendered is FAILED at once, since a retry cannot
// help; a failed send is retried after the next backoff, and its sixth failure is final. A store error ends the
// run and is returned.
//
// The outbox is at-least-once. A row is marked SENT after its send, on a context that outlives a cancelled run
// (markTimeout), so a shutdown does not leave a delivered row PENDING; but a replica that dies between the send and
// the mark, or whose mark fails, leaves the row leased, and it goes out again once the lease is over. Rarely, an
// email arrives twice; one is never lost without a trace (a FAILED row keeps its reason). The retry and the failure
// of a send are written the same way, on a context of their own.
//
// A claim_waiting email says the claim waits for a decision, so just before it is sent the store is asked to settle
// it instead when the claim is no longer WAITING (withdrawn, rejected, approved): during an outage, which can last
// hours, or when email is switched back on over queued rows, a claim can be decided before its email goes out. Such
// a row is FAILED with a reason of its own and not sent (outbox_skipped).
//
// The batch is leased for repository.OutboxLease from its claim, and no send starts in the last outboxLeaseMargin
// of it. The job lock lets one replica run the job at a time; this is the guard for a run that would outlast its
// lease anyway (a slow email service, or a lock connection lost while it still sends). The lease counted a try for
// every row it took, so a run that ends early hands back every row it did not try, in one statement
// (ReleaseEmails, also on a context of its own), whatever the reason: the lease running out, the run's context
// cancelled (a shutdown), or a store error. A row never tried must not lose one of its six tries, or a service that
// hangs, or a few redeploys during an outage, would fail emails after a few real sends. They come due again at
// once, with their attempts as they were. A send that failed because the run's context is done was cut off, not
// refused, so it was not tried either and goes back with them.
func (o *Outbox) Run(ctx context.Context) (err error) {
	claimedAt := o.now() // before the claim: the lease ends no earlier than claimedAt + OutboxLease
	emails, err := o.store.ClaimDueEmails(ctx)
	if err != nil {
		return err
	}
	// next is the first row the run has not tried. Every way out of the loop, the error returns included, passes
	// here, so the rows from next on are handed back.
	next := 0
	defer func() {
		if next >= len(emails) {
			return
		}
		if releaseErr := o.release(ctx, emails[next:]); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()
	var replyTo []string
	if o.replyTo != "" {
		replyTo = []string{o.replyTo}
	}
	stopAt := claimedAt.Add(repository.OutboxLease - outboxLeaseMargin)
	for i, e := range emails {
		if ctx.Err() != nil {
			slog.WarnContext(ctx, "outbox_run_cancelled", "left", len(emails)-i)
			return nil
		}
		if !o.now().Before(stopAt) {
			slog.WarnContext(ctx, "outbox_lease_nearly_over", "left", len(emails)-i)
			return nil
		}
		if e.Template == notifications.TemplateClaimWaiting {
			// The email says the claim waits for a decision: not after it was withdrawn, rejected or decided.
			skipped, err := o.skipStale(ctx, e.ID)
			if err != nil {
				return err
			}
			if skipped {
				next = i + 1
				slog.InfoContext(ctx, "outbox_skipped", "id", e.ID, "template", e.Template, "reason", "claim_not_waiting")
				continue
			}
		}
		r, err := notifications.Render(e.Template, e.Payload, o.common)
		if err != nil {
			next = i + 1
			reason := apierror.LogSafe(err)
			slog.ErrorContext(ctx, "outbox_failed", "id", e.ID, "template", e.Template, "err", reason)
			if err := o.write(ctx, func(c context.Context) error { return o.store.EmailFailed(c, e.ID, "render: "+reason) }); err != nil {
				return err
			}
			continue
		}
		if err := o.sender.SendEmail(ctx, []string{e.To}, e.CC, nil, replyTo, r.Subject, r.HTML, nil); err != nil {
			if ctx.Err() != nil {
				// Cut off by the shutdown, not refused by the service: not a try. This row goes back with the
				// rest.
				slog.WarnContext(ctx, "outbox_run_cancelled", "left", len(emails)-i)
				return nil
			}
			next = i + 1
			reason := apierror.LogSafe(err)
			// e.Attempts counts the tries before this one.
			if failures := e.Attempts + 1; failures > len(retryBackoff) {
				slog.ErrorContext(ctx, "outbox_failed", "id", e.ID, "template", e.Template, "err", reason)
				if err := o.write(ctx, func(c context.Context) error { return o.store.EmailFailed(c, e.ID, reason) }); err != nil {
					return err
				}
			} else {
				slog.WarnContext(ctx, "outbox_send_retry", "id", e.ID, "template", e.Template, "err", reason)
				retryAt := o.now().Add(retryBackoff[failures-1])
				if err := o.write(ctx, func(c context.Context) error { return o.store.EmailRetry(c, e.ID, retryAt, reason) }); err != nil {
					return err
				}
			}
			continue
		}
		next = i + 1
		slog.InfoContext(ctx, "outbox_sent", "id", e.ID, "template", e.Template)
		if err := o.write(ctx, func(c context.Context) error { return o.store.EmailSent(c, e.ID) }); err != nil {
			return err
		}
	}
	return nil
}

// write runs a store write on a context of its own, with markTimeout. It does not take the run's context, which is
// cancelled at the shutdown deadline, and that can come right after a send: the mark of a delivered email, the
// retry or the failure of a send, and the hand-back of the rows a run left must still land.
func (o *Outbox) write(ctx context.Context, fn func(context.Context) error) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), markTimeout)
	defer cancel()
	return fn(writeCtx)
}

// skipStale has the store settle a claim_waiting row whose claim is no longer WAITING, and says whether it did (see
// Run). It is a write, so it has a context of its own like the others.
func (o *Outbox) skipStale(ctx context.Context, id int64) (skipped bool, err error) {
	err = o.write(ctx, func(c context.Context) (err error) {
		skipped, err = o.store.SkipStaleEmail(c, id)
		return err
	})
	return skipped, err
}

// release hands back the rows the run did not try (see Run).
func (o *Outbox) release(ctx context.Context, left []repository.OutboxEmail) error {
	ids := make([]int64, 0, len(left))
	for _, e := range left {
		ids = append(ids, e.ID)
	}
	// One claim, one lease: every row of the batch holds the same lease end. The store hands a row back only while
	// it holds it, so a late release leaves a row another run has leased since alone.
	leasedUntil := left[0].LeasedUntil
	return o.write(ctx, func(c context.Context) error { return o.store.ReleaseEmails(c, ids, leasedUntil) })
}
