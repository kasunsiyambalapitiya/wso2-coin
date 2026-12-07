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
	"log/slog"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// retryBackoff is the wait after the first to the fifth failed attempt; the sixth failure is final.
var retryBackoff = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 12 * time.Hour}

// OutboxStore is the outbox persistence (repository.Store). ClaimDueEmails leases the rows it returns, counting
// the attempt, so a row that is sent, retried or failed here is not claimed again meanwhile.
type OutboxStore interface {
	ClaimDueEmails(ctx context.Context) ([]repository.OutboxEmail, error)
	EmailSent(ctx context.Context, id int64) error
	EmailRetry(ctx context.Context, id int64, next time.Time, reason string) error
	EmailFailed(ctx context.Context, id int64, reason string) error
}

// Outbox renders and sends the emails queued in rw_email_outbox (backend-spec §9). It logs the outbox id and the
// template name and nothing else about an email: never an address, a subject or a body. A failure is logged, and
// kept as the row's reason, as apierror.LogSafe(err), which is the status or the error number and never an
// upstream body or a database message.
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
// run and is returned: the rows left in the batch are leased, so they come due again after the lease.
func (o *Outbox) Run(ctx context.Context) error {
	emails, err := o.store.ClaimDueEmails(ctx)
	if err != nil {
		return err
	}
	var replyTo []string
	if o.replyTo != "" {
		replyTo = []string{o.replyTo}
	}
	for _, e := range emails {
		r, err := notifications.Render(e.Template, e.Payload, o.common)
		if err != nil {
			reason := apierror.LogSafe(err)
			slog.ErrorContext(ctx, "outbox_failed", "id", e.ID, "template", e.Template, "err", reason)
			if err := o.store.EmailFailed(ctx, e.ID, "render: "+reason); err != nil {
				return err
			}
			continue
		}
		if err := o.sender.SendEmail(ctx, []string{e.To}, nil, nil, replyTo, r.Subject, r.HTML, nil); err != nil {
			reason := apierror.LogSafe(err)
			// e.Attempts counts the tries before this one.
			if failures := e.Attempts + 1; failures > len(retryBackoff) {
				slog.ErrorContext(ctx, "outbox_failed", "id", e.ID, "template", e.Template, "err", reason)
				if err := o.store.EmailFailed(ctx, e.ID, reason); err != nil {
					return err
				}
			} else {
				slog.WarnContext(ctx, "outbox send failed; will retry", "id", e.ID, "template", e.Template, "err", reason)
				if err := o.store.EmailRetry(ctx, e.ID, o.now().Add(retryBackoff[failures-1]), reason); err != nil {
					return err
				}
			}
			continue
		}
		slog.InfoContext(ctx, "outbox_sent", "id", e.ID, "template", e.Template)
		if err := o.store.EmailSent(ctx, e.ID); err != nil {
			return err
		}
	}
	return nil
}
