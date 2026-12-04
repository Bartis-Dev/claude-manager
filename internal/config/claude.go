package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// FindClaude returns the claude executable: the configured one, else PATH,
// else the usual install folders (a service manager's PATH is often minimal).
// On Windows the configured path always exists, see load.
func FindClaude(configured, home string) (string, error) {
	if configured != "" {
		return configured, nil
	}
	if p, err := exec.LookPath("claude"); err == nil {
		return p, nil
	}
	for _, p := range []string{
		filepath.Join(home, ".local", "bin", "claude"),
		filepath.Join(home, ".claude", "local", "claude"),
		"/opt/homebrew/bin/claude",
		"/usr/local/bin/claude",
	} {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("claude not found on PATH or in the usual folders; install Claude Code or set CM_CLAUDE")
}
