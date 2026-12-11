//go:build windows

package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Bartis-Dev/claude-manager/internal/config"
	"github.com/Bartis-Dev/claude-manager/internal/server"
)

func schtasks(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "schtasks", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("schtasks %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		// A running exe cannot be replaced, but it can be renamed; Finish then ends it.
		aside := dst + ".install-old"
		os.Remove(aside)
		if os.Rename(dst, aside) != nil || os.Rename(tmp, dst) != nil {
			os.Remove(tmp)
			return err
		}
	}
	return nil
}

// Install copies self to its permanent place, registers the task and starts Finish
// detached: Finish ends the server this process may be a child of.
func Install(ctx context.Context, self string) error {
	// The task runs with highest privileges, which schtasks only registers from an elevated process.
	if !windows.GetCurrentProcessToken().IsElevated() {
		return errors.New("install needs an elevated shell (Run as administrator): the task starts Claude Code as admin")
	}
	local := os.Getenv("LOCALAPPDATA")
	if local == "" {
		return errors.New("LOCALAPPDATA is not set")
	}
	dst := filepath.Join(local, "Programs", "claude-manager", "claude-manager.exe")
	if !strings.EqualFold(filepath.Clean(self), dst) {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("create install dir: %w", err)
		}
		if err := copyFile(self, dst); err != nil {
			return fmt.Errorf("copy executable (is claude-manager running from the install path? use \"claude-manager update\" instead): %w", err)
		}
	}
	u, err := user.Current()
	if err != nil {
		return fmt.Errorf("current user: %w", err)
	}
	// Finish ends the server this chat runs under, so the scheduler starts it outside our process tree.
	if err := registerTask(ctx, taskName, TaskXML(dst, u.Username, time.Now().Add(2*time.Minute))); err != nil {
		return err
	}
	if err := registerTask(ctx, finishTaskName, FinishTaskXML(dst, u.Username)); err != nil {
		return err
	}
	if err := schtasks(ctx, "/Run", "/TN", finishTaskName); err != nil {
		return err
	}
	fmt.Println("Installed. The switch-over runs now and ends this chat; open a new one.")
	return nil
}

func registerTask(ctx context.Context, name, xml string) error {
	f, err := os.CreateTemp("", "claude-manager-task-*.xml")
	if err != nil {
		return fmt.Errorf("create task file: %w", err)
	}
	defer os.Remove(f.Name())
	_, err = f.Write(utf16le(xml))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("write task file: %w", err)
	}
	return schtasks(ctx, "/Create", "/TN", name, "/XML", f.Name(), "/F")
}

// Finish is the second half of Install, run by the install-finish task.
func Finish(ctx context.Context) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("home dir: %w", err)
	}
	cfg, err := config.Load(os.Getenv, home)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.LogDir, 0o755); err != nil {
		return fmt.Errorf("create log dir: %w", err)
	}
	lf, err := os.OpenFile(filepath.Join(cfg.LogDir, "manager-"+time.Now().Format("2006-01-02")+".log"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open log: %w", err)
	}
	defer lf.Close()
	return finish(ctx, deps{
		schtasks: schtasks,
		self:     os.Getpid(),
		list:     server.ListProcs,
		kill: func(pid int) error {
			p, err := os.FindProcess(pid)
			if err != nil {
				return err
			}
			return p.Kill()
		},
	}, slog.New(slog.NewTextHandler(lf, nil)))
}

// Uninstall ends and deletes the task. The exe and the data folders stay: the
// exe may be the running process that calls this.
func Uninstall(ctx context.Context) error {
	if err := schtasks(ctx, "/End", "/TN", taskName); err != nil {
		fmt.Fprintln(os.Stderr, "warning:", err) // not running
	}
	if err := schtasks(ctx, "/Delete", "/TN", taskName, "/F"); err != nil {
		return err
	}
	fmt.Println("Uninstalled the scheduled task. Delete %LOCALAPPDATA%\\Programs\\claude-manager yourself; config, state and logs were left in place.")
	return nil
}
