package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func noFile(string) ([]byte, error) { return nil, fs.ErrNotExist }
func never(string) bool             { return false }

func fileOf(content string) func(string) ([]byte, error) {
	return func(string) ([]byte, error) { return []byte(content), nil }
}

func TestWindowsDefaults(t *testing.T) {
	e := env(map[string]string{"LOCALAPPDATA": `C:\L`, "APPDATA": `C:\A`})
	c, err := load("windows", e, `C:\h`, noFile, never)
	if err != nil {
		t.Fatal(err)
	}
	if c.Mirror != nil || c.Export != nil || c.BWSTokenFile != "" || c.Projects != `C:\h` || !c.Update {
		t.Errorf("fresh Windows user got personal defaults: %+v", c)
	}
	if c.StateDir != `C:\L\claude-manager` || c.LogDir != `C:\L\claude-manager\logs` || c.BWSServer != defaultBWSServer {
		t.Errorf("paths: %+v", c)
	}
}

func TestWindowsClaudeFallsBackToPathWithoutNpmInstall(t *testing.T) {
	e := env(map[string]string{"LOCALAPPDATA": `C:\L`, "APPDATA": `C:\A`})
	c, err := load("windows", e, `C:\h`, noFile, never)
	if err != nil || c.ClaudeExe != "" {
		t.Errorf("ClaudeExe = %q, %v", c.ClaudeExe, err)
	}
}

func TestLinuxPaths(t *testing.T) {
	c, err := load("linux", env(nil), "/home/u", noFile, never)
	if err != nil {
		t.Fatal(err)
	}
	if c.StateDir != "/home/u/.local/state/claude-manager" || c.LogDir != "/home/u/.local/state/claude-manager/logs" ||
		c.Projects != "/home/u" || c.ClaudeExe != "" {
		t.Errorf("%+v", c)
	}
	if got := configFile("linux", env(nil), "/home/u"); got != "/home/u/.config/claude-manager/config.json" {
		t.Errorf("config file = %q", got)
	}
	x := env(map[string]string{"XDG_STATE_HOME": "/x/state", "XDG_CONFIG_HOME": "/x/cfg"})
	c, _ = load("linux", x, "/home/u", noFile, never)
	if c.StateDir != "/x/state/claude-manager" || configFile("linux", x, "/home/u") != "/x/cfg/claude-manager/config.json" {
		t.Errorf("XDG not honoured: %+v", c)
	}
}

func TestDarwinPaths(t *testing.T) {
	c, err := load("darwin", env(nil), "/Users/u", noFile, never)
	if err != nil {
		t.Fatal(err)
	}
	if c.StateDir != "/Users/u/Library/Application Support/claude-manager" || c.LogDir != "/Users/u/Library/Logs/claude-manager" {
		t.Errorf("%+v", c)
	}
	if got := configFile("darwin", env(nil), "/Users/u"); got != "/Users/u/Library/Application Support/claude-manager/config.json" {
		t.Errorf("config file = %q", got)
	}
}

const mirrorJSON = `"mirror":{"account_id_secret":"a","access_key_id_secret":"b","secret_access_key_secret":"c",
	"crypt_password_secret":"d","crypt_salt_secret":"e","bucket_path":"/bkt/pre/","sets":[{"source":"/s","name":"one","filter":"/f"}]}`
const exportJSON = `"export":{"url":"https://x.example/","key_secret":"k","dir":"/d"}`
const bwsJSON = `"bws_token_file":"/tok","bws_project_id":"p"`

func TestEnvOverridesFileOverridesDefault(t *testing.T) {
	content := `{"projects":"/from-file","log_dir":"/log-file",` + bwsJSON + `,"update":false,` + mirrorJSON + `}`
	c, err := load("linux", env(map[string]string{"CM_PROJECTS": "/from-env", "CM_MIRROR": "0"}), "/h", fileOf(content), never)
	if err != nil {
		t.Fatal(err)
	}
	if c.Projects != "/from-env" || c.LogDir != "/log-file" || c.Mirror != nil || c.Update || c.BWSTokenFile != "/tok" || c.BWSProject != "p" {
		t.Errorf("%+v", c)
	}
}

func TestMirrorAndExportFromFile(t *testing.T) {
	c, err := load("linux", env(nil), "/h", fileOf(`{`+bwsJSON+`,`+mirrorJSON+`,`+exportJSON+`}`), never)
	if err != nil {
		t.Fatal(err)
	}
	m := c.Mirror
	if m == nil || m.BucketPath != "bkt/pre" || m.RetentionDays != 30 || len(m.Sets) != 1 || m.Sets[0] != (Set{"/s", "one", "/f"}) || m.CryptSaltSecret != "e" {
		t.Errorf("mirror: %+v", m)
	}
	if x := c.Export; x == nil || x.URL != "https://x.example" || x.Hour != 12 || x.UserAgent != "claude-manager" || x.KeySecret != "k" || x.Dir != "/d" {
		t.Errorf("export: %+v", x)
	}
	c, err = load("linux", env(nil), "/h", fileOf(`{`+bwsJSON+`,"mirror":{"enabled":false},`+exportJSON+`}`), never)
	if err != nil || c.Mirror != nil || c.Export == nil {
		t.Errorf("enabled=false: %+v %v", c, err)
	}
}

func TestBadConfig(t *testing.T) {
	for name, content := range map[string]string{
		"unknown key":         `{"projcts":"x"}`,
		"unknown nested key":  `{"export":{"urll":"x"}}`,
		"syntax":              `{`,
		"mirror without keys": `{` + bwsJSON + `,"mirror":{}}`,
		"mirror without bws":  `{` + mirrorJSON + `}`,
		"mirror without sets": `{` + bwsJSON + `,"mirror":{"account_id_secret":"a","access_key_id_secret":"b","secret_access_key_secret":"c","crypt_password_secret":"d","crypt_salt_secret":"e","bucket_path":"x"}}`,
		"set name with slash": `{` + bwsJSON + `,"mirror":{"account_id_secret":"a","access_key_id_secret":"b","secret_access_key_secret":"c","crypt_password_secret":"d","crypt_salt_secret":"e","bucket_path":"x","sets":[{"source":"/s","name":"a/b","filter":"/f"}]}}`,
		"export without keys": `{` + bwsJSON + `,"export":{}}`,
		"export without bws":  `{` + exportJSON + `}`,
		"export over http":    `{` + bwsJSON + `,"export":{"url":"http://x","key_secret":"k","dir":"/d"}}`,
		"export hour":         `{` + bwsJSON + `,"export":{"url":"https://x","key_secret":"k","dir":"/d","hour":24}}`,
		"token secret no bws": `{"update_token_secret":"t"}`,
		"no project, mirror":  `{"bws_token_file":"/t",` + mirrorJSON + `}`,
	} {
		if _, err := load("linux", env(nil), "/h", fileOf(content), never); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if _, err := load("linux", env(nil), "/h", func(string) ([]byte, error) { return nil, errors.New("denied") }, never); err == nil {
		t.Error("unreadable file: want error")
	}
	if _, err := load("linux", env(map[string]string{"CM_MIRROR": "1"}), "/h", noFile, never); err == nil {
		t.Error("CM_MIRROR=1 without a mirror section: want error")
	}
}

func TestFindClaude(t *testing.T) {
	if p, err := FindClaude("/x/claude", "/h"); err != nil || p != "/x/claude" {
		t.Errorf("configured: %q %v", p, err)
	}
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	if _, err := FindClaude("", home); err == nil {
		t.Skip("a claude exists in a system folder")
	}
	bin := filepath.Join(home, ".local", "bin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "claude"), nil, 0o755)
	if p, err := FindClaude("", home); err != nil || p != filepath.Join(bin, "claude") {
		t.Errorf("fallback: %q %v", p, err)
	}
}
