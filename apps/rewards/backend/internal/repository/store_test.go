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
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
)

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

var deadlock = &mysql.MySQLError{Number: errDeadlock, Message: "Deadlock found when trying to get lock"}

// A transaction that keeps deadlocking is tried 1 + txRetries times. Only the tries that are followed by
// another one are logged as retried: the last failure is returned, not announced as a retry.
func TestRetryTxLogsOnlyRealRetries(t *testing.T) {
	logs := captureLogs(t)
	calls := 0
	err := retryTx(context.Background(), func() error { calls++; return deadlock })
	if !errors.Is(err, deadlock) {
		t.Fatalf("err = %v, want the deadlock", err)
	}
	if calls != txRetries+1 {
		t.Fatalf("%d tries, want %d", calls, txRetries+1)
	}
	if n := strings.Count(logs.String(), "transaction retried"); n != txRetries {
		t.Fatalf("%d retry log lines, want %d:\n%s", n, txRetries, logs)
	}
}

func TestRetryTxStopsOnSuccessOrOtherErrors(t *testing.T) {
	logs := captureLogs(t)
	other := errors.New("not a deadlock")
	for name, tc := range map[string]struct {
		answers []error
		want    error
		calls   int
	}{
		"first try works":       {[]error{nil}, nil, 1},
		"other error":           {[]error{other}, other, 1},
		"deadlock, then works":  {[]error{deadlock, nil}, nil, 2},
		"lock wait, then other": {[]error{&mysql.MySQLError{Number: errLockWait}, other}, other, 2},
	} {
		logs.Reset()
		calls := 0
		err := retryTx(context.Background(), func() error { err := tc.answers[calls]; calls++; return err })
		if !errors.Is(err, tc.want) || calls != tc.calls {
			t.Errorf("%s: err %v after %d tries, want %v after %d", name, err, calls, tc.want, tc.calls)
		}
		if n := strings.Count(logs.String(), "transaction retried"); n != tc.calls-1 {
			t.Errorf("%s: %d retry log lines, want %d", name, n, tc.calls-1)
		}
	}
}

// The wait between tries ends when the request does: a client that went away does not keep a connection
// sleeping, and the caller gets the context's error.
func TestRetryTxWaitEndsWithTheContext(t *testing.T) {
	captureLogs(t)
	prev := txBackoff
	txBackoff = time.Hour
	t.Cleanup(func() { txBackoff = prev })

	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	done := make(chan error, 1)
	go func() {
		done <- retryTx(ctx, func() error { calls++; return deadlock })
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if calls != 1 {
			t.Fatalf("%d tries, want 1", calls)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the backoff ignored the cancelled context")
	}
}

// The claim flow tells its two duplicate keys apart by the index name at the end of the MySQL message (MySQL 8
// writes "table.index"; older servers the index alone). The quoted entry comes first and is the user's data,
// so a value that looks like a key name cannot fool it.
func TestDuplicateKey(t *testing.T) {
	dup := func(msg string) error { return &mysql.MySQLError{Number: errDuplicateEntry, Message: msg} }
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"request":          {dup("Duplicate entry 'you@wso2.com-6f1c0e5e' for key 'rw_claims.uq_claims_request'"), "uq_claims_request"},
		"event key":        {dup("Duplicate entry 'you@wso2.com-hackathon-code fest-2027' for key 'rw_claim_event_keys.PRIMARY'"), "PRIMARY"},
		"no table":         {dup("Duplicate entry 'x' for key 'uq_claims_request'"), "uq_claims_request"},
		"wrapped":          {fmt.Errorf("insert: %w", dup("Duplicate entry 'x' for key 'rw_claims.uq_claims_request'")), "uq_claims_request"},
		"look-alike value": {dup("Duplicate entry 'for key 'rw_claim_event_keys.PRIMARY'' for key 'rw_claims.uq_claims_request'"), "uq_claims_request"},
		"no key named":     {dup("Duplicate entry 'x'"), ""},
		"deadlock":         {deadlock, ""},
		"other error":      {errors.New("for key 'PRIMARY'"), ""},
		"nil":              {nil, ""},
	} {
		if got := duplicateKey(tc.err); got != tc.want {
			t.Errorf("%s: duplicateKey = %q, want %q", name, got, tc.want)
		}
	}
}

// A foreign key violation (MySQL error 1452, no referenced row) names its constraint, which is what tells one
// foreign key from another: only the two that point at rw_activities mean the activity is gone. The other error
// about a foreign key, 1451 (a row is still referenced), is a different case again.
func TestFKConstraint(t *testing.T) {
	noParent := func(constraint string) *mysql.MySQLError {
		return &mysql.MySQLError{Number: errNoReferencedRow, Message: "Cannot add or update a child row: a foreign key constraint fails " +
			"(`rw`.`rw_claims`, CONSTRAINT `" + constraint + "` FOREIGN KEY (`activity_id`) REFERENCES `rw_activities` (`id`))"}
	}
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"claims":           {noParent("fk_claims_activity"), "fk_claims_activity"},
		"quota":            {noParent("fk_claim_quota_activity"), "fk_claim_quota_activity"},
		"another key":      {noParent("fk_claim_links_claim"), "fk_claim_links_claim"},
		"wrapped":          {fmt.Errorf("insert: %w", noParent("fk_claims_activity")), "fk_claims_activity"},
		"no constraint":    {&mysql.MySQLError{Number: errNoReferencedRow, Message: "Cannot add or update a child row"}, ""},
		"unterminated":     {&mysql.MySQLError{Number: errNoReferencedRow, Message: "fails (CONSTRAINT `fk_claims_activity"}, ""},
		"still referenced": {&mysql.MySQLError{Number: 1451, Message: "Cannot delete or update a parent row: a foreign key constraint fails (`rw`.`rw_claims`, CONSTRAINT `fk_claims_activity` FOREIGN KEY)"}, ""},
		"duplicate":        {&mysql.MySQLError{Number: errDuplicateEntry}, ""},
		"deadlock":         {deadlock, ""},
		"other error":      {errors.New("a foreign key constraint fails (CONSTRAINT `fk_claims_activity`)"), ""},
		"nil":              {nil, ""},
	} {
		if got := fkConstraint(tc.err); got != tc.want {
			t.Errorf("%s: fkConstraint = %q, want %q", name, got, tc.want)
		}
	}
}

// A claim for an activity that was deleted is told from any other foreign key violation, which is an error like any
// other (the handler logs it by its number and answers 500).
func TestActivityGone(t *testing.T) {
	noParent := func(constraint string) error {
		return &mysql.MySQLError{Number: errNoReferencedRow, Message: "Cannot add or update a child row: a foreign key constraint fails " +
			"(`rw`.`t`, CONSTRAINT `" + constraint + "` FOREIGN KEY (`x`) REFERENCES `y` (`id`))"}
	}
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"the claim insert":      {noParent("fk_claims_activity"), true},
		"the quota upsert":      {noParent("fk_claim_quota_activity"), true},
		"wrapped":               {fmt.Errorf("upsert: %w", noParent("fk_claim_quota_activity")), true},
		"a link of no claim":    {noParent("fk_claim_links_claim"), false},
		"an event of no claim":  {noParent("fk_claim_events_claim"), false},
		"a key of no claim":     {noParent("fk_claim_event_keys_claim"), false},
		"an upload of no claim": {noParent("fk_evidence_files_claim"), false},
		"no constraint named":   {&mysql.MySQLError{Number: errNoReferencedRow, Message: "Cannot add or update a child row"}, false},
		"the activity's parent": {noParent("fk_activities_subcategory"), false},
		"not a foreign key":     {&mysql.MySQLError{Number: errDuplicateEntry, Message: "CONSTRAINT `fk_claims_activity`"}, false},
		"nil":                   {nil, false},
	} {
		if got := activityGone(tc.err); got != tc.want {
			t.Errorf("%s: activityGone = %v, want %v", name, got, tc.want)
		}
	}
}

// The refusal names who decided in its fields; the error text is fixed, so a log line or a wrapped message
// built from the error never carries the name.
func TestAlreadyDecidedErrorHasNoName(t *testing.T) {
	err := ErrAlreadyDecided{Outcome: "APPROVED", ByName: "Nimal Perera"}
	if got := err.Error(); got != "claim already decided" || strings.Contains(got, "Nimal") {
		t.Errorf("Error() = %q, want the fixed text without the name", got)
	}
	if got := fmt.Sprint(fmt.Errorf("reject: %w", err)); strings.Contains(got, "Nimal") || strings.Contains(got, "APPROVED") {
		t.Errorf("a wrapped error carries the decision: %q", got)
	}
	var decided ErrAlreadyDecided
	if !errors.As(fmt.Errorf("reject: %w", err), &decided) || decided.ByName != "Nimal Perera" || decided.Outcome != "APPROVED" {
		t.Errorf("errors.As = %+v: the fields must survive wrapping", decided)
	}
}

// The suffix a create draws for a slug past -20 is what catalog.SlugCandidate takes, which refuses anything but
// 8 lower-case hex characters: the production caller keeps the precondition.
func TestRandomHexIsASlugSuffix(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 2000; i++ {
		h := randomHex()
		id, err := catalog.SlugCandidate("fire-marshal", catalog.KindActivity, maxSlugTries, h) // an error on a bad suffix
		if err != nil || !catalog.ValidSlug(id) || !strings.HasSuffix(id, "-"+h) {
			t.Fatalf("suffix %q made the id %q (%v)", h, id, err)
		}
		seen[h] = true
	}
	if len(seen) < 1990 {
		t.Errorf("2000 draws gave %d different suffixes: not random", len(seen))
	}
}
