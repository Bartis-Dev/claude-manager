package app

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Bartis-Dev/claude-manager/internal/config"
	"github.com/Bartis-Dev/claude-manager/internal/control"
	"github.com/Bartis-Dev/claude-manager/internal/server"
	"github.com/Bartis-Dev/claude-manager/internal/update"
)

type fakeProc struct{ done chan struct{} }

func (p fakeProc) Wait() error { <-p.done; return nil }
func (p fakeProc) Kill() error { close(p.done); return nil }

type fakeStarter struct{ starts atomic.Int32 }

func (s *fakeStarter) Start(context.Context) (server.Proc, error) {
	s.starts.Add(1)
	return fakeProc{make(chan struct{})}, nil
}

// idleClock never fires, so scheduled jobs stay quiet.
type idleClock struct{}

func (idleClock) Now() time.Time                       { return time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC) }
func (idleClock) After(time.Duration) <-chan time.Time { return nil }

type harness struct {
	d         Deps
	starter   *fakeStarter
	confirmed atomic.Int32
	live      atomic.Bool // what control.Live answers
}

func newHarness() *harness {
	h := &harness{starter: &fakeStarter{}}
	h.d = Deps{
		Exe: "exe", Now: idleClock{}.Now, Clock: idleClock{}, Starter: h.starter,
		OnStart: func(string, string, time.Time) (bool, error) { return false, nil },
		Live:    func(string) bool { return h.live.Load() },
		Serve: func(ctx context.Context, _ string, _ control.Handlers) error {
			h.live.Store(true)
			<-ctx.Done()
			return nil
		},
		EndStray: func() error { return nil },
		Pending:  func(string) bool { return false },
		Confirm:  func(string, string) { h.confirmed.Add(1) },
		Skipped:  func(string) []string { return nil },

		ExportDue:    func(time.Time) bool { return false },
		ExportHour:   12,
		UpdateClaude: func(context.Context) (string, string, error) { return "1", "1", nil },
		Mirror:       func(context.Context, time.Time) (int, error) { return 0, nil },
		Export:       func(context.Context, time.Time) (string, error) { return "", nil },
		Latest:       func(context.Context) (update.Release, error) { return update.Release{}, errors.New("unused") },
		Apply:        func(context.Context, string, update.Release) error { return nil },

		RestartDelay: time.Millisecond, ConfirmTimeout: 100 * time.Millisecond, ConfirmPoll: time.Millisecond,
		StableFor: 5 * time.Millisecond, Exit: func(int) {},
	}
	return h
}

func runAsync(ctx context.Context, d Deps) <-chan int {
	out := make(chan int, 1)
	go func() { out <- Run(ctx, config.Config{StateDir: "state", Projects: "p"}, "v2026.12.01-aaa", d) }()
	return out
}

func wait(t *testing.T, ch <-chan int) int {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
		return -1
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestRunExitsWhenAlreadyLive(t *testing.T) {
	h := newHarness()
	h.live.Store(true)
	h.d.EndStray = func() error { t.Error("EndStray called"); return nil }
	if c := wait(t, runAsync(context.Background(), h.d)); c != 0 {
		t.Fatalf("code = %d", c)
	}
	if h.starter.starts.Load() != 0 {
		t.Fatal("starter called")
	}
}

func TestRunReturns75OnRollback(t *testing.T) {
	h := newHarness()
	h.d.OnStart = func(string, string, time.Time) (bool, error) { return true, nil }
	h.d.Live = func(string) bool { t.Error("Live called"); return false }
	if c := wait(t, runAsync(context.Background(), h.d)); c != update.ExitRestart {
		t.Fatalf("code = %d", c)
	}
}

func TestConfirmAfterLiveAndServerStarted(t *testing.T) {
	h := newHarness()
	h.d.Pending = func(string) bool { return true }
	h.d.ConfirmTimeout = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	out := runAsync(ctx, h.d)
	eventually(t, "confirm", func() bool { return h.confirmed.Load() == 1 })
	if h.starter.starts.Load() == 0 {
		t.Fatal("confirmed before the server started")
	}
	cancel()
	if c := wait(t, out); c != 0 {
		t.Fatalf("code = %d", c)
	}
}

func TestNoConfirmWithoutServer(t *testing.T) {
	h := newHarness()
	h.d.Starter = failingStarter{}
	ctx, cancel := context.WithCancel(context.Background())
	out := runAsync(ctx, h.d)
	time.Sleep(150 * time.Millisecond)
	if h.confirmed.Load() != 0 {
		t.Fatal("confirmed without a started server")
	}
	cancel()
	wait(t, out)
}

type failingStarter struct{}

func (failingStarter) Start(context.Context) (server.Proc, error) { return nil, errors.New("no") }

func TestHangGuardExitsWhenUnconfirmed(t *testing.T) {
	h := newHarness()
	h.d.Pending = func(string) bool { return true }
	h.d.Serve = func(ctx context.Context, _ string, _ control.Handlers) error { <-ctx.Done(); return nil } // never live
	if c := wait(t, runAsync(context.Background(), h.d)); c != update.ExitRestart {
		t.Fatalf("code = %d", c)
	}
	if h.confirmed.Load() != 0 {
		t.Fatal("confirmed")
	}
}

func TestNoHangGuardWithoutPending(t *testing.T) {
	h := newHarness()
	h.d.Serve = func(ctx context.Context, _ string, _ control.Handlers) error { <-ctx.Done(); return nil }
	ctx, cancel := context.WithCancel(context.Background())
	out := runAsync(ctx, h.d)
	select {
	case c := <-out:
		t.Fatalf("exited with %d", c)
	case <-time.After(250 * time.Millisecond):
	}
	cancel()
	if c := wait(t, out); c != 0 {
		t.Fatalf("code = %d", c)
	}
}

func TestApplySuccessStopsAndReturns75(t *testing.T) {
	h := newHarness()
	var handlers control.Handlers
	got := make(chan struct{})
	h.d.Serve = func(ctx context.Context, _ string, c control.Handlers) error {
		handlers = c
		h.live.Store(true)
		close(got)
		<-ctx.Done()
		return nil
	}
	h.d.Latest = func(context.Context) (update.Release, error) {
		return update.Release{Tag: "v2026.12.02-bbb", Published: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
			Assets: map[string]string{"claude-manager-windows-amd64.exe": "a", "claude-manager-linux-amd64": "a", "SHA256SUMS": "s"}}, nil
	}
	var applied atomic.Bool
	h.d.Apply = func(context.Context, string, update.Release) error { applied.Store(true); return nil }
	out := runAsync(context.Background(), h.d)
	<-got
	if _, err := handlers.Update(false); err != nil {
		t.Fatal(err)
	}
	if c := wait(t, out); c != update.ExitRestart || !applied.Load() {
		t.Fatalf("code = %d applied = %v", c, applied.Load())
	}
}

func TestApplyFailureKeepsRunning(t *testing.T) {
	h := newHarness()
	var handlers control.Handlers
	got := make(chan struct{})
	h.d.Serve = func(ctx context.Context, _ string, c control.Handlers) error {
		handlers = c
		close(got)
		<-ctx.Done()
		return nil
	}
	h.d.Latest = func(context.Context) (update.Release, error) {
		return update.Release{Tag: "v2026.12.02-bbb", Published: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
			Assets: map[string]string{"claude-manager-windows-amd64.exe": "a", "claude-manager-linux-amd64": "a", "SHA256SUMS": "s"}}, nil
	}
	h.d.Apply = func(context.Context, string, update.Release) error { return errors.New("boom") }
	ctx, cancel := context.WithCancel(context.Background())
	out := runAsync(ctx, h.d)
	<-got
	res, err := handlers.Update(false)
	if err != nil || res.(map[string]any)["newer"] != true {
		t.Fatalf("res = %v err = %v", res, err)
	}
	select {
	case c := <-out:
		t.Fatalf("exited with %d", c)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	if c := wait(t, out); c != 0 {
		t.Fatalf("code = %d", c)
	}
}

func TestRestartHandlerRestartsServer(t *testing.T) {
	h := newHarness()
	var handlers control.Handlers
	got := make(chan struct{})
	h.d.Serve = func(ctx context.Context, _ string, c control.Handlers) error {
		handlers = c
		close(got)
		<-ctx.Done()
		return nil
	}
	var updated atomic.Int32
	h.d.UpdateClaude = func(context.Context) (string, string, error) { updated.Add(1); return "1", "2", nil }
	ctx, cancel := context.WithCancel(context.Background())
	out := runAsync(ctx, h.d)
	<-got
	eventually(t, "first start", func() bool { return h.starter.starts.Load() == 1 })
	handlers.Restart()
	eventually(t, "second start", func() bool { return h.starter.starts.Load() == 2 })
	if updated.Load() != 1 {
		t.Fatalf("UpdateClaude calls = %d", updated.Load())
	}
	cancel()
	wait(t, out)
}

func TestLogsRetention(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.Local)
	names := []string{"manager-2026-10-01.log", "manager-2026-11-02.log", "manager-2026-11-01.log", "mirror.log", "remote-control.out.log", "manager-bad.log"}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	c, err := SetupLogs(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	for n, want := range map[string]bool{
		"manager-2026-10-01.log": false, "manager-2026-11-01.log": false, "manager-2026-11-02.log": true,
		"mirror.log": true, "remote-control.out.log": true, "manager-bad.log": true, "manager-2026-12-02.log": true,
	} {
		_, err := os.Stat(filepath.Join(dir, n))
		if (err == nil) != want {
			t.Errorf("%s exists = %v, want %v", n, err == nil, want)
		}
	}
}

type exitingProc struct{}

func (exitingProc) Wait() error { return nil }
func (exitingProc) Kill() error { return nil }

type crashStarter struct{}

func (crashStarter) Start(context.Context) (server.Proc, error) { return exitingProc{}, nil }

func TestNoConfirmWhenServerKeepsExiting(t *testing.T) {
	h := newHarness()
	h.d.Starter = crashStarter{}
	h.d.Pending = func(string) bool { return true }
	h.d.StableFor = 40 * time.Millisecond
	if c := wait(t, runAsync(context.Background(), h.d)); c != update.ExitRestart {
		t.Fatalf("code = %d", c)
	}
	if h.confirmed.Load() != 0 {
		t.Fatal("confirmed a crash-looping server")
	}
}

func TestConfirmDeadlineArmsForcedExit(t *testing.T) {
	h := newHarness()
	h.d.Pending = func(string) bool { return true }
	release := make(chan struct{})
	h.d.Serve = func(context.Context, string, control.Handlers) error { <-release; return nil } // ignores ctx: wg.Wait hangs
	exited := make(chan int, 1)
	h.d.Exit = func(c int) { exited <- c }
	h.d.ExitGrace = 20 * time.Millisecond
	out := runAsync(context.Background(), h.d)
	select {
	case c := <-exited:
		if c != update.ExitRestart {
			t.Fatalf("forced exit code = %d", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("forced exit not armed")
	}
	close(release)
	wait(t, out)
}

func TestLogsRetentionMirror(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.Local)
	for _, n := range []string{"mirror-2026-10-01.log", "mirror-2026-11-20.log", "mirror-runs.log", "brain-export.log", "mirror-xx.log"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o644)
	}
	pruneLogs(dir, now)
	for n, want := range map[string]bool{"mirror-2026-10-01.log": false, "mirror-2026-11-20.log": true, "mirror-runs.log": true, "brain-export.log": true, "mirror-xx.log": true} {
		if _, err := os.Stat(filepath.Join(dir, n)); (err == nil) != want {
			t.Errorf("%s exists = %v, want %v", n, err == nil, want)
		}
	}
}

// A fresh user has no mirror, export or update configured: only the server runs.
func TestRunWithoutOptionalJobs(t *testing.T) {
	h := newHarness()
	h.d.Mirror, h.d.Export, h.d.ExportDue, h.d.Latest, h.d.Apply = nil, nil, nil, nil, nil
	h.d.Pending = func(string) bool { return true }
	ctx, cancel := context.WithCancel(context.Background())
	out := runAsync(ctx, h.d)
	eventually(t, "confirm", func() bool { return h.confirmed.Load() == 1 })
	if h.starter.starts.Load() != 1 {
		t.Fatalf("starts = %d", h.starter.starts.Load())
	}
	cancel()
	if c := wait(t, out); c != 0 {
		t.Fatalf("code = %d", c)
	}
}

// Without a pending marker there is nothing to confirm; Confirm would delete a racing Apply's marker.
func TestNoConfirmWithoutPending(t *testing.T) {
	h := newHarness()
	h.d.ConfirmTimeout = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	out := runAsync(ctx, h.d)
	eventually(t, "server start", func() bool { return h.starter.starts.Load() > 0 })
	time.Sleep(100 * time.Millisecond)
	if h.confirmed.Load() != 0 {
		t.Fatal("confirmed without a pending update")
	}
	cancel()
	wait(t, out)
}

func TestStatusServerStartedOnlyWhileRunning(t *testing.T) {
	h := newHarness()
	var handlers control.Handlers
	got := make(chan struct{})
	h.d.Serve = func(ctx context.Context, _ string, c control.Handlers) error {
		handlers = c
		close(got)
		<-ctx.Done()
		return nil
	}
	var proc fakeProc
	h.d.Starter = starterFunc(func() (server.Proc, error) {
		if h.starter.starts.Add(1) > 1 {
			return nil, errors.New("down")
		}
		proc = fakeProc{make(chan struct{})}
		return proc, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	out := runAsync(ctx, h.d)
	<-got
	startedAt := func() any { return handlers.Status().(map[string]any)["server_started_at"] }
	eventually(t, "server_started_at set", func() bool { return startedAt() != nil })
	proc.Kill()
	eventually(t, "server_started_at cleared", func() bool { return startedAt() == nil })
	cancel()
	wait(t, out)
}

type starterFunc func() (server.Proc, error)

func (f starterFunc) Start(context.Context) (server.Proc, error) { return f() }
