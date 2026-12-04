package app

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const logKeepDays = 30

// SetupLogs makes slog write to <logDir>/manager-<date>.log and stderr, and
// deletes manager and mirror logs older than 30 days. The day file is fixed at process
// start (no rotation inside one process); updates restart the process often enough.
func SetupLogs(logDir string, now time.Time) (io.Closer, error) {
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	pruneLogs(logDir, now)
	f, err := os.OpenFile(filepath.Join(logDir, "manager-"+now.Format("2006-01-02")+".log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open log: %w", err)
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(io.MultiWriter(f, os.Stderr), nil)))
	return f, nil
}

// pruneLogs only touches files named manager-<YYYY-MM-DD>.log and mirror-<YYYY-MM-DD>.log.
func pruneLogs(logDir string, now time.Time) {
	entries, err := os.ReadDir(logDir)
	if err != nil {
		return
	}
	cutoff := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -logKeepDays)
	for _, e := range entries {
		name := e.Name()
		for _, prefix := range []string{"manager-", "mirror-"} {
			if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".log") {
				continue
			}
			day, err := time.Parse("2006-01-02", strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".log"))
			if err == nil && day.Before(cutoff) {
				os.Remove(filepath.Join(logDir, name))
			}
		}
	}
}
