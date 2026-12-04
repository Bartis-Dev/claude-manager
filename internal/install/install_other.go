//go:build !windows

package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"runtime"
)

func realEnv(self string) (unixEnv, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return unixEnv{}, fmt.Errorf("home dir: %w", err)
	}
	u, err := user.Current()
	if err != nil {
		return unixEnv{}, fmt.Errorf("current user: %w", err)
	}
	return unixEnv{
		Home: home, User: u.Username, Self: self, Getenv: os.Getenv, UID: os.Getuid(), Out: os.Stdout,
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).CombinedOutput()
		},
	}, nil
}

// Install copies self to a per-user folder and registers it with the service manager.
func Install(ctx context.Context, self string) error {
	e, err := realEnv(self)
	if err != nil {
		return err
	}
	switch runtime.GOOS {
	case "linux":
		return installLinux(ctx, e)
	case "darwin":
		return installDarwin(ctx, e)
	}
	return fmt.Errorf("install is not supported on %s", runtime.GOOS)
}

// Uninstall removes what Install created; config, state and logs stay.
func Uninstall(ctx context.Context) error {
	e, err := realEnv("")
	if err != nil {
		return err
	}
	switch runtime.GOOS {
	case "linux":
		return uninstallLinux(ctx, e)
	case "darwin":
		return uninstallDarwin(ctx, e)
	}
	return fmt.Errorf("uninstall is not supported on %s", runtime.GOOS)
}

func Finish(ctx context.Context) error { return errors.New("install --finish is Windows-only") }
