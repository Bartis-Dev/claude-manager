package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Bartis-Dev/claude-manager/internal/app"
	"github.com/Bartis-Dev/claude-manager/internal/config"
	"github.com/Bartis-Dev/claude-manager/internal/control"
	"github.com/Bartis-Dev/claude-manager/internal/export"
	"github.com/Bartis-Dev/claude-manager/internal/install"
	"github.com/Bartis-Dev/claude-manager/internal/mirror"
	"github.com/Bartis-Dev/claude-manager/internal/secrets"
	"github.com/Bartis-Dev/claude-manager/internal/update"
)

var version = "dev"

const usage = "usage: claude-manager run|status|restart|update|mirror|export|install|uninstall|version"

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	switch cmd := os.Args[1]; cmd {
	case "version":
		fmt.Println(version)
	case "mirror":
		os.Exit(runMirror(os.Args[2:]))
	case "export":
		os.Exit(runExport())
	case "status", "restart":
		if len(os.Args) > 2 {
			fmt.Fprintln(os.Stderr, usage)
			os.Exit(2)
		}
		if cmd == "status" {
			os.Exit(runControl("GET", "/status", ""))
		}
		os.Exit(runControl("POST", "/restart", "restart requested"))
	case "update":
		switch {
		case len(os.Args) == 2:
			os.Exit(runControl("POST", "/update", "update requested"))
		case len(os.Args) == 3 && os.Args[2] == "--check":
			os.Exit(runControl("POST", "/update?check=1", ""))
		}
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	case "install":
		os.Exit(runInstall(os.Args[2:]))
	case "uninstall":
		if len(os.Args) > 2 {
			fmt.Fprintln(os.Stderr, usage)
			os.Exit(2)
		}
		if err := install.Uninstall(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "run":
		if len(os.Args) > 2 {
			fmt.Fprintln(os.Stderr, usage)
			os.Exit(2)
		}
		os.Exit(runResident())
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
}

// loadConfig reads the config of the running system and reports problems on stderr.
func loadConfig() (config.Config, bool) {
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return config.Config{}, false
	}
	cfg, err := config.Load(os.Getenv, home)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return config.Config{}, false
	}
	return cfg, true
}

// runControl asks the resident process; ok is printed instead of the body when set.
func runControl(method, path, ok string) int {
	cfg, loaded := loadConfig()
	if !loaded {
		return 1
	}
	if !control.Live(cfg.StateDir) {
		fmt.Fprintln(os.Stderr, "claude-manager is not running")
		return 1
	}
	code, body, err := control.Call(cfg.StateDir, method, path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if code < 200 || code > 299 {
		fmt.Fprintf(os.Stderr, "%s", body)
		return 1
	}
	if ok != "" {
		fmt.Println(ok)
	} else {
		fmt.Printf("%s", body)
	}
	return 0
}

func runMirror(args []string) int {
	fs := flag.NewFlagSet("mirror", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "list what would change, transfer nothing")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, ok := loadConfig()
	if !ok {
		return 1
	}
	if cfg.Mirror == nil {
		slog.Error("mirror is not enabled, see the README section on optional features")
		return 1
	}
	bws, err := secrets.FindExe("bws", "bws.exe")
	if err != nil {
		slog.Error("mirror", "err", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	rc, err := mirror.Run(ctx, cfg, secrets.ExecRunner(bws), mirror.Options{DryRun: *dry})
	if err != nil {
		slog.Error("mirror", "err", err)
		if rc == 0 {
			rc = 1
		}
	}
	return rc
}

func runExport() int {
	cfg, ok := loadConfig()
	if !ok {
		return 1
	}
	if cfg.Export == nil {
		slog.Error("export is not enabled, see the README section on optional features")
		return 1
	}
	bws, err := secrets.FindExe("bws", "bws.exe")
	if err != nil {
		slog.Error("export", "err", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	line, err := export.Run(ctx, cfg, secrets.ExecRunner(bws), time.Now())
	if err != nil {
		slog.Error("export", "err", err)
		return 1
	}
	fmt.Println(line)
	return 0
}

func runInstall(args []string) int {
	var err error
	switch {
	case len(args) == 0:
		var self string
		if self, err = os.Executable(); err == nil {
			err = install.Install(context.Background(), self)
		}
	case len(args) == 1 && args[0] == "--finish":
		err = install.Finish(context.Background())
	default:
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// configFailed is the exit code of run when the config cannot be loaded. A fresh
// update that rejects a config the previous build accepted never reaches
// app.Run's OnStart, so it is rolled back here or it would fail forever.
func configFailed(exe string, getenv func(string) string, home string) int {
	rolled, err := update.RollBack(exe, config.StateDir(getenv, home))
	if err != nil {
		fmt.Fprintln(os.Stderr, "update rollback:", err)
	}
	if rolled {
		fmt.Fprintln(os.Stderr, "update cannot load the config, rolled back")
		return update.ExitRestart
	}
	return 1
}

func runResident() int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cfg, ok := loadConfig()
	if !ok {
		home, _ := os.UserHomeDir()
		return configFailed(exe, os.Getenv, home)
	}
	if c, err := app.SetupLogs(cfg.LogDir, time.Now()); err != nil {
		slog.Error("log setup", "err", err) // keep running with stderr only
	} else {
		defer c.Close()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return app.Run(ctx, cfg, version, app.RealDeps(cfg, exe))
}
