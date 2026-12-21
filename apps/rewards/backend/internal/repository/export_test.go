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
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// SetClock gives the store another clock, for the tests of the external package that pin the time of a write.
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// SetCategoryWait shortens how long a write to the set of categories waits for the category lock, in seconds, so a
// test can hold the lock and see the refusal (ErrCategorySetBusy) without waiting the server's 10.
func (s *Store) SetCategoryWait(seconds int) { s.categoryWait = seconds }

// SetClaimantWait shortens how long a send waits for its claimant's lock, in seconds, so a test can hold the lock and
// see the refusal (ErrClaimantBusy) without waiting the server's 10.
func (s *Store) SetClaimantWait(seconds int) { s.claimantWait = seconds }

// ClaimantLockSuffix is the suffix of a claimant's lock name, for the test that holds the lock from outside.
var ClaimantLockSuffix = claimantLockSuffix

// FKConstraint and ActivityGone are the helpers that read a foreign key violation, for the test that feeds them the
// messages of a real server.
var (
	FKConstraint = fkConstraint
	ActivityGone = activityGone
)

// QueueEmailWithCC adds one outbox row copied to cc, in a transaction of its own, as a change that queues an email with
// copies does (enqueueCC), for the tests of the external package. queued is QueueEmail's.
func (s *Store) QueueEmailWithCC(ctx context.Context, template, to string, cc []string, payload any, dedupe string) (queued bool, err error) {
	err = s.inTx(ctx, func(q *store.Queries) error {
		queued, _, err = s.enqueueRow(ctx, q, template, to, cc, payload, dedupe)
		return err
	})
	return queued, err
}
