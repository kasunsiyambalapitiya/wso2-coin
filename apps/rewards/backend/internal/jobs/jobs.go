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

// Package jobs runs the in-process background jobs. Each job runs on its own
// ticker, and a run happens only on the replica that gets the job's MySQL
// GET_LOCK, so a job runs on one replica at a time. Every replica's tick can win
// the lock, so with N replicas an hourly job can run up to N times an hour; that
// is harmless, as the jobs are idempotent.
package jobs

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/payout"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// Daily is a once-a-day schedule in a time zone.
type Daily struct {
	Hour, Minute int
	Loc          *time.Location
}

// Last is the most recent scheduled time at or before now.
func (d Daily) Last(now time.Time) time.Time {
	t := d.today(now)
	if t.After(now) {
		t = t.AddDate(0, 0, -1)
	}
	return t
}

// today is the scheduled time on now's day.
func (d Daily) today(now time.Time) time.Time {
	n := now.In(d.Loc)
	return time.Date(n.Year(), n.Month(), n.Day(), d.Hour, d.Minute, 0, 0, d.Loc)
}

// due reports whether a run is due at now. A job that has never run waits
// for today's scheduled time, so its first run is a scheduled one.
func (d Daily) due(lastRun *time.Time, now time.Time) bool {
	if lastRun == nil {
		return !d.today(now).After(now)
	}
	return lastRun.Before(d.Last(now))
}

// Job is one background job. Every is the tick; a Daily job checks each tick
// whether today's run is still due. FirstAfter, when set, is the wait before
// the first tick, so a job that ticks hourly does not wait an hour after the
// replica starts (a replica that is redeployed more often than that would
// never run it); every tick after it is Every apart. Run gets the saved state
// and returns the cursor to save.
type Job struct {
	Name       string
	Every      time.Duration
	FirstAfter time.Duration
	Daily      *Daily
	Run        func(ctx context.Context, st repository.JobState) (string, error)
}

// schedule is the wait before the job's first tick and the interval after it.
func (j Job) schedule() (first, every time.Duration) {
	every = j.Every
	if j.Daily != nil && every == 0 {
		every = time.Minute
	}
	first = every
	if j.FirstAfter > 0 {
		first = j.FirstAfter
	}
	return first, every
}

// LockStore is the job lock and state (repository.Store).
type LockStore interface {
	WithJobLock(ctx context.Context, name string, fn func(context.Context) error) (bool, error)
	GetJobState(ctx context.Context, job string) (repository.JobState, error)
	SaveJobState(ctx context.Context, job string, st repository.JobState) error
}

// stopGrace is how long Stop waits for the runs after cancelling them. A run cancelled at the shutdown deadline can
// still have writes to land, each on a context of its own that outlives the cancellation: the outbox marks a delivered
// email SENT (markTimeout) and then hands back the rows it did not try (markTimeout again), two writes one after the
// other, and the payout records the outcome of a transfer (payout.SettleTimeout, one write: the run stops before the
// next payment). The grace covers the longest of those, and a second more so that a run that takes all of its time
// still ends inside it; a shorter one would have main close the database under a write that is still landing. It is
// no longer than that either: main drains requests for up to 15 seconds before it calls Stop, and the process has to
// be done inside the 30 seconds a pod is given.
const stopGrace = max(2*markTimeout, payout.SettleTimeout) + time.Second

// Runner starts and ticks the jobs.
type Runner struct {
	store      LockStore
	now        func() time.Time
	grace      time.Duration      // how long Stop waits for the runs after cancelling them
	running    sync.WaitGroup     // one per job goroutine
	cancelRuns context.CancelFunc // cancels the runs in progress
}

// NewRunner builds a runner.
func NewRunner(s LockStore) *Runner {
	return &Runner{store: s, now: time.Now, grace: stopGrace, cancelRuns: func() {}}
}

// Start runs every job on its own goroutine until ctx is cancelled. A run in
// progress when ctx is cancelled is not cut short; Stop waits for it.
func (r *Runner) Start(ctx context.Context, jobs []Job) {
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r.cancelRuns = cancel
	for _, j := range jobs {
		first, every := j.schedule()
		r.running.Add(1)
		go func(j Job) {
			defer r.running.Done()
			// The first tick comes after its own wait, then the job ticks every interval. Each tick, the
			// first included, takes the job's lock like any other.
			wait := time.NewTimer(first)
			select {
			case <-ctx.Done():
				wait.Stop()
				return
			case <-wait.C:
				if ctx.Err() != nil {
					return
				}
				r.tick(runCtx, j)
			}
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if ctx.Err() != nil {
						return
					}
					r.tick(runCtx, j)
				}
			}
		}(j)
	}
}

// Stop is called after Start's ctx is cancelled. It waits for the runs in
// progress to finish, so a cleanup run is not left halfway. When ctx ends
// first, it cancels those runs and waits once more, for at most stopGrace: a
// cancelled run still has to finish what it was in the middle of (the outbox
// marks a delivered email sent), and the caller closes the database as soon as
// Stop returns. A run still going after that is given up on and logged.
func (r *Runner) Stop(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		r.running.Wait()
		close(done)
	}()
	select {
	case <-done:
		r.cancelRuns()
		return
	case <-ctx.Done():
		slog.WarnContext(ctx, "jobs still running at the shutdown deadline; cancelling them")
	}
	r.cancelRuns()
	grace := time.NewTimer(r.grace)
	defer grace.Stop()
	select {
	case <-done:
	case <-grace.C:
		slog.Warn("jobs still running after being cancelled; giving up on them")
	}
}

// tick runs j once if this replica holds its lock and, for a daily job, a run
// is due. A failed run is logged as job_run through apierror.LogSafe: the
// database and upstream errors a job returns can carry user data.
func (r *Runner) tick(ctx context.Context, j Job) {
	defer func() {
		if p := recover(); p != nil {
			slog.ErrorContext(ctx, "job_run", "job", j.Name, "status", "failed", "panic", p)
		}
	}()
	_, err := r.store.WithJobLock(ctx, j.Name, func(ctx context.Context) error {
		st, err := r.store.GetJobState(ctx, j.Name)
		if err != nil {
			return err
		}
		now := r.now()
		if j.Daily != nil && !j.Daily.due(st.LastRunAt, now) {
			return errSkip
		}
		cursor, runErr := j.Run(ctx, st)
		next := repository.JobState{Cursor: st.Cursor, LastRunAt: &now, Status: "ok"}
		if runErr != nil {
			// Keep the last good run, so a daily job tries again on the next tick.
			next.LastRunAt = st.LastRunAt
			next.Status = "failed"
			slog.ErrorContext(ctx, "job_run", "job", j.Name, "status", "failed", "err", apierror.LogSafe(runErr))
		} else if cursor != "" {
			next.Cursor = cursor
		}
		return r.store.SaveJobState(ctx, j.Name, next)
	})
	// (false, nil) is a lock held by another replica; (false, err) means the
	// lock could not be asked for, which is a failed run.
	if err == nil || errors.Is(err, errSkip) {
		return
	}
	slog.ErrorContext(ctx, "job_run", "job", j.Name, "status", "failed", "err", apierror.LogSafe(err))
}

var errSkip = errors.New("not due")
