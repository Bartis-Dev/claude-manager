// Package secrets reads Bitwarden Secrets Manager values through the bws CLI.
package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Runner runs one fixed program. args exclude the program name; env entries
// are appended to os.Environ().
type Runner func(ctx context.Context, env []string, args ...string) ([]byte, error)

// ExecRunner runs exe. On failure the error carries only the exit status and
// the last stderr line, never stdout (which may hold secret values).
func ExecRunner(exe string) Runner {
	return func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, exe, args...)
		cmd.Env = append(os.Environ(), env...)
		cmd.WaitDelay = 10 * time.Second // after the deadline, do not wait on pipes a grandchild still holds
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return nil, fmt.Errorf("%s: %s", ee, lastLine(stderr.String()))
			}
			return nil, fmt.Errorf("run %s: %w", filepath.Base(exe), err)
		}
		return stdout.Bytes(), nil
	}
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// List returns all secrets of a Bitwarden project as key -> value.
func List(ctx context.Context, run Runner, tokenFile, serverURL, projectID string) (map[string]string, error) {
	raw, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read bws token: %w", err)
	}
	out, err := run(ctx, []string{"BWS_ACCESS_TOKEN=" + strings.TrimSpace(strings.TrimPrefix(string(raw), "\xef\xbb\xbf"))}, // Windows editors add a BOM
		"--server-url", serverURL, "--output", "json", "secret", "list", projectID)
	if err != nil {
		return nil, fmt.Errorf("bws secret list: %w", err)
	}
	var items []struct{ Key, Value string }
	if err := json.Unmarshal(out, &items); err != nil {
		// Not wrapping err: json errors can quote input, which holds values.
		return nil, errors.New("bws secret list: unparseable output")
	}
	m := make(map[string]string, len(items))
	for _, it := range items {
		m[it.Key] = it.Value
	}
	return m, nil
}

// FindExe looks name up on PATH, then searches the WinGet package folder for
// the file wingetFile (e.g. "bws.exe").
func FindExe(name, wingetFile string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	root := filepath.Join(os.Getenv("LOCALAPPDATA"), "Microsoft", "WinGet", "Packages")
	var found string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.EqualFold(d.Name(), wingetFile) {
			found = p
			return fs.SkipAll
		}
		return nil
	})
	if found == "" {
		return "", fmt.Errorf("%s not found on PATH or in WinGet packages", name)
	}
	return found, nil
}
