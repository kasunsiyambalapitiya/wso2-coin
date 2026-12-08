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
	"testing"
	"time"
)

// fakeRetention is the outbox's settled rows: what the delete was asked, and what it answers.
type fakeRetention struct {
	before time.Time
	limit  int
	n      int
	err    error
	calls  int
}

func (f *fakeRetention) DeleteSettledEmails(_ context.Context, before time.Time, limit int) (int, error) {
	f.calls++
	f.before, f.limit = before, limit
	return f.n, f.err
}

// What the retention keeps: SENT and FAILED rows for 30 days, then they go, 500 a run. A count is logged and
// nothing else, and none when nothing went. The store's error is the run's error.
func TestOutboxRetentionDeletesSettledRowsAfter30Days(t *testing.T) {
	lines := logLines(t)
	now := time.Unix(1_800_000_000, 0)
	store := &fakeRetention{n: 7}
	if err := OutboxRetention(store, func() time.Time { return now })(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := now.Add(-30 * 24 * time.Hour); store.calls != 1 || !store.before.Equal(want) || store.limit != 500 {
		t.Fatalf("deleted %d times before %v, limit %d; want once before %v, limit 500", store.calls, store.before, store.limit, want)
	}
	var pruned []map[string]any
	for _, l := range lines() {
		if l["msg"] == "outbox_pruned" {
			pruned = append(pruned, l)
		}
	}
	if len(pruned) != 1 || pruned[0]["deleted"] != float64(7) || len(pruned[0]) != 4 {
		t.Fatalf("log = %v, want one outbox_pruned with the count and nothing else", pruned)
	}

	// Nothing to delete logs nothing.
	lines = logLines(t)
	store = &fakeRetention{}
	if err := OutboxRetention(store, func() time.Time { return now })(context.Background()); err != nil || store.calls != 1 {
		t.Fatalf("nothing to delete: Run = %v, %d calls; want nil and 1", err, store.calls)
	}
	if got := lines(); len(got) != 0 {
		t.Fatalf("log = %v, want nothing", got)
	}

	// A failed delete is the run's error (the runner logs it through LogSafe).
	boom := errors.New("db down")
	store = &fakeRetention{err: boom}
	if err := OutboxRetention(store, func() time.Time { return now })(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("Run = %v, want the store's error", err)
	}
}
