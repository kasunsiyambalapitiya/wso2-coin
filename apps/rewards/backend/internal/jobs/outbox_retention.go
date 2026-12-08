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
)

const (
	// RetentionPeriod is how long a SENT or FAILED outbox row is kept: a row holds an address and a name, and
	// nothing reads it once the email is settled (the claim's history is the record).
	RetentionPeriod = 30 * 24 * time.Hour

	// RetentionBatch is how many rows one run deletes. The job runs hourly, so that is 12,000 a day, far more
	// than the emails Rewards queues in one.
	RetentionBatch = 500
)

// RetentionStore deletes the outbox's settled rows (repository.Store). DeleteSettledEmails deletes up to limit
// SENT or FAILED rows created before the given time, and says how many.
type RetentionStore interface {
	DeleteSettledEmails(ctx context.Context, before time.Time, limit int) (int, error)
}

// OutboxRetention is the hourly job that deletes the SENT and FAILED outbox rows created more than
// RetentionPeriod ago, RetentionBatch a run (backend-spec §9). A PENDING row is never deleted, however old: it is
// still to be sent. It is a job of its own, not a step of the sender, so the promise holds while email is off or
// the sender is down; it takes its own lock like any job. It scans the table once an hour and adds no index for
// that: the table is small. It logs how many went (a count, nothing else), and nothing when none did.
func OutboxRetention(store RetentionStore, now func() time.Time) func(context.Context) error {
	return func(ctx context.Context) error {
		n, err := store.DeleteSettledEmails(ctx, now().Add(-RetentionPeriod), RetentionBatch)
		if err != nil {
			return err
		}
		if n > 0 {
			slog.InfoContext(ctx, "outbox_pruned", "deleted", n)
		}
		return nil
	}
}
