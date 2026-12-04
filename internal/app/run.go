// Package app wires the resident process: server supervision, scheduled jobs,
// the control endpoint and self-update.
package app

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Bartis-Dev/claude-manager/internal/config"
	"github.com/Bartis-Dev/claude-manager/internal/control"
	"github.com/Bartis-Dev/claude-manager/internal/sched"
	"github.com/Bartis-Dev/claude-manager/internal/server"
	"github.com/Bartis-Dev/claude-manager/internal/update"
)

// Deps holds every external effect so tests can fake them. Zero durations get
// production defaults.
type Deps struct {
	Exe     string
	Now     func() time.Time
	Clock   sched.Clock
	Starter server.Starter

	OnStart    func(exe, stateDir string, now time.Time) (bool, error)
	Live       func(stateDir string) bool
	Serve      func(ctx context.Context, stateDir string, h control.Handlers) error
	EndStray   func() error
	Pending    func(stateDir string) bool
	Confirm    func(stateDir, exe string)
	Skipped    func(stateDir string) []string
	ExportDue  func(now time.Time) bool
	ExportHour int // local hour of the daily export

	UpdateClaude func(ctx context.Context) (before, after string, err error)
	Mirror       func(ctx context.Context, now time.Time) (int, error)
	Export       func(ctx context.Context, now time.Time) (string, error)
	Latest       func(ctx context.Context) (update.Release, error)
	Apply        func(ctx context.Context, from string, r update.Release) error

	Exit func(code int) // forced exit when a shutdown hangs, default os.Exit

	RestartDelay   time.Duration // between server restarts, default 10s
	ConfirmTimeout time.Duration // a pending update must confirm within this, default 90s
	ConfirmPoll    time.Duration // default 500ms
	StableFor      time.Duration // the server must have run this long before confirming, default 60s
	ExitGrace      time.Duration // after a failed confirm, forced exit if shutdown hangs, default 30s
}

const (
	updateTimeout = 15 * time.Minute // one check/apply, incl. the bws token lookup
	mirrorTimeout = 4 * time.Hour    // the old task's ExecutionTimeLimit
)

type jobResult struct {
	At  time.Time `json:"at"`
	RC  *int      `json:"rc,omitempty"`
	Err string    `json:"err,omitempty"`
}

// Run returns the process exit code: 0 on a normal stop, update.ExitRestart
// when the scheduler's repeating trigger should start a different build.
func Run(ctx context.Context, cfg config.Config, version string, d Deps) int {
	if d.RestartDelay == 0 {
		d.RestartDelay = 10 * time.Second
	}
	if d.ConfirmTimeout == 0 {
		d.ConfirmTimeout = 90 * time.Second
	}
	if d.StableFor == 0 {
		d.StableFor = 60 * time.Second
	}
	if d.ExitGrace == 0 {
		d.ExitGrace = 30 * time.Second
	}
	if d.Exit == nil {
		d.Exit = os.Exit
	}
	if d.ConfirmPoll == 0 {
		d.ConfirmPoll = 500 * time.Millisecond
	}
	// Known edge: a manual `run` while a fresh update is unconfirmed bumps the
	// start counter here, before the Live check below.
	if rollback, err := d.OnStart(d.Exe, cfg.StateDir, d.Now()); err != nil {
		slog.Error("update start check", "err", err)
	} else if rollback {
		slog.Warn("update did not confirm, rolled back")
		return update.ExitRestart
	}
	if d.Live(cfg.StateDir) {
		slog.Info("already running")
		return 0
	}
	if err := d.EndStray(); err != nil {
		slog.Error("end stray servers", "err", err)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var exitTimer atomic.Pointer[time.Timer] // stopped if Run does return in time
	defer func() {
		if t := exitTimer.Load(); t != nil {
			t.Stop()
		}
	}()
	var (
		wg        sync.WaitGroup
		code      atomic.Int32
		running   atomic.Pointer[upSince] // nil while no server process is alive
		startedAt atomic.Value            // time.Time
		mu        sync.Mutex              // guards lastMir and lastExp
		lastMir   *jobResult
		lastExp   *jobResult
		updMu     sync.Mutex // one update check/apply at a time
	)
	exit := func(c int) { code.CompareAndSwap(0, int32(c)); cancel() }
	spawn := func(f func()) {
		wg.Add(1)
		go func() { defer wg.Done(); f() }()
	}
	restartCh := make(chan struct{}, 1)

	checkUpdate := func(ctx context.Context, apply bool) (any, error) {
		if d.Latest == nil {
			return nil, errors.New("updates are disabled in the config")
		}
		updMu.Lock()
		defer updMu.Unlock()
		ctx, cancel := context.WithTimeout(ctx, updateTimeout)
		defer cancel()
		r, err := d.Latest(ctx)
		if err != nil {
			slog.Error("update check", "err", err)
			return nil, err
		}
		cur, _ := update.TagTime(version)
		newer := update.Newer(version, cur, r, d.Skipped(cfg.StateDir))
		if apply && newer {
			if err := d.Apply(ctx, version, r); err != nil {
				slog.Error("update apply", "tag", r.Tag, "err", err)
			} else {
				slog.Info("update applied, restarting", "from", version, "to", r.Tag)
				exit(update.ExitRestart)
			}
		}
		return map[string]any{"current": version, "latest": r.Tag, "newer": newer}, nil
	}

	h := control.Handlers{
		Status: func() any {
			mu.Lock()
			defer mu.Unlock()
			var at any
			if t, ok := startedAt.Load().(time.Time); ok && running.Load() != nil {
				at = t
			}
			return map[string]any{
				"version": version, "server_started_at": at,
				"mirror": lastMir, "export": lastExp, "update_pending": d.Pending(cfg.StateDir),
			}
		},
		Restart: func() {
			select {
			case restartCh <- struct{}{}:
			default:
			}
		},
		Update: func(checkOnly bool) (any, error) { return checkUpdate(ctx, !checkOnly) },
	}

	spawn(func() {
		if err := d.Serve(ctx, cfg.StateDir, h); err != nil {
			slog.Error("control endpoint", "err", err)
			exit(1)
		}
	})
	spawn(func() {
		st := &markStarted{Starter: d.Starter, running: &running, startedAt: &startedAt, now: d.Now}
		server.Supervise(ctx, st, d.RestartDelay, restartCh, func(ctx context.Context) error {
			before, after, err := d.UpdateClaude(ctx)
			slog.Info("claude update", "before", before, "after", after)
			return err
		})
	})
	if d.Mirror != nil {
		spawn(func() {
			sched.Every(ctx, d.Clock, 15*time.Minute, func(ctx context.Context) {
				now := d.Now()
				ctx, cancel := context.WithTimeout(ctx, mirrorTimeout)
				defer cancel()
				rc, err := d.Mirror(ctx, now)
				res := &jobResult{At: now, RC: &rc}
				if err != nil {
					res.Err = err.Error()
					slog.Error("mirror", "rc", rc, "err", err)
				}
				mu.Lock()
				lastMir = res
				mu.Unlock()
			})
		})
	}
	if d.Export != nil {
		spawn(func() {
			sched.DailyAt(ctx, d.Clock, d.ExportHour, d.ExportDue, func(ctx context.Context) {
				now := d.Now()
				line, err := d.Export(ctx, now)
				res := &jobResult{At: now}
				if err != nil {
					res.Err = err.Error()
					slog.Error("export", "err", err)
				} else {
					slog.Info("export", "line", line)
				}
				mu.Lock()
				lastExp = res
				mu.Unlock()
			})
		})
	}
	if d.Latest != nil {
		spawn(func() {
			sched.Every(ctx, d.Clock, time.Hour, func(ctx context.Context) { checkUpdate(ctx, true) })
		})
	}
	spawn(func() {
		pending := d.Pending(cfg.StateDir)
		deadline := time.NewTimer(d.ConfirmTimeout)
		defer deadline.Stop()
		tick := time.NewTicker(d.ConfirmPoll)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-deadline.C:
				if pending {
					slog.Error("new build not confirmed in time, exiting for rollback", "timeout", d.ConfirmTimeout)
					exit(update.ExitRestart)
					// A hung job can keep wg.Wait from returning; the scheduler only
					// restarts us once the process is gone.
					exitTimer.Store(time.AfterFunc(d.ExitGrace, func() { d.Exit(update.ExitRestart) }))
					return
				}
			case <-tick.C:
				if up := running.Load(); up != nil && time.Since(up.at) >= d.StableFor && d.Live(cfg.StateDir) {
					if pending { // without a marker there is nothing to confirm; a racing Apply's fresh marker must survive
						updMu.Lock()
						if ctx.Err() == nil { // exit(75) after an Apply cancels ctx
							d.Confirm(cfg.StateDir, d.Exe)
						}
						updMu.Unlock()
					}
					slog.Info("running", "version", version)
					return
				}
			}
		}
	})

	<-ctx.Done()
	wg.Wait()
	return int(code.Load())
}

// upSince marks one live server process.
type upSince struct{ at time.Time }

// markStarted records when the supervised server came up and tracks that it is
// still alive, so a crash-looping build is not confirmed.
type markStarted struct {
	server.Starter
	running   *atomic.Pointer[upSince]
	startedAt *atomic.Value
	now       func() time.Time
}

func (m *markStarted) Start(ctx context.Context) (server.Proc, error) {
	p, err := m.Starter.Start(ctx)
	if err != nil {
		return p, err
	}
	m.startedAt.Store(m.now())
	up := &upSince{time.Now()}
	m.running.Store(up)
	return &trackedProc{Proc: p, running: m.running, up: up}, nil
}

type trackedProc struct {
	server.Proc
	running *atomic.Pointer[upSince]
	up      *upSince
}

func (p *trackedProc) Wait() error {
	err := p.Proc.Wait()
	p.running.CompareAndSwap(p.up, nil) // a newer process may already have replaced it
	return err
}
