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
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/payout"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// Stop waits stopGrace for the runs it cancelled, and main closes the database as soon as it returns, so the grace must
// cover the longest run of writes a cancelled run still lands, each on a context of its own: a cancelled outbox run can
// need two of them one after the other, the mark of the email whose send had just finished (markTimeout) and then the
// hand-back of the rows it did not try (markTimeout again), and a cancelled payout run lands the record of a transfer's
// outcome (payout.SettleTimeout, one write, since the loop stops before the next payment). With a grace for one outbox
// write the second was cut off and the untried rows waited out their lease with a try counted; with a grace under the
// settle timeout a paid payment stayed unrecorded. The grace keeps a margin over the longest, so a run that takes all of
// its time still finishes inside it, and it is no longer than that: main drains requests for up to 15 seconds and then
// calls Stop, and the process must be done inside the 30 seconds a pod is given.
func TestStopGraceCoversTheLongestRunOfWrites(t *testing.T) {
	const drain, podGrace = 15 * time.Second, 30 * time.Second // cmd/server/main.go, and the platform's termination grace
	longest := max(2*markTimeout, payout.SettleTimeout)
	if want := longest + time.Second; stopGrace < want {
		t.Errorf("stopGrace = %v, want at least %v (the longest run of writes, %v, and a second)", stopGrace, want, longest)
	}
	if drain+stopGrace >= podGrace {
		t.Errorf("the drain (%v) and stopGrace (%v) add up to %v, want under the %v a pod is given", drain, stopGrace, drain+stopGrace, podGrace)
	}
	if NewRunner(nil).grace != stopGrace {
		t.Errorf("a runner's grace = %v, want stopGrace %v", NewRunner(nil).grace, stopGrace)
	}
}

func TestLastScheduled(t *testing.T) {
	colombo, _ := time.LoadLocation("Asia/Colombo")
	d := Daily{Hour: 8, Minute: 0, Loc: colombo}
	now := time.Date(2026, 11, 11, 9, 30, 0, 0, colombo)
	if got := d.Last(now); !got.Equal(time.Date(2026, 11, 11, 8, 0, 0, 0, colombo)) {
		t.Fatalf("after 08:00 = %v", got)
	}
	now = time.Date(2026, 11, 11, 7, 59, 0, 0, colombo)
	if got := d.Last(now); !got.Equal(time.Date(2026, 11, 10, 8, 0, 0, 0, colombo)) {
		t.Fatalf("before 08:00 = %v", got)
	}
}

type fakeLocks struct {
	locked  bool
	lockErr error // the lock could not be asked for
	state   repository.JobState
	saved   []repository.JobState
}

func (f *fakeLocks) WithJobLock(ctx context.Context, _ string, fn func(context.Context) error) (bool, error) {
	if f.lockErr != nil {
		return false, f.lockErr
	}
	if f.locked {
		return false, nil
	}
	return true, fn(ctx)
}
func (f *fakeLocks) GetJobState(context.Context, string) (repository.JobState, error) {
	return f.state, nil
}
func (f *fakeLocks) SaveJobState(_ context.Context, _ string, st repository.JobState) error {
	f.saved = append(f.saved, st)
	f.state = st
	return nil
}

func TestRunnerTickLockAndDaily(t *testing.T) {
	locks := &fakeLocks{}
	now := time.Date(2026, 11, 11, 2, 30, 0, 0, time.UTC)
	r := NewRunner(locks)
	r.now = func() time.Time { return now }
	runs := 0
	job := Job{Name: "nightly", Daily: &Daily{Hour: 2, Loc: time.UTC},
		Run: func(_ context.Context, st repository.JobState) (string, error) { runs++; return "cursor-1", nil }}

	r.tick(context.Background(), job)
	r.tick(context.Background(), job)
	if runs != 1 || locks.state.Cursor != "cursor-1" || locks.state.Status != "ok" {
		t.Fatalf("daily job ran %d times, state %+v", runs, locks.state)
	}
	now = now.Add(24 * time.Hour)
	r.tick(context.Background(), job)
	if runs != 2 {
		t.Fatalf("next day not run: %d", runs)
	}

	locks.locked = true
	every := Job{Name: "evidence_cleanup", Every: time.Second, Run: func(context.Context, repository.JobState) (string, error) { runs++; return "", nil }}
	r.tick(context.Background(), every)
	if runs != 2 {
		t.Fatal("ran without the lock")
	}
	locks.locked = false
	failing := Job{Name: "stats", Every: time.Second, Run: func(context.Context, repository.JobState) (string, error) {
		return "", errors.New("boom")
	}}
	r.tick(context.Background(), failing)
	if locks.state.Status != "failed" {
		t.Fatalf("failed run recorded as %q", locks.state.Status)
	}
}

// A lock that cannot be asked for (no connection, GET_LOCK failed) is a
// failed run and is logged; a lock held by another replica is a quiet skip.
func TestRunnerTickLogsLockErrors(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	job := Job{Name: "evidence_cleanup", Every: time.Second, Run: func(context.Context, repository.JobState) (string, error) {
		t.Fatal("ran without the lock")
		return "", nil
	}}
	NewRunner(&fakeLocks{locked: true}).tick(context.Background(), job)
	if logs.Len() != 0 {
		t.Fatalf("a held lock was logged: %s", logs.String())
	}
	NewRunner(&fakeLocks{lockErr: errors.New("connection refused")}).tick(context.Background(), job)
	if got := logs.String(); !strings.Contains(got, "job_run") || !strings.Contains(got, "job=evidence_cleanup") ||
		!strings.Contains(got, "status=failed") || !strings.Contains(got, "connection refused") {
		t.Errorf("lock error not logged as a failed run: %q", got)
	}
}

// A job's database error is logged by its number: a duplicate entry quotes the key, which can hold an email.
func TestRunnerLogsErrorsThroughLogSafe(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	dup := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'you@wso2.com' for key 'rw_claims.uq_claims_request'"}
	job := Job{Name: "evidence_cleanup", Every: time.Second, Run: func(context.Context, repository.JobState) (string, error) {
		return "", dup
	}}
	locks := &fakeLocks{}
	NewRunner(locks).tick(context.Background(), job)
	if got := logs.String(); !strings.Contains(got, "mysql error 1062") || strings.Contains(got, "you@wso2.com") {
		t.Errorf("a failed run's database error = %q, want its number and no message", got)
	}
	logs.Reset()
	NewRunner(&fakeLocks{lockErr: dup}).tick(context.Background(), job)
	if got := logs.String(); !strings.Contains(got, "mysql error 1062") || strings.Contains(got, "you@wso2.com") {
		t.Errorf("a lock error = %q, want its number and no message", got)
	}
}

func TestFailedDailyRunRetriesNextTick(t *testing.T) {
	locks := &fakeLocks{}
	now := time.Date(2026, 11, 11, 2, 30, 0, 0, time.UTC)
	r := NewRunner(locks)
	r.now = func() time.Time { return now }
	runs := 0
	job := Job{Name: "nightly", Daily: &Daily{Hour: 2, Loc: time.UTC},
		Run: func(context.Context, repository.JobState) (string, error) { runs++; return "", errors.New("down") }}
	r.tick(context.Background(), job)
	now = now.Add(time.Minute)
	r.tick(context.Background(), job)
	if runs != 2 {
		t.Fatalf("a failed daily run was not retried: %d runs", runs)
	}
}

// A daily job that has never run waits for its hour, so its first run is a scheduled one.
func TestNewDailyJobWaitsForItsHour(t *testing.T) {
	locks := &fakeLocks{}
	now := time.Date(2026, 11, 11, 7, 0, 0, 0, time.UTC)
	r := NewRunner(locks)
	r.now = func() time.Time { return now }
	runs := 0
	job := Job{Name: "nightly", Daily: &Daily{Hour: 8, Loc: time.UTC},
		Run: func(context.Context, repository.JobState) (string, error) { runs++; return "", nil }}
	r.tick(context.Background(), job)
	if runs != 0 {
		t.Fatal("a new daily job ran before its hour")
	}
	now = time.Date(2026, 11, 11, 8, 0, 0, 0, time.UTC)
	r.tick(context.Background(), job)
	now = now.Add(time.Minute)
	r.tick(context.Background(), job)
	if runs != 1 {
		t.Fatalf("runs = %d at and after 08:00, want 1", runs)
	}
}

// A job that ticks hourly must not wait an hour for its first run: Stage redeploys more often than that, so a
// replica could be replaced before it ever ran the job. FirstAfter is the wait before the first tick; the lock
// and the run are the same as for any other tick.
func TestRunnerFirstTickIsNotAFullIntervalAway(t *testing.T) {
	r := NewRunner(&fakeLocks{})
	ran := make(chan struct{}, 8)
	job := Job{Name: "evidence_cleanup", Every: time.Hour, FirstAfter: 10 * time.Millisecond,
		Run: func(context.Context, repository.JobState) (string, error) { ran <- struct{}{}; return "", nil }}
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx, []Job{job})
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("an hourly job with FirstAfter 10ms did not run within 5s of the start")
	}
	cancel()
	r.Stop(context.Background())
	select {
	case <-ran:
		t.Fatal("the job ran a second time within the hour")
	default:
	}
}

// Without FirstAfter a job's first tick is one interval away, as before; a daily job ticks every minute.
func TestRunnerFirstTickDefaults(t *testing.T) {
	for name, tc := range map[string]struct {
		job          Job
		wantFirst    time.Duration
		wantInterval time.Duration
	}{
		"hourly, no first delay": {Job{Every: time.Hour}, time.Hour, time.Hour},
		"hourly, first after 2m": {Job{Every: time.Hour, FirstAfter: 2 * time.Minute}, 2 * time.Minute, time.Hour},
		"daily":                  {Job{Daily: &Daily{Hour: 2, Loc: time.UTC}}, time.Minute, time.Minute},
	} {
		first, every := tc.job.schedule()
		if first != tc.wantFirst || every != tc.wantInterval {
			t.Errorf("%s: schedule = %v, %v; want %v, %v", name, first, every, tc.wantFirst, tc.wantInterval)
		}
	}
}

// A replica that is stopped before the first tick never runs the job.
func TestRunnerStopBeforeFirstTick(t *testing.T) {
	r := NewRunner(&fakeLocks{})
	job := Job{Name: "evidence_cleanup", Every: time.Hour, FirstAfter: time.Hour,
		Run: func(context.Context, repository.JobState) (string, error) {
			t.Error("ran after the shutdown")
			return "", nil
		}}
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx, []Job{job})
	cancel()
	r.Stop(context.Background())
}

// Shutdown stops new runs but lets a run in progress finish, so a cleanup is not left halfway.
func TestRunnerStopLetsARunInProgressFinish(t *testing.T) {
	r := NewRunner(&fakeLocks{})
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	runs := 0
	var runErr error
	job := Job{Name: "evidence_cleanup", Every: time.Millisecond, Run: func(ctx context.Context, _ repository.JobState) (string, error) {
		runs++
		once.Do(func() { close(started); <-release; runErr = ctx.Err() })
		return "", nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx, []Job{job})
	<-started
	cancel()
	stopped := make(chan struct{})
	go func() { r.Stop(context.Background()); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("Stop returned while a run was in progress")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-stopped
	if runErr != nil || runs != 1 {
		t.Fatalf("run context err = %v, runs = %d; want the run to finish uncancelled and no new run", runErr, runs)
	}
}

func TestRunnerStopCancelsRunsAtTheDeadline(t *testing.T) {
	captureLogs(t) // the run's cancellation and the shutdown warning are logged; this test is about the cancel
	r := NewRunner(&fakeLocks{})
	started, cancelled := make(chan struct{}), make(chan struct{})
	var once sync.Once
	job := Job{Name: "evidence_cleanup", Every: time.Millisecond, Run: func(ctx context.Context, _ repository.JobState) (string, error) {
		once.Do(func() { close(started); <-ctx.Done(); close(cancelled) })
		return "", ctx.Err()
	}}
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx, []Job{job})
	<-started
	cancel()
	deadline, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	r.Stop(deadline)
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("the run was not cancelled after the shutdown deadline")
	}
}

// Stop returns only when the runs it has just cancelled have finished what they were in the middle of: main closes
// the database right after Stop, and a run cancelled at the shutdown deadline still has a write to land (the outbox
// marks a delivered email SENT on a context of its own). So Stop waits for them after cancelling, as it waits for
// them before.
func TestRunnerStopWaitsForCancelledRunsToFinish(t *testing.T) {
	captureLogs(t) // Stop warns that it is cancelling the run; this test is about the wait that follows
	r := NewRunner(&fakeLocks{})
	started := make(chan struct{})
	var finished atomic.Bool
	var once sync.Once
	job := Job{Name: "email_outbox", Every: time.Millisecond, Run: func(ctx context.Context, _ repository.JobState) (string, error) {
		once.Do(func() {
			close(started)
			<-ctx.Done()
			time.Sleep(100 * time.Millisecond) // the mark that must still land after the cancellation
			finished.Store(true)
		})
		return "", nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx, []Job{job})
	<-started
	cancel()
	deadline, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	r.Stop(deadline)
	if !finished.Load() {
		t.Fatal("Stop returned before the cancelled run finished its work")
	}
}

// The wait after the cancellation is bounded: a run that ignores its context must not hold the shutdown up for
// good, so Stop gives up on it after the grace and says so.
func TestRunnerStopGivesUpOnARunThatIgnoresItsContext(t *testing.T) {
	logs := captureLogs(t)
	r := NewRunner(&fakeLocks{})
	r.grace = 100 * time.Millisecond
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	job := Job{Name: "email_outbox", Every: time.Millisecond, Run: func(context.Context, repository.JobState) (string, error) {
		once.Do(func() { close(started); <-release }) // never looks at ctx
		return "", nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx, []Job{job})
	<-started
	cancel()
	deadline, stop := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer stop()
	begun := time.Now()
	r.Stop(deadline)
	took := time.Since(begun)
	close(release) // let the goroutine go
	if took < 100*time.Millisecond || took > 5*time.Second {
		t.Fatalf("Stop took %v, want it to wait the 100ms grace for the run and then give up", took)
	}
	if got := logs.String(); !strings.Contains(got, "giving up") {
		t.Errorf("log = %q, want a warning that Stop gave up on a run", got)
	}
}

// With nothing running, and with runs that finish inside the deadline, Stop is quick and quiet.
func TestRunnerStopIsQuickWhenNothingRuns(t *testing.T) {
	logs := captureLogs(t)
	r := NewRunner(&fakeLocks{})
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx, []Job{{Name: "email_outbox", Every: time.Hour, Run: func(context.Context, repository.JobState) (string, error) { return "", nil }}})
	cancel()
	begun := time.Now()
	r.Stop(context.Background())
	if took := time.Since(begun); took > time.Second {
		t.Fatalf("Stop took %v with nothing running", took)
	}
	if logs.Len() != 0 {
		t.Fatalf("log = %q, want nothing", logs.String())
	}
}
