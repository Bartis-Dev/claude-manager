// Package server supervises the Remote Control server and keeps Claude Code current.
package server

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/Bartis-Dev/claude-manager/internal/secrets"
)

type Proc interface {
	Wait() error
	Kill() error
}

type Starter interface {
	Start(ctx context.Context) (Proc, error)
}

// ClaudeStarter starts the real claude executable (on Windows not the npm shim, see docs/gotchas.md).
type ClaudeStarter struct{ Exe, Projects, LogDir string }

// scanTimeout bounds the process listing; a hung WMI or ps must not block startup.
const scanTimeout = 30 * time.Second

// --chrome: Remote Control leaves Claude in Chrome off for spawned sessions by default.
var serverArgs = []string{"remote-control", "--spawn", "same-dir", "--chrome", "--name", "manager"}

// IsServerCmd reports whether cmdline is a Remote Control server started with
// one of the given --name values. Win32_Process has no working directory, so
// the command line is all there is to match.
func IsServerCmd(cmdline string, names ...string) bool {
	f := strings.Fields(cmdline)
	rc, name := false, false
	for i, a := range f {
		switch {
		case a == "remote-control":
			rc = true
		case strings.HasPrefix(a, "--name="):
			name = name || slices.Contains(names, strings.TrimPrefix(a, "--name="))
		case a == "--name" && i+1 < len(f):
			name = name || slices.Contains(names, f[i+1])
		}
	}
	return rc && name
}

// Supervise keeps one server alive until ctx ends. A value on restart kills it,
// runs onRestart (may be nil; its error is only logged) and starts again at once.
func Supervise(ctx context.Context, s Starter, restartDelay time.Duration, restart <-chan struct{}, onRestart func(context.Context) error) {
	for {
		p, err := s.Start(ctx)
		if err != nil {
			slog.Error("server start failed", "err", err)
			if !sleep(ctx, restartDelay) {
				return
			}
			continue
		}
		slog.Info("server started")
		exited := make(chan error, 1)
		go func() { exited <- p.Wait() }()
		select {
		case err := <-exited:
			slog.Warn("server exited", "err", err)
			if !sleep(ctx, restartDelay) {
				return
			}
		case <-restart:
			slog.Info("server restart requested")
			stop(p, exited) // on failure the old server may linger; we still go on to the update and restart
			if onRestart != nil {
				if err := onRestart(ctx); err != nil {
					slog.Error("update before restart failed", "err", err)
				}
			}
			if ctx.Err() != nil {
				return
			}
		case <-ctx.Done():
			stop(p, exited)
			return
		}
	}
}

var killTimeout = 30 * time.Second

// stop kills p and waits a bounded time for it to exit.
func stop(p Proc, exited <-chan error) {
	if err := p.Kill(); err != nil {
		slog.Error("server kill failed", "err", err)
	}
	select {
	case <-exited:
	case <-time.After(killTimeout):
		slog.Error("server did not exit after kill", "timeout", killTimeout)
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// UpdateClaude runs `claude update` and returns the versions before and after.
// run is bound to the claude shim on PATH.
func UpdateClaude(ctx context.Context, run secrets.Runner) (before, after string, err error) {
	ver := func() (string, error) {
		out, err := run(ctx, nil, "--version")
		return strings.TrimSpace(string(out)), err
	}
	if before, err = ver(); err != nil {
		return "", "", fmt.Errorf("claude --version: %w", err)
	}
	if _, err = run(ctx, nil, "update"); err != nil {
		return before, before, fmt.Errorf("claude update: %w", err)
	}
	if after, err = ver(); err != nil {
		return before, "", fmt.Errorf("claude --version: %w", err)
	}
	return before, after, nil
}

type ProcInfo struct {
	PID     int
	Cmdline string
}

func strayPIDs(list []ProcInfo) []int {
	var pids []int
	for _, p := range list {
		if IsServerCmd(p.Cmdline, "manager") {
			pids = append(pids, p.PID)
		}
	}
	return pids
}

// EndStrayServers kills manager servers not started by us.
func EndStrayServers() error {
	list, err := ListProcs("claude.exe")
	if err != nil {
		return err
	}
	for _, pid := range strayPIDs(list) {
		_ = killPID(pid)
	}
	return nil
}
