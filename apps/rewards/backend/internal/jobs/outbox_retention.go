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

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

const (
	// RetentionPeriod is how long an outbox row is kept, whatever its status: a row holds an address and a name.
	// Nothing reads a SENT or FAILED row once the email is settled (the claim's history is the record), and an
	// email still PENDING after that long is stale: the sender no longer claims it (repository.OutboxMaxAge), and
	// it is dropped unsent (security review TM-11).
	RetentionPeriod = repository.OutboxMaxAge

	// RetentionBatch is how many rows of each kind (settled, unsent) one run deletes. The job runs hourly, so that
	// is 12,000 a day, far more than the emails Rewards queues in one.
	RetentionBatch = 500
)

// RetentionStore deletes the outbox's old rows (repository.Store). DeleteSettledEmails deletes up to limit SENT or
// FAILED rows created before the given time, DeleteUnsentEmails up to limit PENDING ones, and each says how many.
type RetentionStore interface {
	DeleteSettledEmails(ctx context.Context, before time.Time, limit int) (int, error)
	DeleteUnsentEmails(ctx context.Context, before time.Time, limit int) (int, error)
}

// OutboxRetention is the hourly job that deletes the outbox rows created more than RetentionPeriod ago,
// RetentionBatch settled (SENT or FAILED) and RetentionBatch unsent (PENDING) a run (backend-spec §9). An unsent
// row that old was queued before email was turned off, or has waited while every replica had jobs off: its email
// is no longer worth sending, and the sender has stopped claiming it. Unsent rows go one repository.OutboxLease
// later than settled ones, so a row a claim leased just before it went stale is past that lease when it goes, and
// is not counted as never sent. It is a job of its own, not a step of the sender, so the promise holds while email
// is off or the sender is down; it takes its own lock like any job. It scans the table once an hour and adds no
// index for that: the table is small. It logs how many settled rows went (outbox_pruned, INFO) and how many unsent
// ones (outbox_expired, a WARN: someone never got an email), counts and nothing else, and nothing when none did.
func OutboxRetention(store RetentionStore, now func() time.Time) func(context.Context) error {
	return func(ctx context.Context) error {
		before := now().Add(-RetentionPeriod)
		n, err := store.DeleteSettledEmails(ctx, before, RetentionBatch)
		if err != nil {
			return err
		}
		if n > 0 {
			slog.InfoContext(ctx, "outbox_pruned", "deleted", n)
		}
		n, err = store.DeleteUnsentEmails(ctx, before.Add(-repository.OutboxLease), RetentionBatch)
		if err != nil {
			return err
		}
		if n > 0 {
			slog.WarnContext(ctx, "outbox_expired", "deleted", n)
		}
		return nil
	}
}
