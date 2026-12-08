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

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// FailingFor is how long a payment must have been failing before the daily digest tells People Operations about it.
// Most failures clear on a retry within hours (the back-off is 1 minute to 12 hours), so a day is a payment that
// needs a person.
const FailingFor = 24 * time.Hour

// DigestStore is what the failed-payments digest reads and writes (repository.Store). FailedPaymentsSince returns
// the FAILED payments whose current run of failures began at the given time or before, the longest first.
// QueueEmail adds one outbox row; a dedupe key that is already there is ignored, and nothing is written while email
// is off. queued says whether a row was written.
type DigestStore interface {
	FailedPaymentsSince(ctx context.Context, before time.Time) ([]repository.Payment, error)
	QueueEmail(ctx context.Context, template, to string, payload any, dedupe string) (queued bool, err error)
}

// FailedPaymentsDigest is the daily job that emails People Operations (to) the payments that have been failing for
// FailingFor or longer. It queues nothing when there is no such payment, and nothing when to is "" (nobody to tell).
// The email's dedupe key carries the UTC date (payments_failed:2027-03-05), so a second run the same day, a replica
// that restarts or a run repeated by the schedule queues no second email. The email lists claim numbers, coins, codes
// and start times: no name, address or wallet. The log carries a count and nothing else.
func FailedPaymentsDigest(store DigestStore, to string, now func() time.Time) func(context.Context) error {
	return func(ctx context.Context) error {
		if to == "" {
			return nil
		}
		at := now()
		failing, err := store.FailedPaymentsSince(ctx, at.Add(-FailingFor))
		if err != nil || len(failing) == 0 {
			return err
		}
		digest := notifications.PaymentsFailedDigest{Items: make([]notifications.FailedPayment, 0, len(failing))}
		for _, p := range failing {
			item := notifications.FailedPayment{ClaimNo: p.ClaimNo, Coins: p.Amount, FailureCode: p.FailureCode}
			if p.FailedSince != nil {
				item.FailedSince = p.FailedSince.UTC()
			}
			digest.Items = append(digest.Items, item)
		}
		dedupe := notifications.TemplatePaymentsFailed + ":" + at.UTC().Format(time.DateOnly)
		queued, err := store.QueueEmail(ctx, notifications.TemplatePaymentsFailed, to, digest, dedupe)
		if err != nil {
			return err
		}
		// Only a digest that was queued is logged: with email off (no EMAIL_BASE_URL), for an address the outbox
		// cannot take, or for a day's digest that is already there, no row is written, and the line would read as if
		// an email went out.
		if queued {
			slog.InfoContext(ctx, "payments_failed_digest", "payments", len(digest.Items))
		}
		return nil
	}
}
