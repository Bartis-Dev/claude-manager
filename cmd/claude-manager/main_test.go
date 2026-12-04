package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/Bartis-Dev/claude-manager/internal/config"
	"github.com/Bartis-Dev/claude-manager/internal/update"
)

func TestPendingUpdateWithUnloadableConfigRollsBack(t *testing.T) {
	dir := t.TempDir()
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	exe := filepath.Join(dir, "claude-manager"+suffix)
	state := filepath.Join(dir, "state")
	cfgPath := filepath.Join(dir, "config.json")
	for p, s := range map[string]string{
		exe: "NEW",
		filepath.Join(dir, "claude-manager.old"+suffix): "OLD",
		cfgPath:                                `{"renamed_key": true}`,
		filepath.Join(state, "update-pending"): `{"from":"v1","to":"v2","at":"` + time.Now().Format(time.RFC3339) + `","starts":0}`,
	} {
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"CM_CONFIG": cfgPath, "CM_STATEDIR": state}
	getenv := func(k string) string { return env[k] }

	if _, err := config.Load(getenv, dir); err == nil {
		t.Fatal("config must fail to load for this test")
	}
	if c := configFailed(exe, getenv, dir); c != update.ExitRestart {
		t.Fatalf("exit code = %d, want %d", c, update.ExitRestart)
	}
	if b, _ := os.ReadFile(exe); string(b) != "OLD" {
		t.Fatalf("exe = %q, want the previous build back", b)
	}
	if update.Pending(state) {
		t.Fatal("pending marker must be cleared")
	}
	if s := update.Skipped(state); len(s) != 1 || s[0] != "v2" {
		t.Fatalf("skipped = %v", s)
	}
	// Without a pending update a bad config stays a plain failure.
	if c := configFailed(exe, getenv, dir); c != 1 {
		t.Fatalf("exit code without pending update = %d, want 1", c)
	}
}
