package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/Bartis-Dev/claude-manager/internal/config"
	"github.com/Bartis-Dev/claude-manager/internal/control"
	"github.com/Bartis-Dev/claude-manager/internal/export"
	"github.com/Bartis-Dev/claude-manager/internal/mirror"
	"github.com/Bartis-Dev/claude-manager/internal/sched"
	"github.com/Bartis-Dev/claude-manager/internal/secrets"
	"github.com/Bartis-Dev/claude-manager/internal/server"
	"github.com/Bartis-Dev/claude-manager/internal/update"
)

const releaseAPI = "https://api.github.com"

// claudeStarter finds claude on every start, so installing it later heals a
// manager that began without it.
type claudeStarter struct {
	cfg  config.Config
	home string
}

func (s claudeStarter) Start(ctx context.Context) (server.Proc, error) {
	exe, err := config.FindClaude(s.cfg.ClaudeExe, s.home)
	if err != nil {
		return nil, err
	}
	return server.ClaudeStarter{Exe: exe, Projects: s.cfg.Projects, LogDir: s.cfg.LogDir}.Start(ctx)
}

// RealDeps wires the production implementations. Mirror, export and update are
// left nil when the config does not enable them. bws is looked up once; if it
// is missing the jobs that need it log and fail.
func RealDeps(cfg config.Config, exe string) Deps {
	home, _ := os.UserHomeDir() // an empty home only matters for the claude fallback folders
	var bws string
	bwsErr := errors.New("Bitwarden is not configured")
	if cfg.BWSTokenFile != "" {
		bws, bwsErr = secrets.FindExe("bws", "bws.exe")
	}
	var run secrets.Runner
	if bwsErr == nil {
		run = secrets.ExecRunner(bws)
	}
	needBws := func() error {
		if bwsErr != nil {
			return fmt.Errorf("bws unavailable: %w", bwsErr)
		}
		return nil
	}
	token := func(ctx context.Context) (string, error) {
		if cfg.UpdateToken != "" {
			return cfg.UpdateToken, nil
		}
		if cfg.UpdateTokenSecret == "" {
			return "", nil // public repo, anonymous
		}
		if err := needBws(); err != nil {
			return "", err
		}
		s, err := secrets.List(ctx, run, cfg.BWSTokenFile, cfg.BWSServer, cfg.BWSProject)
		if err != nil {
			return "", err
		}
		if s[cfg.UpdateTokenSecret] == "" {
			return "", errors.New("secret " + cfg.UpdateTokenSecret + " is missing or empty")
		}
		return s[cfg.UpdateTokenSecret], nil
	}
	d := Deps{
		Exe:     exe,
		Now:     time.Now,
		Clock:   sched.RealClock{},
		Starter: claudeStarter{cfg, home},

		OnStart:  update.OnStart,
		Live:     control.Live,
		Serve:    control.Serve,
		EndStray: server.EndStrayServers,
		Pending:  update.Pending,
		Confirm:  update.Confirm,
		Skipped:  update.Skipped,

		UpdateClaude: func(ctx context.Context) (string, string, error) {
			claude, err := exec.LookPath("claude") // on Windows the npm shim, see docs/gotchas.md
			if runtime.GOOS != "windows" {
				claude, err = config.FindClaude(cfg.ClaudeExe, home)
			}
			if err != nil {
				return "", "", fmt.Errorf("find claude: %w", err)
			}
			ctx, cancel := context.WithTimeout(ctx, 5*time.Minute) // a hung update must not keep Remote Control down
			defer cancel()
			return server.UpdateClaude(ctx, secrets.ExecRunner(claude))
		},
	}
	if cfg.Mirror != nil {
		d.Mirror = func(ctx context.Context, now time.Time) (int, error) {
			if err := needBws(); err != nil {
				return 1, err
			}
			return mirror.Run(ctx, cfg, run, mirror.Options{Today: now})
		}
	}
	if cfg.Export != nil {
		d.ExportDue = func(now time.Time) bool { return export.Due(cfg.Export.Dir, now) }
		d.ExportHour = cfg.Export.Hour
		d.Export = func(ctx context.Context, now time.Time) (string, error) {
			if err := needBws(); err != nil {
				return "", err
			}
			return export.Run(ctx, cfg, run, now)
		}
	}
	if cfg.Update {
		d.Latest = func(ctx context.Context) (update.Release, error) {
			t, err := token(ctx)
			if err != nil {
				return update.Release{}, err
			}
			return update.Latest(ctx, releaseAPI, cfg.UpdateRepo, t)
		}
		d.Apply = func(ctx context.Context, from string, r update.Release) error {
			t, err := token(ctx)
			if err != nil {
				return err
			}
			return update.Apply(ctx, exe, cfg.StateDir, from, r, update.Downloader(t))
		}
	}
	return d
}
