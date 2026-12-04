// Package update replaces the running executable with a verified GitHub
// Release and rolls back when the new build does not confirm itself.
package update

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ExitRestart is the exit code that marks "restart me" in the logs. The
// scheduler's repeating trigger does the actual restart.
const ExitRestart = 75

const (
	pendingFile   = "update-pending"
	skippedFile   = "skipped-tags"
	sumsAsset     = "SHA256SUMS"
	maxPendingAge = 3 * time.Minute
	maxStarts     = 2
	apiHost       = "api.github.com"
)

type Release struct {
	Tag       string
	Published time.Time
	Assets    map[string]string // name -> API asset URL
}

type pending struct {
	From   string    `json:"from"`
	To     string    `json:"to"`
	At     time.Time `json:"at"`
	Starts int       `json:"starts"`
}

// AssetName is the release asset for a platform, as built by release.yml.
func AssetName(goos, goarch string) string {
	n := "claude-manager-" + goos + "-" + goarch
	if goos == "windows" {
		n += ".exe"
	}
	return n
}

func assetName() string { return AssetName(runtime.GOOS, runtime.GOARCH) }

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func oldPath(exePath string) string {
	return filepath.Join(filepath.Dir(exePath), "claude-manager.old"+exeSuffix())
}

// TagTime parses v<YYYY.MM.DD>-<sha> to that date at 00:00 UTC.
func TagTime(tag string) (time.Time, bool) {
	date, _, ok := strings.Cut(strings.TrimPrefix(tag, "v"), "-")
	if !ok || !strings.HasPrefix(tag, "v") {
		return time.Time{}, false
	}
	t, err := time.Parse("2006.01.02", date)
	return t, err == nil
}

// Newer reports whether r should replace the running build. "dev" builds are
// never updated.
func Newer(current string, currentPublished time.Time, r Release, skipped []string) bool {
	if current == "dev" || r.Tag == "" || r.Tag == current {
		return false
	}
	for _, s := range skipped {
		if s == r.Tag {
			return false
		}
	}
	if r.Assets[assetName()] == "" || r.Assets[sumsAsset] == "" {
		return false
	}
	return r.Published.After(currentPublished)
}

// Latest fetches the latest release of repo; an empty token asks anonymously
// (public repo). Errors never include the response body or the token.
func Latest(ctx context.Context, api, repo, token string) (Release, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(api, "/")+"/repos/"+repo+"/releases/latest", nil)
	if err != nil {
		return Release{}, fmt.Errorf("build release request: %w", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Release{}, fmt.Errorf("fetch latest release: %w", scrub(err, token))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Release{}, fmt.Errorf("fetch latest release: status %d", resp.StatusCode)
	}
	var body struct {
		Tag       string    `json:"tag_name"`
		Published time.Time `json:"published_at"`
		Assets    []struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return Release{}, fmt.Errorf("decode latest release: %w", err)
	}
	r := Release{Tag: body.Tag, Published: body.Published, Assets: map[string]string{}}
	for _, a := range body.Assets {
		r.Assets[a.Name] = a.URL
	}
	return r, nil
}

// scrub drops err's text if it somehow contains the token.
func scrub(err error, token string) error {
	if token != "" && strings.Contains(err.Error(), token) {
		return errors.New("request failed (details withheld)")
	}
	return err
}

// Downloader returns a download func that fetches a GitHub API asset URL with
// the token. Redirects to the storage host are followed without the
// Authorization header.
func Downloader(token string) func(url string) ([]byte, error) {
	client := &http.Client{
		Timeout: 5 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			if req.URL.Hostname() != apiHost {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
	return func(rawURL string) ([]byte, error) {
		req, err := http.NewRequest(http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, fmt.Errorf("build download request: %w", scrub(err, token))
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Accept", "application/octet-stream")
		resp, err := client.Do(req)
		if err != nil {
			// url.Error carries the URL, which for storage hosts holds a signed query.
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
			return nil, fmt.Errorf("download asset: %w", scrub(err, token))
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("download asset: status %d", resp.StatusCode)
		}
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("read asset: %w", scrub(err, token))
		}
		return b, nil
	}
}

// expectedSum finds name in sha256sum-format text ("<hex>  name", one space
// or "*name" also accepted).
func expectedSum(sums []byte, name string) (string, bool) {
	sc := bufio.NewScanner(strings.NewReader(string(sums)))
	for sc.Scan() {
		sum, file, ok := strings.Cut(strings.TrimSpace(sc.Text()), " ")
		if ok && strings.TrimPrefix(strings.TrimSpace(file), "*") == name {
			return strings.ToLower(sum), true
		}
	}
	return "", false
}

// Apply verifies the release asset against SHA256SUMS and only then swaps the
// executable. from is the running tag. On any error before the swap nothing on
// disk has changed.
func Apply(ctx context.Context, exePath, stateDir, from string, r Release, download func(url string) ([]byte, error)) error {
	if r.Tag == "" {
		return errors.New("release has no tag")
	}
	name := assetName()
	binURL, sumsURL := r.Assets[name], r.Assets[sumsAsset]
	if binURL == "" || sumsURL == "" {
		return fmt.Errorf("release %s lacks %s or %s", r.Tag, name, sumsAsset)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Never delete the last known-good .old while an update is unconfirmed.
	if _, err := os.Stat(filepath.Join(stateDir, pendingFile)); err == nil {
		return fmt.Errorf("an update is still pending confirmation")
	}
	sums, err := download(sumsURL)
	if err != nil {
		return fmt.Errorf("download %s: %w", sumsAsset, err)
	}
	want, ok := expectedSum(sums, name)
	if !ok {
		return fmt.Errorf("%s has no entry for %s", sumsAsset, name)
	}
	bin, err := download(binURL)
	if err != nil {
		return fmt.Errorf("download %s: %w", name, err)
	}
	got := sha256.Sum256(bin)
	if hex.EncodeToString(got[:]) != want {
		return fmt.Errorf("checksum mismatch for %s: refusing to install %s", name, r.Tag)
	}

	newPath, old := exePath+".new", oldPath(exePath)
	if err := os.WriteFile(newPath, bin, 0o755); err != nil {
		os.Remove(newPath)
		return fmt.Errorf("write new executable: %w", err)
	}
	if err := os.Chmod(newPath, 0o755); err != nil && runtime.GOOS != "windows" {
		os.Remove(newPath)
		return fmt.Errorf("chmod new executable: %w", err)
	}
	// A build that cannot even start would never reach OnStart, so rollback could not help.
	if err := probe(ctx, newPath, r.Tag); err != nil {
		os.Remove(newPath)
		return fmt.Errorf("new executable failed its self-test: %w", err)
	}
	if _, err := os.Stat(newPath); err != nil { // e.g. quarantined by antivirus
		return fmt.Errorf("new executable vanished before install: %w", err)
	}
	// Marker first: a crash between swap and marker would leave an unwatched new build.
	if err := writePending(stateDir, pending{From: from, To: r.Tag, At: time.Now().UTC()}); err != nil {
		os.Remove(filepath.Join(stateDir, pendingFile)) // may be partial
		os.Remove(newPath)
		return fmt.Errorf("write %s: %w", pendingFile, err)
	}
	abort := func() {
		os.Remove(filepath.Join(stateDir, pendingFile))
		os.Remove(newPath)
	}
	// A running exe can be renamed on Windows but not deleted. No pending marker
	// existed on entry, so any old file is stale.
	_ = os.Remove(old)
	if err := rename(exePath, old); err != nil {
		abort()
		return fmt.Errorf("move running executable aside: %w", err)
	}
	if err := rename(newPath, exePath); err != nil {
		if rerr := rename(old, exePath); rerr != nil {
			return fmt.Errorf("install new executable: %v; restoring the old one also failed: %w", err, rerr)
		}
		abort()
		return fmt.Errorf("install new executable: %w", err)
	}
	return nil
}

// rename, probe and writeMarker are variables so tests can inject failures.
var (
	rename = os.Rename
	probe  = func(ctx context.Context, path, tag string) error {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, path, "version").Output()
		if err != nil {
			return fmt.Errorf("run version: %w", err)
		}
		return checkVersion(out, tag)
	}
	writeMarker = os.WriteFile
)

func checkVersion(out []byte, tag string) error {
	if strings.TrimSpace(string(out)) != tag {
		return fmt.Errorf("version output does not match %s", tag)
	}
	return nil
}

func writePending(stateDir string, p pending) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return writeMarker(filepath.Join(stateDir, pendingFile), raw, 0o600)
}

// OnStart is called first thing at startup. It counts the start of an
// unconfirmed update and rolls back when the update is too old or has already
// failed to confirm twice. On rollback the caller must exit; the watchdog then
// starts the restored executable.
func OnStart(exePath, stateDir string, now time.Time) (bool, error) {
	return onStart(exePath, stateDir, now, false)
}

// RollBack rolls a pending update back at once, for a build that fails before
// it could reach OnStart (for example on a config it cannot load). Without a
// pending update it does nothing.
func RollBack(exePath, stateDir string) (bool, error) {
	return onStart(exePath, stateDir, time.Now(), true)
}

func onStart(exePath, stateDir string, now time.Time, force bool) (bool, error) {
	path := filepath.Join(stateDir, pendingFile)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", pendingFile, err)
	}
	var p pending
	if err := json.Unmarshal(raw, &p); err != nil {
		// Unreadable marker: drop it rather than risk a loop.
		os.Remove(path)
		return false, fmt.Errorf("parse %s: %w", pendingFile, err)
	}
	if p.Starts == 0 {
		// Count the window from the first start, not from Apply: the PC may
		// have slept or been off in between.
		p.At = now
	}
	p.Starts++
	if !force && now.Sub(p.At) <= maxPendingAge && p.Starts <= maxStarts {
		if err := writePending(stateDir, p); err != nil {
			return false, fmt.Errorf("persist start count: %w", err)
		}
		return false, nil
	}

	// Always clear the marker and skip the tag, even if the swap fails. The skip is
	// recorded after the swap: failing to write it must not leave the bad build in place.
	defer os.Remove(path)
	rolledBack, err := rollbackSwap(exePath, p.From)
	if serr := addSkipped(stateDir, p.To); serr != nil {
		slog.Error("record skipped tag", "tag", p.To, "err", serr)
	}
	return rolledBack, err
}

func rollbackSwap(exePath, from string) (bool, error) {
	old, bad := oldPath(exePath), exePath+".bad"
	if _, err := os.Stat(old); err != nil {
		return false, fmt.Errorf("rollback to %s impossible, previous executable missing: %w", from, err)
	}
	_ = os.Remove(bad)
	if err := os.Rename(exePath, bad); err != nil {
		return false, fmt.Errorf("move failed update aside: %w", err)
	}
	if err := os.Rename(old, exePath); err != nil {
		if rerr := os.Rename(bad, exePath); rerr != nil {
			return false, fmt.Errorf("restore previous executable: %v; undo also failed: %w", err, rerr)
		}
		return false, fmt.Errorf("restore previous executable: %w", err)
	}
	return true, nil
}

func addSkipped(stateDir, tag string) error {
	f, err := os.OpenFile(filepath.Join(stateDir, skippedFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(f, tag); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Skipped lists tags that were rolled back and must not be tried again.
func Skipped(stateDir string) []string {
	raw, err := os.ReadFile(filepath.Join(stateDir, skippedFile))
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(string(raw), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// Confirm marks the running build as good. Idempotent.
func Confirm(stateDir, exePath string) {
	os.Remove(filepath.Join(stateDir, pendingFile))
	os.Remove(oldPath(exePath))
	os.Remove(exePath + ".bad")
}

// Pending reports whether an update still waits for Confirm.
func Pending(stateDir string) bool {
	_, err := os.Stat(filepath.Join(stateDir, pendingFile))
	return err == nil
}
