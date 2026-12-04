package sched

import (
	"context"
	"sync"
	"testing"
	"time"
)

// fakeClock fires After channels only on Advance; reg reports each After call
// (with its duration) so tests can sync on the scheduler reaching its wait.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []waiter
	reg     chan time.Duration
}

type waiter struct {
	at time.Time
	ch chan time.Time
}

func newFake(now time.Time) *fakeClock {
	return &fakeClock{now: now, reg: make(chan time.Duration, 100)}
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) After(d time.Duration) <-chan time.Time {
	f.mu.Lock()
	ch := make(chan time.Time, 1)
	f.waiters = append(f.waiters, waiter{f.now.Add(d), ch})
	f.mu.Unlock()
	f.reg <- d
	return ch
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
	keep := f.waiters[:0]
	for _, w := range f.waiters {
		if w.at.After(f.now) {
			keep = append(keep, w)
			continue
		}
		w.ch <- f.now
	}
	f.waiters = keep
}

func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting on channel")
		panic("unreachable")
	}
}

func TestEverySkipsWhileRunning(t *testing.T) {
	f := newFake(time.Date(2026, 12, 2, 10, 0, 0, 0, time.Local))
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{}, 10)
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		Every(ctx, f, 15*time.Minute, func(context.Context) {
			started <- struct{}{}
			<-release
		})
	}()

	recv(t, f.reg) // waiting for first tick
	f.Advance(15 * time.Minute)
	recv(t, started)
	recv(t, f.reg)
	f.Advance(15 * time.Minute) // job still blocked: must be skipped
	recv(t, f.reg)
	select {
	case <-started:
		t.Fatal("job started while previous run still going")
	default:
	}

	close(release)
	cancel()
	recv(t, done) // Every waits for the running job before returning
}

func TestEveryRunsAgainAfterJobFinished(t *testing.T) {
	f := newFake(time.Date(2026, 12, 2, 10, 0, 0, 0, time.Local))
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{}, 10)
	done := make(chan struct{})
	go func() {
		defer close(done)
		Every(ctx, f, time.Minute, func(context.Context) { ran <- struct{}{} })
	}()
	for i := 0; i < 2; i++ {
		recv(t, f.reg)
		f.Advance(time.Minute)
		recv(t, ran)
	}
	cancel()
	recv(t, done)
}

func TestDailyAtCatchUp(t *testing.T) {
	// 15:00, so next 12:00 is 21h away.
	f := newFake(time.Date(2026, 12, 2, 15, 0, 0, 0, time.Local))
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{}, 10)
	done := make(chan struct{})
	go func() {
		defer close(done)
		DailyAt(ctx, f, 12, func(time.Time) bool { return true }, func(context.Context) { ran <- struct{}{} })
	}()

	recv(t, ran) // catch-up at start, no clock advance
	if d := recv(t, f.reg); d != 21*time.Hour {
		t.Fatalf("first wait = %v, want 21h", d)
	}
	f.Advance(21 * time.Hour)
	recv(t, ran)
	if d := recv(t, f.reg); d != 24*time.Hour {
		t.Fatalf("second wait = %v, want 24h", d)
	}
	cancel()
	recv(t, done)
}

func TestDailyAtNotDueWaitsForHour(t *testing.T) {
	f := newFake(time.Date(2026, 12, 2, 9, 0, 0, 0, time.Local))
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{}, 10)
	done := make(chan struct{})
	go func() {
		defer close(done)
		DailyAt(ctx, f, 12, func(time.Time) bool { return false }, func(context.Context) { ran <- struct{}{} })
	}()
	if d := recv(t, f.reg); d != 3*time.Hour {
		t.Fatalf("wait = %v, want 3h", d)
	}
	select {
	case <-ran:
		t.Fatal("ran at start although not due")
	default:
	}
	f.Advance(3 * time.Hour)
	recv(t, ran)
	cancel()
	recv(t, done)
}
