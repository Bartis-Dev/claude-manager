package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Bartis-Dev/claude-manager/internal/config"
	"github.com/Bartis-Dev/claude-manager/internal/export"
	"github.com/Bartis-Dev/claude-manager/internal/mirror"
)

// TestMain doubles as a fake rclone: the tests below put a copy of the test
// binary named rclone on PATH. It logs its arguments and RCLONE_CONFIG_*
// environment to $FAKE_LOG and answers the few commands mirror.Run uses.
func TestMain(m *testing.M) {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "rclone" {
		fakeRclone()
		return
	}
	os.Exit(m.Run())
}

func fakeRclone() {
	args := os.Args[1:]
	var b strings.Builder
	b.WriteString("RCLONE")
	for _, a := range args {
		b.WriteString(" [" + a + "]")
	}
	b.WriteString("\n")
	var env []string
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "RCLONE_CONFIG_") {
			env = append(env, e)
		}
	}
	sort.Strings(env)
	for _, e := range env {
		b.WriteString("  ENV " + e + "\n")
	}
	for i, a := range args {
		if a == "--filter-from" && i+1 < len(args) {
			if _, err := os.ReadFile(args[i+1]); err != nil {
				b.WriteString("  FILTER unreadable\n")
			} else {
				b.WriteString("  FILTER readable\n")
			}
		}
	}
	if f, err := os.OpenFile(os.Getenv("FAKE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		f.WriteString(b.String())
		f.Close()
	}
	switch {
	case len(args) > 0 && args[0] == "obscure":
		in, _ := io.ReadAll(os.Stdin)
		fmt.Print("OBS(" + string(in) + ")")
	case len(args) > 0 && args[0] == "lsf" && strings.Contains(strings.Join(args, " "), "--dirs-only"):
		fmt.Print("2026-01-01/\n2026-12-01/\n")
	case len(args) > 0 && args[0] == "lsf":
		fmt.Print("x/\n")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The owner's live install ran on defaults compiled into the program. It now
// runs on a config.json. testdata/owner-expected.txt is what the old code did
// (config values, Bitwarden calls, every rclone argument and RCLONE_CONFIG_*
// variable, the export request and its files), captured before the defaults
// were removed; testdata/owner-config.json is the owner's config.json with the
// personal values replaced by placeholders. Both are passed through the same
// replacement table, so the file stays equal to the old output.
func TestOwnerConfigReproducesLegacyBehaviour(t *testing.T) {
	var b strings.Builder
	tmp := t.TempDir()
	fixture, err := filepath.Abs(filepath.Join("testdata", "owner-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"CM_CONFIG": fixture, "CM_STATEDIR": `C:\Users\user\AppData\Local\claude-manager`}
	cfg, err := config.Load(func(k string) string { return vars[k] }, `C:\Users\user`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mirror == nil || cfg.Export == nil || len(cfg.Mirror.Sets) != 2 {
		t.Fatalf("mirror/export not loaded: %+v", cfg)
	}
	set := func(name string) config.Set {
		for _, s := range cfg.Mirror.Sets {
			if s.Name == name {
				return s
			}
		}
		t.Fatalf("no set %s", name)
		return config.Set{}
	}
	fmt.Fprintf(&b, "CFG projects=%s\nCFG logdir=%s\nCFG state=%s\nCFG bwstoken=%s\n", cfg.Projects, cfg.LogDir, cfg.StateDir, cfg.BWSTokenFile)
	fmt.Fprintf(&b, "CFG mirror=%v export=%v update=%v repo=%s token=%q\n", cfg.Mirror != nil, cfg.Export != nil, cfg.Update, cfg.UpdateRepo, cfg.UpdateToken)
	fmt.Fprintf(&b, "CFG dotclaude=%s\nCFG exportdir=%s\nCFG tokensecret=%s\nCFG project=%s\n", set("dot-claude").Source, cfg.Export.Dir, cfg.UpdateTokenSecret, cfg.BWSProject)
	if set("projects").Source != cfg.Projects || cfg.Mirror.RetentionDays != 30 || cfg.Export.Hour != 12 {
		t.Errorf("projects set, retention or export hour differ: %+v %+v", cfg.Mirror, cfg.Export)
	}

	// Nothing below may touch the real folders: logs, export dir and filters go to temp.
	logdir := filepath.Join(tmp, "logs")
	cfg.LogDir = logdir
	cfg.Export.Dir = filepath.Join(tmp, "hubdir", ".brain-export")
	tok := filepath.Join(tmp, "tok")
	os.WriteFile(tok, []byte("FAKETOKEN"), 0o600)
	cfg.BWSTokenFile = tok
	sets := append([]config.Set(nil), cfg.Mirror.Sets...)
	filterOf := map[string]string{}
	for i := range sets {
		sets[i].Filter = filepath.Join(tmp, sets[i].Name+".filter")
		os.WriteFile(sets[i].Filter, []byte("- x\n"), 0o600)
		filterOf[sets[i].Filter] = "<FILTER:" + sets[i].Name + ".txt"
	}
	m := *cfg.Mirror
	m.Sets = sets
	cfg.Mirror = &m

	// The old run answered with fixed values; here they are keyed by the configured secret names.
	valueOf := map[string]string{m.AccessKeyIDSecret: "AKID9", m.SecretAccessKeySecret: "SAK9", m.AccountIDSecret: "ACC9",
		m.CryptPasswordSecret: "RAWPASS9", m.CryptSaltSecret: "RAWSALT9", cfg.Export.KeySecret: "KEY9"}
	runner := func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		fmt.Fprintf(&b, "BWS env=%v args=%q\n", env, args)
		var items []string
		for k, v := range valueOf {
			items = append(items, fmt.Sprintf(`{"key":%q,"value":%q}`, k, v))
		}
		return []byte("[" + strings.Join(items, ",") + "]"), nil
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(tmp, "bin")
	os.MkdirAll(bin, 0o755)
	name := "rclone"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, name), data, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	flog := filepath.Join(tmp, "fake.log")
	t.Setenv("FAKE_LOG", flog)

	for _, dry := range []bool{false, true} {
		rc, err := mirror.Run(context.Background(), cfg, runner, mirror.Options{DryRun: dry, Today: time.Date(2026, 12, 4, 10, 0, 0, 0, time.Local)})
		fmt.Fprintf(&b, "MIRROR dry=%v rc=%d err=%v\n", dry, rc, err)
	}
	fl, _ := os.ReadFile(flog)
	fs := strings.ReplaceAll(string(fl), logdir, "<LOG>")
	fs = strings.ReplaceAll(fs, "<LOG>/", `<LOG>\`)
	for p, repl := range filterOf {
		fs = strings.ReplaceAll(fs, p, repl)
	}
	b.WriteString(fs)

	var got []string
	old := http.DefaultTransport
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		hs := []string{}
		for k, v := range r.Header {
			hs = append(hs, k+"="+strings.Join(v, ","))
		}
		sort.Strings(hs)
		got = append(got, fmt.Sprintf("HTTP %s %s headers=%v", r.Method, r.URL.String(), hs))
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader([]byte(`{"tables":{"notes":[{"k":1}],"todos":[]}}`))), Header: http.Header{}}, nil
	})
	defer func() { http.DefaultTransport = old }()
	line, err := export.Run(context.Background(), cfg, runner, time.Date(2026, 12, 4, 12, 0, 0, 0, time.Local))
	fmt.Fprintf(&b, "EXPORT line=%q err=%v\n", line, err)
	b.WriteString(strings.Join(got, "\n") + "\n")
	content, _ := os.ReadFile(filepath.Join(tmp, "hubdir", ".brain-export", "brain-fri.json"))
	fmt.Fprintf(&b, "EXPORTFILE rel=hubdir/.brain-export/brain-fri.json content=%s\n", content)
	el, _ := os.ReadFile(filepath.Join(logdir, "brain-export.log"))
	fmt.Fprintf(&b, "EXPORTLOG %s", el)
	rl, _ := os.ReadFile(filepath.Join(logdir, "mirror-runs.log"))
	var rls []string
	for _, l := range strings.Split(strings.TrimSpace(string(rl)), "\n") {
		if len(l) > 20 {
			l = "<TS>" + l[19:]
		}
		rls = append(rls, tookRe.ReplaceAllString(l, "took=Ns"))
	}
	fmt.Fprintf(&b, "RUNSLOG %s\n", strings.Join(rls, "\n"))

	want, err := os.ReadFile(filepath.Join("testdata", "owner-expected.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if g, w := b.String(), strings.ReplaceAll(string(want), "\r\n", "\n"); g != w {
		os.WriteFile(filepath.Join(tmp, "got.txt"), []byte(g), 0o644)
		t.Errorf("owner behaviour changed.\n--- got ---\n%s\n--- want ---\n%s", g, w)
	}
}

var tookRe = regexp.MustCompile(`took=\d+s`)
