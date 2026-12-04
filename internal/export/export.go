// Package export is the daily dump of a "brain" service: GET <url>/export with a bearer key.
package export

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Bartis-Dev/claude-manager/internal/config"
	"github.com/Bartis-Dev/claude-manager/internal/secrets"
)

// Fetch never follows redirects: the Bearer key must not leave the brain host.
func Fetch(ctx context.Context, base, key, userAgent string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/export", nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", userAgent)
	client := &http.Client{
		Timeout:       60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch export: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch export: status %d", resp.StatusCode)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read export: %w", err)
	}
	return b, nil
}

func weekday(t time.Time) string { return strings.ToLower(t.Weekday().String()[:3]) }

func tables(dump []byte) (map[string][]json.RawMessage, error) {
	var d struct {
		Tables map[string][]json.RawMessage `json:"tables"`
	}
	if err := json.Unmarshal(dump, &d); err != nil {
		return nil, fmt.Errorf("parse dump: %w", err)
	}
	return d.Tables, nil
}

// Write refuses a dump without notes so an empty answer never replaces a good file.
func Write(dump []byte, folder string, day time.Time) (string, error) {
	t, err := tables(dump)
	if err != nil {
		return "", err
	}
	if len(t["notes"]) == 0 {
		return "", errors.New("dump has no notes, keeping the previous file")
	}
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return "", fmt.Errorf("create folder: %w", err)
	}
	path := filepath.Join(folder, "brain-"+weekday(day)+".json")
	if err := os.WriteFile(path+".tmp", dump, 0o644); err != nil {
		return "", fmt.Errorf("write dump: %w", err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return "", fmt.Errorf("replace dump: %w", err)
	}
	return path, nil
}

// Due: today's weekday file is missing or older than local midnight.
func Due(folder string, now time.Time) bool {
	fi, err := os.Stat(filepath.Join(folder, "brain-"+weekday(now)+".json"))
	if err != nil {
		return true
	}
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	return fi.ModTime().Before(midnight)
}

func summary(dump []byte) (string, error) {
	t, err := tables(dump)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(t))
	for n := range t {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = fmt.Sprintf("%s=%d", n, len(t[n]))
	}
	return strings.Join(parts, " "), nil
}

// Run fetches, writes and logs one dump; the returned line holds counts only.
func Run(ctx context.Context, cfg config.Config, run secrets.Runner, now time.Time) (string, error) {
	if cfg.Export == nil {
		return "", errors.New("export is not configured")
	}
	ex := cfg.Export
	s, err := secrets.List(ctx, run, cfg.BWSTokenFile, cfg.BWSServer, cfg.BWSProject)
	if err != nil {
		return "", err
	}
	key := s[ex.KeySecret]
	if key == "" {
		return "", errors.New("secret " + ex.KeySecret + " is missing or empty")
	}
	dump, err := Fetch(ctx, ex.URL, key, ex.UserAgent)
	if err != nil {
		return "", err
	}
	path, err := Write(dump, ex.Dir, now)
	if err != nil {
		return "", err
	}
	sum, err := summary(dump)
	if err != nil {
		return "", err
	}
	line := fmt.Sprintf("%s %s %s", now.Format("2006-01-02T15:04:05"), filepath.Base(path), sum)
	if err := os.MkdirAll(cfg.LogDir, 0o755); err != nil {
		return line, fmt.Errorf("create log dir: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(cfg.LogDir, "brain-export.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return line, fmt.Errorf("open log: %w", err)
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		return line, fmt.Errorf("write log: %w", err)
	}
	return line, nil
}
