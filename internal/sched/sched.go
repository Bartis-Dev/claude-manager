// Package sched runs jobs on an interval or once a day.
package sched

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// Clock abstracts time so tests can drive the schedulers deterministically.
type Clock interface {
	Now() time.Time
	After(time.Duration) <-chan time.Time
}

// RealClock is the wall clock.
type RealClock struct{}

func (RealClock) Now() time.Time                         { return time.Now() }
func (RealClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Every runs job once per interval (first run after one interval). Jobs run in
// their own goroutine; a tick while the previous run is still going is skipped.
// It blocks until ctx is done, then waits for a running job to return.
func Every(ctx context.Context, c Clock, every time.Duration, job func(context.Context)) {
	var running atomic.Bool
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.After(every):
		}
		if !running.CompareAndSwap(false, true) {
			slog.Info("skip: previous run still going", "every", every)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer running.Store(false)
			job(ctx)
		}()
	}
}

// DailyAt runs job at start if due(now) says so (catch-up), then every day at
// hour:00 local time. due is not consulted again. Runs are sequential, and the
// next time is computed from the clock after each run so long jobs do not
// double-fire. It blocks until ctx is done.
func DailyAt(ctx context.Context, c Clock, hour int, due func(time.Time) bool, job func(context.Context)) {
	if due(c.Now()) {
		job(ctx)
	}
	for {
		now := c.Now()
		next := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, now.Location())
		if !next.After(now) {
			next = next.AddDate(0, 0, 1)
		}
		select {
		case <-ctx.Done():
			return
		case <-c.After(next.Sub(now)):
		}
		job(ctx)
	}
}
