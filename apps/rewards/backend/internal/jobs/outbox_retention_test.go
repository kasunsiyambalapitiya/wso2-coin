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
	"slices"
	"testing"
	"time"
)

// fakeRetention is the outbox's old rows: what each delete was asked, and what it answers, in the order asked.
type fakeRetention struct {
	settled, unsent       int // rows each delete answers
	settledErr, unsentErr error

	calls  []string // "settled" or "unsent", in order
	before []time.Time
	limit  []int
}

func (f *fakeRetention) DeleteSettledEmails(_ context.Context, before time.Time, limit int) (int, error) {
	f.calls = append(f.calls, "settled")
	f.before, f.limit = append(f.before, before), append(f.limit, limit)
	return f.settled, f.settledErr
}

func (f *fakeRetention) DeleteUnsentEmails(_ context.Context, before time.Time, limit int) (int, error) {
	f.calls = append(f.calls, "unsent")
	f.before, f.limit = append(f.before, before), append(f.limit, limit)
	return f.unsent, f.unsentErr
}

// msgs is the log lines with msg, each as it was written.
func msgs(lines []map[string]any, msg string) []map[string]any {
	var out []map[string]any
	for _, l := range lines {
		if l["msg"] == msg {
			out = append(out, l)
		}
	}
	return out
}

// What the retention keeps: every row for 30 days, then it goes, 500 settled and 500 unsent a run (TM-11: an
// email still PENDING after 30 days is dropped unsent). A count is logged and nothing else: outbox_pruned for the
// settled rows, an outbox_expired WARN for the unsent ones, and none when nothing went. The store's error is the
// run's error.
func TestOutboxRetentionDeletesRowsAfter30Days(t *testing.T) {
	lines := logLines(t)
	now := time.Unix(1_800_000_000, 0)
	store := &fakeRetention{settled: 7, unsent: 2}
	if err := OutboxRetention(store, func() time.Time { return now })(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Unsent rows go one lease (5 minutes) later than settled ones: past any lease a claim took before they went stale.
	want, wantUnsent := now.Add(-30*24*time.Hour), now.Add(-30*24*time.Hour-5*time.Minute)
	if !slices.Equal(store.calls, []string{"settled", "unsent"}) || !slices.Equal(store.limit, []int{500, 500}) ||
		!store.before[0].Equal(want) || !store.before[1].Equal(wantUnsent) {
		t.Fatalf("deleted %v before %v, limits %v; want settled before %v then unsent before %v, limit 500", store.calls, store.before, store.limit, want, wantUnsent)
	}
	got := lines()
	if pruned := msgs(got, "outbox_pruned"); len(pruned) != 1 || pruned[0]["deleted"] != float64(7) || pruned[0]["level"] != "INFO" || len(pruned[0]) != 4 {
		t.Fatalf("log = %v, want one outbox_pruned INFO with the count and nothing else", got)
	}
	if expired := msgs(got, "outbox_expired"); len(expired) != 1 || expired[0]["deleted"] != float64(2) || expired[0]["level"] != "WARN" || len(expired[0]) != 4 {
		t.Fatalf("log = %v, want one outbox_expired WARN with the count and nothing else", got)
	}

	// Nothing to delete logs nothing.
	lines = logLines(t)
	store = &fakeRetention{}
	if err := OutboxRetention(store, func() time.Time { return now })(context.Background()); err != nil || len(store.calls) != 2 {
		t.Fatalf("nothing to delete: Run = %v, calls %v; want nil and both deletes", err, store.calls)
	}
	if got := lines(); len(got) != 0 {
		t.Fatalf("log = %v, want nothing", got)
	}

	// A failed delete is the run's error (the runner logs it through LogSafe); a failed first one stops the run.
	boom := errors.New("db down")
	store = &fakeRetention{settledErr: boom}
	if err := OutboxRetention(store, func() time.Time { return now })(context.Background()); !errors.Is(err, boom) || !slices.Equal(store.calls, []string{"settled"}) {
		t.Fatalf("Run = %v after %v, want the store's error and no second delete", err, store.calls)
	}
	store = &fakeRetention{settled: 3, unsentErr: boom}
	if err := OutboxRetention(store, func() time.Time { return now })(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("Run = %v, want the store's error", err)
	}
}
