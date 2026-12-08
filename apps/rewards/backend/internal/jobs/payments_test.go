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
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// fakeDigest is the failing payments and the outbox: what it was asked, and what it queued.
type fakeDigest struct {
	items    []repository.Payment
	err      error
	queueErr error
	writes   bool // QueueEmail reports that a row was written; false, as when email is off or the dedupe key is taken

	before   []time.Time
	queued   []queuedEmail
	queueing int
}

type queuedEmail struct {
	template, to, dedupe string
	payload              any
}

func (f *fakeDigest) FailedPaymentsSince(_ context.Context, before time.Time) ([]repository.Payment, error) {
	f.before = append(f.before, before)
	return f.items, f.err
}

func (f *fakeDigest) QueueEmail(_ context.Context, template, to string, payload any, dedupe string) (bool, error) {
	f.queueing++
	if f.queueErr != nil {
		return false, f.queueErr
	}
	f.queued = append(f.queued, queuedEmail{template, to, dedupe, payload})
	return f.writes, nil
}

func failing(claimNo string, coins int, code string, since time.Time) repository.Payment {
	return repository.Payment{ClaimNo: claimNo, Amount: coins, Status: repository.PaymentFailed, FailureCode: code, FailedSince: &since,
		UserEmail: "sam@example.com", UserName: "Sam Fernando", ToAddress: "0xAbC1"}
}

// The digest asks for the payments failing since 24 hours ago or before, and queues one email to People Operations for
// the day, with the claim, coins, code and start of each, and nothing of the claimant or the wallet.
func TestFailedPaymentsDigestQueuesOneEmailForTheDay(t *testing.T) {
	captureLogs(t)
	since := time.Date(2027, 3, 3, 8, 0, 0, 0, time.UTC)
	store := &fakeDigest{writes: true, items: []repository.Payment{
		failing("RW-0012", 150, "insufficient_funds", since), failing("RW-0007", 1, "wallet_not_found", since.Add(time.Hour)),
	}}
	// The clock is 23:30 on 5 March in UTC-5, which is 04:30 on 6 March UTC: the day is the UTC one, as the job's schedule is.
	zone := time.FixedZone("UTC-5", -5*3600)
	now := time.Date(2027, 3, 5, 23, 30, 0, 0, zone)
	if err := FailedPaymentsDigest(store, "po@example.com", func() time.Time { return now })(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []time.Time{now.Add(-24 * time.Hour)}; len(store.before) != 1 || !store.before[0].Equal(want[0]) {
		t.Errorf("asked for failures since %v, want %v", store.before, want)
	}
	want := queuedEmail{notifications.TemplatePaymentsFailed, "po@example.com", "payments_failed:2027-03-06", notifications.PaymentsFailedDigest{Items: []notifications.FailedPayment{
		{ClaimNo: "RW-0012", Coins: 150, FailureCode: "insufficient_funds", FailedSince: since},
		{ClaimNo: "RW-0007", Coins: 1, FailureCode: "wallet_not_found", FailedSince: since.Add(time.Hour)},
	}}}
	if len(store.queued) != 1 || !reflect.DeepEqual(store.queued[0], want) {
		t.Fatalf("queued %+v, want %+v", store.queued, want)
	}
}

// The log line says a digest was queued only when a row was written: the store writes nothing while email is off
// (no EMAIL_BASE_URL), for an address it cannot use, or for a dedupe key already there, and a line that read as if a
// digest went out each day would mislead the person reading the log of a replica that sends none. The count is all
// the line carries, and no address.
func TestFailedPaymentsDigestLogsOnlyWhatWasQueued(t *testing.T) {
	now := func() time.Time { return time.Date(2027, 3, 5, 3, 0, 0, 0, time.UTC) }
	items := []repository.Payment{failing("RW-0012", 5, "rejected", now()), failing("RW-0013", 6, "rejected", now())}
	for name, writes := range map[string]bool{"a row was queued": true, "nothing was queued": false} {
		logs := captureLogs(t)
		store := &fakeDigest{items: items, writes: writes}
		if err := FailedPaymentsDigest(store, "po@example.com", now)(context.Background()); err != nil {
			t.Fatal(err)
		}
		line := logs.String()
		if got := strings.Contains(line, "payments_failed_digest"); got != writes {
			t.Errorf("%s: log %q, digest line %v, want %v", name, line, got, writes)
		}
		if writes && !strings.Contains(line, "payments=2") {
			t.Errorf("%s: log %q, want the count of payments", name, line)
		}
		if strings.Contains(line, "@") {
			t.Errorf("%s: the log names an address: %q", name, line)
		}
	}
}

// Nothing failing, or nobody to tell: nothing is asked or queued.
func TestFailedPaymentsDigestQueuesNothing(t *testing.T) {
	captureLogs(t)
	now := func() time.Time { return time.Date(2027, 3, 5, 3, 0, 0, 0, time.UTC) }
	since := now().Add(-48 * time.Hour)

	none := &fakeDigest{}
	if err := FailedPaymentsDigest(none, "po@example.com", now)(context.Background()); err != nil || none.queueing != 0 {
		t.Errorf("no failing payments: %v, queued %d", err, none.queueing)
	}
	nobody := &fakeDigest{items: []repository.Payment{failing("RW-0012", 5, "rejected", since)}}
	if err := FailedPaymentsDigest(nobody, "", now)(context.Background()); err != nil || nobody.queueing != 0 || len(nobody.before) != 0 {
		t.Errorf("no recipient: %v, queued %d, asked %d times; want neither", err, nobody.queueing, len(nobody.before))
	}
}

// A store that fails is the run's failure, with nothing queued.
func TestFailedPaymentsDigestFailures(t *testing.T) {
	captureLogs(t)
	now := func() time.Time { return time.Date(2027, 3, 5, 3, 0, 0, 0, time.UTC) }
	boom := errors.New("db down")
	read := &fakeDigest{err: boom}
	if err := FailedPaymentsDigest(read, "po@example.com", now)(context.Background()); !errors.Is(err, boom) || read.queueing != 0 {
		t.Errorf("read failure: %v, queued %d", err, read.queueing)
	}
	queue := &fakeDigest{items: []repository.Payment{failing("RW-0012", 5, "rejected", now())}, queueErr: boom}
	if err := FailedPaymentsDigest(queue, "po@example.com", now)(context.Background()); !errors.Is(err, boom) {
		t.Errorf("queue failure: %v", err)
	}
}
