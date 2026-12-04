// Package config resolves paths and defaults. Precedence per value: CM_* env var,
// then config.json, then the per-OS default.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

type Config struct {
	Projects, LogDir, StateDir, ClaudeExe string

	// Bitwarden Secrets Manager, the only place secrets come from. Needed by
	// mirror, export and update_token_secret.
	BWSTokenFile, BWSProject, BWSServer string

	// Optional jobs; nil means off.
	Mirror *Mirror
	Export *Export

	Update            bool
	UpdateRepo        string // owner/name of the GitHub repo with the releases
	UpdateToken       string // optional; empty means anonymous (public repo) unless UpdateTokenSecret is set
	UpdateTokenSecret string // name of the Bitwarden secret that holds the GitHub token
}

// Mirror is the encrypted R2 mirror. All *Secret fields are Bitwarden secret names.
type Mirror struct {
	AccountIDSecret, AccessKeyIDSecret, SecretAccessKeySecret string
	CryptPasswordSecret, CryptSaltSecret                      string
	BucketPath                                                string // bucket or bucket/prefix the encrypted data lives under
	RetentionDays                                             int
	Sets                                                      []Set
}

// Set is one folder synced to <crypt remote>:<Name>, filtered by the rclone filter file Filter.
type Set struct{ Source, Name, Filter string }

// Export is the daily dump of a service that answers GET <URL>/export.
type Export struct {
	URL, KeySecret, Dir, UserAgent string
	Hour                           int // local hour of the daily run
}

const (
	defaultRepo      = "Bartis-Dev/claude-manager"
	defaultBWSServer = "https://vault.bitwarden.com"
	defaultUserAgent = "claude-manager"
	defaultRetention = 30
	defaultHour      = 12
)

// file is config.json. A missing key keeps the default.
type file struct {
	Projects          *string     `json:"projects"`
	Claude            *string     `json:"claude"`
	LogDir            *string     `json:"log_dir"`
	BWSTokenFile      *string     `json:"bws_token_file"`
	BWSProject        *string     `json:"bws_project_id"`
	BWSServer         *string     `json:"bws_server_url"`
	Update            *bool       `json:"update"`
	UpdateRepo        *string     `json:"update_repo"`
	UpdateTokenSecret *string     `json:"update_token_secret"`
	Mirror            *fileMirror `json:"mirror"`
	Export            *fileExport `json:"export"`
}

type fileMirror struct {
	Enabled               *bool     `json:"enabled"`
	AccountIDSecret       string    `json:"account_id_secret"`
	AccessKeyIDSecret     string    `json:"access_key_id_secret"`
	SecretAccessKeySecret string    `json:"secret_access_key_secret"`
	CryptPasswordSecret   string    `json:"crypt_password_secret"`
	CryptSaltSecret       string    `json:"crypt_salt_secret"`
	BucketPath            string    `json:"bucket_path"`
	RetentionDays         *int      `json:"retention_days"`
	Sets                  []fileSet `json:"sets"`
}

type fileSet struct {
	Source string `json:"source"`
	Name   string `json:"name"`
	Filter string `json:"filter"`
}

type fileExport struct {
	Enabled   *bool  `json:"enabled"`
	URL       string `json:"url"`
	KeySecret string `json:"key_secret"`
	Dir       string `json:"dir"`
	UserAgent string `json:"user_agent"`
	Hour      *int   `json:"hour"`
}

// Load reads the environment and config.json of the running system.
func Load(getenv func(string) string, home string) (Config, error) {
	return load(runtime.GOOS, getenv, home, os.ReadFile, func(p string) bool {
		_, err := os.Stat(p)
		return err == nil
	})
}

// StateDir is the state directory of the running system. It never depends on
// config.json, so it is known even when the config cannot be loaded.
func StateDir(getenv func(string) string, home string) string {
	return stateDir(runtime.GOOS, getenv, home)
}

// FilePath is where config.json is read from.
func FilePath(getenv func(string) string, home string) string {
	return configFile(runtime.GOOS, getenv, home)
}

func joiner(goos string) func(...string) string {
	if goos != "windows" {
		return path.Join
	}
	if runtime.GOOS == "windows" {
		return filepath.Join
	}
	return winJoin
}

// winJoin lets the tests compute Windows paths on another host.
func winJoin(elem ...string) string {
	var parts []string
	for _, e := range elem {
		if e != "" {
			parts = append(parts, strings.TrimRight(e, `\`))
		}
	}
	return strings.Join(parts, `\`)
}

func configFile(goos string, getenv func(string) string, home string) string {
	if p := getenv("CM_CONFIG"); p != "" {
		return p
	}
	join := joiner(goos)
	switch goos {
	case "windows", "darwin":
		return join(stateDir(goos, getenv, home), "config.json")
	}
	dir := getenv("XDG_CONFIG_HOME")
	if dir == "" {
		dir = join(home, ".config")
	}
	return join(dir, "claude-manager", "config.json")
}

func stateDir(goos string, getenv func(string) string, home string) string {
	if v := getenv("CM_STATEDIR"); v != "" {
		return v
	}
	join := joiner(goos)
	switch goos {
	case "windows":
		return join(getenv("LOCALAPPDATA"), "claude-manager")
	case "darwin":
		return join(home, "Library", "Application Support", "claude-manager")
	}
	dir := getenv("XDG_STATE_HOME")
	if dir == "" {
		dir = join(home, ".local", "state")
	}
	return join(dir, "claude-manager")
}

func defaultLogDir(goos string, home, state string) string {
	join := joiner(goos)
	if goos == "darwin" {
		return join(home, "Library", "Logs", "claude-manager")
	}
	return join(state, "logs")
}

func load(goos string, getenv func(string) string, home string, readFile func(string) ([]byte, error), exists func(string) bool) (Config, error) {
	join := joiner(goos)
	var f file
	cfgPath := configFile(goos, getenv, home)
	raw, err := readFile(cfgPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return Config{}, fmt.Errorf("read %s: %w", cfgPath, err)
	default:
		dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")))) // Windows editors add a BOM
		dec.DisallowUnknownFields()
		if err := dec.Decode(&f); err != nil {
			return Config{}, fmt.Errorf("parse %s: %w", cfgPath, err)
		}
	}

	str := func(env string, fv *string, def string) string {
		if v := getenv(env); v != "" {
			return v
		}
		if fv != nil {
			return *fv
		}
		return def
	}
	// on: CM_* wins; else the section's "enabled"; else the section being present.
	on := func(env string, section bool, enabled *bool) bool {
		switch strings.ToLower(getenv(env)) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
		if enabled != nil {
			return *enabled
		}
		return section
	}

	state := stateDir(goos, getenv, home)
	c := Config{
		Projects:          str("CM_PROJECTS", f.Projects, home),
		LogDir:            str("CM_LOGDIR", f.LogDir, defaultLogDir(goos, home, state)),
		StateDir:          state,
		BWSTokenFile:      str("CM_BWS_TOKEN_FILE", f.BWSTokenFile, ""),
		BWSProject:        str("", f.BWSProject, ""),
		BWSServer:         str("", f.BWSServer, defaultBWSServer),
		ClaudeExe:         str("CM_CLAUDE", f.Claude, ""),
		UpdateRepo:        str("CM_UPDATE_REPO", f.UpdateRepo, defaultRepo),
		UpdateToken:       getenv("CM_GITHUB_TOKEN"),
		UpdateTokenSecret: str("", f.UpdateTokenSecret, ""),
	}
	c.Update = on("CM_UPDATE", true, f.Update)
	if c.ClaudeExe == "" && goos == "windows" {
		// The npm install's real binary. Without it (native installer) FindClaude uses PATH.
		if npm := join(getenv("APPDATA"), "npm", "node_modules", "@anthropic-ai", "claude-code", "bin", "claude.exe"); exists(npm) {
			c.ClaudeExe = npm
		}
	}

	var fm fileMirror
	if f.Mirror != nil {
		fm = *f.Mirror
	}
	if on("CM_MIRROR", f.Mirror != nil, fm.Enabled) {
		m := Mirror{
			AccountIDSecret: fm.AccountIDSecret, AccessKeyIDSecret: fm.AccessKeyIDSecret,
			SecretAccessKeySecret: fm.SecretAccessKeySecret, CryptPasswordSecret: fm.CryptPasswordSecret,
			CryptSaltSecret: fm.CryptSaltSecret, BucketPath: strings.Trim(fm.BucketPath, "/"),
			RetentionDays: defaultRetention,
		}
		if fm.RetentionDays != nil {
			m.RetentionDays = *fm.RetentionDays
		}
		for _, s := range fm.Sets {
			m.Sets = append(m.Sets, Set(s))
		}
		if err := m.validate(); err != nil {
			return Config{}, fmt.Errorf("mirror: %w", err)
		}
		if c.BWSTokenFile == "" || c.BWSProject == "" {
			return Config{}, errors.New("mirror needs bws_token_file (or CM_BWS_TOKEN_FILE) and bws_project_id")
		}
		c.Mirror = &m
	}

	var fe fileExport
	if f.Export != nil {
		fe = *f.Export
	}
	if on("CM_EXPORT", f.Export != nil, fe.Enabled) {
		e := Export{URL: strings.TrimRight(fe.URL, "/"), KeySecret: fe.KeySecret, Dir: fe.Dir, UserAgent: fe.UserAgent, Hour: defaultHour}
		if e.UserAgent == "" {
			e.UserAgent = defaultUserAgent
		}
		if fe.Hour != nil {
			e.Hour = *fe.Hour
		}
		if err := e.validate(); err != nil {
			return Config{}, fmt.Errorf("export: %w", err)
		}
		if c.BWSTokenFile == "" || c.BWSProject == "" {
			return Config{}, errors.New("export needs bws_token_file (or CM_BWS_TOKEN_FILE) and bws_project_id")
		}
		c.Export = &e
	}
	if c.Update && c.UpdateTokenSecret != "" && (c.BWSTokenFile == "" || c.BWSProject == "") {
		return Config{}, errors.New("update_token_secret needs bws_token_file (or CM_BWS_TOKEN_FILE) and bws_project_id")
	}
	return c, nil
}

var setName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func (m Mirror) validate() error {
	for name, v := range map[string]string{
		"account_id_secret": m.AccountIDSecret, "access_key_id_secret": m.AccessKeyIDSecret,
		"secret_access_key_secret": m.SecretAccessKeySecret, "crypt_password_secret": m.CryptPasswordSecret,
		"crypt_salt_secret": m.CryptSaltSecret, "bucket_path": m.BucketPath,
	} {
		if v == "" {
			return fmt.Errorf("%s is required", name)
		}
	}
	if m.RetentionDays < 1 {
		return errors.New("retention_days must be at least 1")
	}
	if len(m.Sets) == 0 {
		return errors.New("sets needs at least one entry")
	}
	seen := map[string]bool{}
	for i, s := range m.Sets {
		switch {
		case s.Source == "" || s.Filter == "":
			return fmt.Errorf("sets[%d] needs source and filter", i)
		case !setName.MatchString(s.Name):
			return fmt.Errorf("sets[%d].name must be letters, digits, . _ -", i)
		case seen[s.Name]:
			return fmt.Errorf("sets[%d].name %q is used twice", i, s.Name)
		}
		seen[s.Name] = true
	}
	return nil
}

func (e Export) validate() error {
	for name, v := range map[string]string{"url": e.URL, "key_secret": e.KeySecret, "dir": e.Dir} {
		if v == "" {
			return fmt.Errorf("%s is required", name)
		}
	}
	// The bearer key must not travel in clear text.
	if !strings.HasPrefix(e.URL, "https://") {
		return errors.New("url must start with https://")
	}
	if e.Hour < 0 || e.Hour > 23 {
		return errors.New("hour must be 0 to 23")
	}
	return nil
}
