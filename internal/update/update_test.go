package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTagTime(t *testing.T) {
	got, ok := TagTime("v2026.12.02-abc1234")
	if !ok || !got.Equal(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("got %v %v", got, ok)
	}
	if _, ok := TagTime("dev"); ok {
		t.Fatal("dev must not parse")
	}
}

func fullAssets() map[string]string {
	return map[string]string{assetName(): "u1", "SHA256SUMS": "u2"}
}

func TestNewerByPublishedAt(t *testing.T) {
	cur := "v2026.12.02-aaaaaaa"
	curPub := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	r := Release{Tag: "v2026.12.02-bbbbbbb", Published: curPub.Add(5 * time.Hour), Assets: fullAssets()}
	if !Newer(cur, curPub, r, nil) {
		t.Fatal("later publish on same day must win")
	}
	if Newer(r.Tag, curPub, r, nil) {
		t.Fatal("equal tag")
	}
	if Newer(cur, curPub, r, []string{r.Tag}) {
		t.Fatal("skipped tag")
	}
	old := r
	old.Published = curPub.Add(-time.Hour)
	if Newer(cur, curPub, old, nil) {
		t.Fatal("older release")
	}
	noSums := r
	noSums.Assets = map[string]string{assetName(): "u1"}
	if Newer(cur, curPub, noSums, nil) {
		t.Fatal("missing SHA256SUMS")
	}
	if Newer(cur, curPub, Release{Published: r.Published, Assets: fullAssets()}, nil) {
		t.Fatal("empty tag")
	}
	if Newer("dev", time.Time{}, r, nil) {
		t.Fatal("dev is never newer")
	}
}

func TestLatest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/releases/latest" {
			http.Error(w, "not found tok", 404)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" ||
			r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
			http.Error(w, "bad request "+r.Header.Get("Authorization"), 400)
			return
		}
		w.Write([]byte(`{"tag_name":"v2026.12.02-abc","published_at":"2026-12-02T10:00:00Z","assets":[{"name":"SHA256SUMS","url":"http://x/1"}]}`))
	}))
	defer srv.Close()
	r, err := Latest(context.Background(), srv.URL, "o/r", "tok")
	if err != nil {
		t.Fatal(err)
	}
	if r.Tag != "v2026.12.02-abc" || r.Assets["SHA256SUMS"] != "http://x/1" || r.Published.Hour() != 10 {
		t.Fatalf("%+v", r)
	}
	_, err = Latest(context.Background(), srv.URL, "o/other", "tok")
	if err == nil || !strings.Contains(err.Error(), "404") || strings.Contains(err.Error(), "tok") {
		t.Fatalf("err = %v", err)
	}
}

func TestDownloaderStripsAuthOnRedirect(t *testing.T) {
	var storageAuth string
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		storageAuth = r.Header.Get("Authorization")
		w.Write([]byte("payload"))
	}))
	defer storage.Close()
	var apiAuth, apiAccept string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiAuth = r.Header.Get("Authorization")
		apiAccept = r.Header.Get("Accept")
		http.Redirect(w, r, storage.URL+"/blob", http.StatusFound)
	}))
	defer api.Close()

	b, err := Downloader("secret-token")(api.URL + "/asset/1")
	if err != nil || string(b) != "payload" {
		t.Fatalf("%q %v", b, err)
	}
	if apiAuth != "Bearer secret-token" || apiAccept != "application/octet-stream" {
		t.Fatalf("api got %q %q", apiAuth, apiAccept)
	}
	if storageAuth != "" {
		t.Fatalf("token leaked to storage host: %q", storageAuth)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "nope secret-token", 500) }))
	defer bad.Close()
	if _, err := Downloader("secret-token")(bad.URL); err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("err = %v", err)
	}
}

// fixture builds an exe dir with an old exe and a release whose download is served from memory.
type fixture struct {
	exe, stateDir string
	rel           Release
	dl            func(string) ([]byte, error)
}

func newFixture(t *testing.T, sums func(bin []byte) string) fixture {
	t.Helper()
	oldProbe := probe
	probe = func(context.Context, string, string) error { return nil }
	t.Cleanup(func() { probe = oldProbe })
	dir := t.TempDir()
	exe := filepath.Join(dir, "claude-manager"+exeSuffix())
	if err := os.WriteFile(exe, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := []byte("NEW-BINARY")
	files := map[string][]byte{"u-bin": bin, "u-sums": []byte(sums(bin))}
	return fixture{
		exe: exe, stateDir: t.TempDir(),
		rel: Release{Tag: "v2026.12.03-bbb", Assets: map[string]string{assetName(): "u-bin", "SHA256SUMS": "u-sums"}},
		dl: func(u string) ([]byte, error) {
			return files[u], nil
		},
	}
}

func goodSums(bin []byte) string {
	h := sha256.Sum256(bin)
	return "ffff  other-file\n" + hex.EncodeToString(h[:]) + "  " + assetName() + "\n"
}

func TestApplyRejectsBadChecksum(t *testing.T) {
	f := newFixture(t, func([]byte) string { return strings.Repeat("0", 64) + "  " + assetName() + "\n" })
	err := Apply(context.Background(), f.exe, f.stateDir, "v2026.12.02-aaa", f.rel, f.dl)
	if err == nil {
		t.Fatal("want checksum error")
	}
	if b, _ := os.ReadFile(f.exe); string(b) != "OLD" {
		t.Fatalf("exe touched: %q", b)
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "update-pending")); err == nil {
		t.Fatal("pending written")
	}
	for _, p := range []string{f.exe + ".new", oldPath(f.exe)} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("%s left behind", p)
		}
	}
}

func TestApplyRejectsMissingSumsEntry(t *testing.T) {
	f := newFixture(t, func([]byte) string { return "abc  something-else\n" })
	if err := Apply(context.Background(), f.exe, f.stateDir, "x", f.rel, f.dl); err == nil {
		t.Fatal("want error")
	}
	if b, _ := os.ReadFile(f.exe); string(b) != "OLD" {
		t.Fatal("exe touched")
	}
}

func TestApplySumsFormats(t *testing.T) {
	for _, format := range []string{"%s %s\n", "%s *%s\n", "%s  %s"} {
		f := newFixture(t, func(bin []byte) string {
			h := sha256.Sum256(bin)
			return fmt.Sprintf(format, hex.EncodeToString(h[:]), assetName())
		})
		if err := Apply(context.Background(), f.exe, f.stateDir, "x", f.rel, f.dl); err != nil {
			t.Fatalf("format %q: %v", format, err)
		}
	}
}

func TestApplySwapsAndMarks(t *testing.T) {
	f := newFixture(t, goodSums)
	if err := Apply(context.Background(), f.exe, f.stateDir, "v2026.12.02-aaa", f.rel, f.dl); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f.exe); string(b) != "NEW-BINARY" {
		t.Fatalf("exe = %q", b)
	}
	if b, _ := os.ReadFile(oldPath(f.exe)); string(b) != "OLD" {
		t.Fatalf("old = %q", b)
	}
	if _, err := os.Stat(f.exe + ".new"); err == nil {
		t.Fatal(".new left behind")
	}
	var p pending
	raw, err := os.ReadFile(filepath.Join(f.stateDir, "update-pending"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.From != "v2026.12.02-aaa" || p.To != f.rel.Tag || p.Starts != 0 || time.Since(p.At) > time.Minute {
		t.Fatalf("%+v %v", p, err)
	}
}

func seedPending(t *testing.T, stateDir string, p pending) {
	t.Helper()
	raw, _ := json.Marshal(p)
	if err := os.WriteFile(filepath.Join(stateDir, "update-pending"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func applied(t *testing.T) fixture {
	f := newFixture(t, goodSums)
	if err := Apply(context.Background(), f.exe, f.stateDir, "v2026.12.02-aaa", f.rel, f.dl); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestOnStartNoPending(t *testing.T) {
	rb, err := OnStart(filepath.Join(t.TempDir(), "x"), t.TempDir(), time.Now())
	if rb || err != nil {
		t.Fatal(rb, err)
	}
}

func TestOnStartFreshPendingCountsStarts(t *testing.T) {
	f := applied(t)
	now := time.Now()
	for i := 0; i < 2; i++ {
		if rb, err := OnStart(f.exe, f.stateDir, now); rb || err != nil {
			t.Fatalf("start %d: %v %v", i+1, rb, err)
		}
	}
	// third start without Confirm: two starts already failed
	rb, err := OnStart(f.exe, f.stateDir, now)
	if !rb || err != nil {
		t.Fatalf("want rollback, got %v %v", rb, err)
	}
	assertRolledBack(t, f)
}

func assertRolledBack(t *testing.T, f fixture) {
	t.Helper()
	if b, _ := os.ReadFile(f.exe); string(b) != "OLD" {
		t.Fatalf("exe = %q", b)
	}
	if b, _ := os.ReadFile(f.exe + ".bad"); string(b) != "NEW-BINARY" {
		t.Fatalf("bad = %q", b)
	}
	if got := Skipped(f.stateDir); len(got) != 1 || got[0] != f.rel.Tag {
		t.Fatalf("skipped = %v", got)
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "update-pending")); err == nil {
		t.Fatal("pending still there")
	}
}

func TestOnStartRollsBackStalePending(t *testing.T) {
	f := applied(t)
	seedPending(t, f.stateDir, pending{From: "a", To: f.rel.Tag, At: time.Now().Add(-4 * time.Minute), Starts: 1})
	rb, err := OnStart(f.exe, f.stateDir, time.Now())
	if !rb || err != nil {
		t.Fatal(rb, err)
	}
	assertRolledBack(t, f)
}

func TestOnStartRollbackWithoutOld(t *testing.T) {
	f := applied(t)
	os.Remove(oldPath(f.exe))
	seedPending(t, f.stateDir, pending{To: f.rel.Tag, At: time.Now().Add(-10 * time.Minute), Starts: 1})
	rb, err := OnStart(f.exe, f.stateDir, time.Now())
	if rb || err == nil {
		t.Fatalf("want error, no rollback: %v %v", rb, err)
	}
	if b, _ := os.ReadFile(f.exe); string(b) != "NEW-BINARY" {
		t.Fatal("running exe must not be moved away without a fallback")
	}
	if got := Skipped(f.stateDir); len(got) != 1 {
		t.Fatalf("skipped = %v", got)
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "update-pending")); err == nil {
		t.Fatal("pending must be cleared to avoid a loop")
	}
}

func TestConfirmCleansUp(t *testing.T) {
	f := applied(t)
	os.WriteFile(f.exe+".bad", []byte("x"), 0o644)
	Confirm(f.stateDir, f.exe)
	for _, p := range []string{filepath.Join(f.stateDir, "update-pending"), oldPath(f.exe), f.exe + ".bad"} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("%s still exists", p)
		}
	}
	if b, _ := os.ReadFile(f.exe); string(b) != "NEW-BINARY" {
		t.Fatal("exe must stay")
	}
	Confirm(f.stateDir, f.exe) // idempotent
}

func readPending(t *testing.T, dir string) pending {
	t.Helper()
	var p pending
	raw, err := os.ReadFile(filepath.Join(dir, "update-pending"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOnStartWindowCountsFromFirstStart(t *testing.T) {
	f := applied(t)
	seedPending(t, f.stateDir, pending{To: f.rel.Tag, At: time.Now().Add(-2 * time.Hour)})
	now := time.Now()
	if rb, err := OnStart(f.exe, f.stateDir, now); rb || err != nil {
		t.Fatalf("slept PC must not roll back: %v %v", rb, err)
	}
	if p := readPending(t, f.stateDir); p.Starts != 1 || !p.At.Equal(now) {
		t.Fatalf("%+v", p)
	}
	seedPending(t, f.stateDir, pending{To: f.rel.Tag, At: now.Add(-4 * time.Minute), Starts: 1})
	if rb, err := OnStart(f.exe, f.stateDir, now); !rb || err != nil {
		t.Fatalf("want rollback: %v %v", rb, err)
	}
}

func TestApplyWritesPendingBeforeSwapAndRemovesOnFailure(t *testing.T) {
	f := newFixture(t, goodSums)
	pend := filepath.Join(f.stateDir, "update-pending")
	oldRename := rename
	t.Cleanup(func() { rename = oldRename })
	sawPending := false
	rename = func(a, b string) error {
		if _, err := os.Stat(pend); err == nil {
			sawPending = true
		}
		if a == f.exe+".new" {
			return errors.New("injected")
		}
		return os.Rename(a, b)
	}
	if err := Apply(context.Background(), f.exe, f.stateDir, "x", f.rel, f.dl); err == nil {
		t.Fatal("want error")
	}
	if !sawPending {
		t.Fatal("pending must exist during the swap")
	}
	if _, err := os.Stat(pend); err == nil {
		t.Fatal("pending must be removed after failed swap")
	}
	if b, _ := os.ReadFile(f.exe); string(b) != "OLD" {
		t.Fatalf("exe = %q", b)
	}
	if _, err := os.Stat(f.exe + ".new"); err == nil {
		t.Fatal(".new left behind")
	}
}

func TestApplyRefusesWhilePending(t *testing.T) {
	f := applied(t)
	if err := Apply(context.Background(), f.exe, f.stateDir, "y", f.rel, f.dl); err == nil {
		t.Fatal("want refusal")
	}
	if b, _ := os.ReadFile(oldPath(f.exe)); string(b) != "OLD" {
		t.Fatalf("last known-good lost: %q", b)
	}
}

func TestApplyProbeFailureTouchesNothing(t *testing.T) {
	f := newFixture(t, goodSums)
	probe = func(context.Context, string, string) error { return errors.New("crashed") }
	if err := Apply(context.Background(), f.exe, f.stateDir, "x", f.rel, f.dl); err == nil {
		t.Fatal("want error")
	}
	if b, _ := os.ReadFile(f.exe); string(b) != "OLD" {
		t.Fatal("exe touched")
	}
	for _, p := range []string{f.exe + ".new", oldPath(f.exe), filepath.Join(f.stateDir, "update-pending")} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("%s exists", p)
		}
	}
}

func TestDownloadErrorOmitsURL(t *testing.T) {
	_, err := Downloader("tok")("http://127.0.0.1:1/blob?X-Amz-Signature=SIG")
	if err == nil || strings.Contains(err.Error(), "SIG") {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckVersionExact(t *testing.T) {
	if err := checkVersion([]byte("v2026.12.02-abc\n"), "v2026.12.02-abc"); err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{"v2026.12.02-abc-dirty", "x v2026.12.02-abc", ""} {
		if checkVersion([]byte(out), "v2026.12.02-abc") == nil {
			t.Fatalf("%q accepted", out)
		}
	}
}

func TestApplyRejectsEmptyTag(t *testing.T) {
	f := newFixture(t, goodSums)
	f.rel.Tag = ""
	if err := Apply(context.Background(), f.exe, f.stateDir, "x", f.rel, f.dl); err == nil {
		t.Fatal("want error")
	}
}

func TestApplyRemovesPartialMarkerOnWriteFailure(t *testing.T) {
	f := newFixture(t, goodSums)
	old := writeMarker
	writeMarker = func(path string, b []byte, m os.FileMode) error {
		os.WriteFile(path, b[:2], m) // partial content, then fail
		return errors.New("disk full")
	}
	t.Cleanup(func() { writeMarker = old })
	if err := Apply(context.Background(), f.exe, f.stateDir, "x", f.rel, f.dl); err == nil {
		t.Fatal("want error")
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "update-pending")); err == nil {
		t.Fatal("partial marker left behind")
	}
}

func TestOnStartRollsBackEvenIfSkipRecordFails(t *testing.T) {
	f := applied(t)
	if err := os.Mkdir(filepath.Join(f.stateDir, "skipped-tags"), 0o755); err != nil { // unwritable as a file
		t.Fatal(err)
	}
	seedPending(t, f.stateDir, pending{From: "a", To: f.rel.Tag, At: time.Now().Add(-4 * time.Minute), Starts: 1})
	rb, err := OnStart(f.exe, f.stateDir, time.Now())
	if !rb || err != nil {
		t.Fatalf("want rollback despite the skip failure, got %v %v", rb, err)
	}
	if b, _ := os.ReadFile(f.exe); string(b) != "OLD" {
		t.Fatalf("exe = %q", b)
	}
}

func TestAssetName(t *testing.T) {
	for _, c := range [][3]string{
		{"windows", "amd64", "claude-manager-windows-amd64.exe"},
		{"linux", "arm64", "claude-manager-linux-arm64"},
		{"darwin", "arm64", "claude-manager-darwin-arm64"},
	} {
		if got := AssetName(c[0], c[1]); got != c[2] {
			t.Errorf("AssetName(%s, %s) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

func TestAnonymousRequestsSendNoAuthorization(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		fmt.Fprint(w, `{"tag_name":"v2026.12.04-abc","assets":[]}`)
	}))
	defer srv.Close()
	if _, err := Latest(context.Background(), srv.URL, "o/r", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := Downloader("")(srv.URL + "/asset"); err != nil {
		t.Fatal(err)
	}
	if len(auth) != 2 || auth[0] != "" || auth[1] != "" {
		t.Errorf("Authorization headers = %q", auth)
	}
}
