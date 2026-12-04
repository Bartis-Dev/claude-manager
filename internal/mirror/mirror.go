// Package mirror is the one-way encrypted R2 mirror (rclone crypt over an S3 remote).
// Byte-exact behaviour matters: an existing mirror must keep decrypting.
package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Bartis-Dev/claude-manager/internal/config"
	"github.com/Bartis-Dev/claude-manager/internal/secrets"
)

const abortRC = 3

func requiredSecrets(m *config.Mirror) []string {
	return []string{m.AccessKeyIDSecret, m.SecretAccessKeySecret, m.AccountIDSecret, m.CryptPasswordSecret, m.CryptSaltSecret}
}

// requireSecrets: on an empty mirror the key guard cannot catch an empty crypt key, so refuse up front.
func requireSecrets(m *config.Mirror, s map[string]string) error {
	for _, k := range requiredSecrets(m) {
		if s[k] == "" {
			return fmt.Errorf("secret %s is missing or empty", k)
		}
	}
	return nil
}

// testSalt provokes the key guard, only in a dry run so a real mirror can never be keyed wrong.
func testSalt(salt string, dry bool) string {
	if os.Getenv("CM_TEST_WRONG_SALT") != "1" {
		return salt
	}
	if !dry {
		slog.Warn("CM_TEST_WRONG_SALT ignored outside --dry-run")
		return salt
	}
	return salt + "x"
}

type Options struct {
	DryRun bool
	Today  time.Time // zero means now
}

func rcloneEnv(m *config.Mirror, s map[string]string, obscuredPass, obscuredSalt string) []string {
	return []string{
		"RCLONE_CONFIG_R2_TYPE=s3",
		"RCLONE_CONFIG_R2_PROVIDER=Cloudflare",
		"RCLONE_CONFIG_R2_ACCESS_KEY_ID=" + s[m.AccessKeyIDSecret],
		"RCLONE_CONFIG_R2_SECRET_ACCESS_KEY=" + s[m.SecretAccessKeySecret],
		"RCLONE_CONFIG_R2_ENDPOINT=https://" + s[m.AccountIDSecret] + ".r2.cloudflarestorage.com",
		"RCLONE_CONFIG_R2_NO_CHECK_BUCKET=true", // token is scoped to one bucket
		"RCLONE_CONFIG_CRYPT_TYPE=crypt",
		"RCLONE_CONFIG_CRYPT_REMOTE=r2:" + m.BucketPath,
		"RCLONE_CONFIG_CRYPT_PASSWORD=" + obscuredPass,
		"RCLONE_CONFIG_CRYPT_PASSWORD2=" + obscuredSalt,
	}
}

func commonArgs(logFile string, dry bool) []string {
	a := []string{"--fast-list", "--update", "--use-server-modtime", "--local-no-check-updated",
		"--transfers", "16", "--checkers", "32", "--log-file", logFile, "--log-level", "INFO", "--stats", "0"}
	if dry {
		a = append(a, "--dry-run")
	}
	return a
}

var dateDir = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// expiredBackups selects by folder date, not file age: a backed-up file keeps its old mtime.
func expiredBackups(dirs []string, today time.Time, days int) []string {
	cutoff := today.AddDate(0, 0, -days).Format("2006-01-02")
	var out []string
	for _, d := range dirs {
		d = strings.TrimSuffix(strings.TrimSpace(d), "/")
		if dateDir.MatchString(d) && d < cutoff {
			out = append(out, d)
		}
	}
	return out
}

// keyGuardFails: the mirror has data but the crypt remote shows nothing, so the key is wrong.
// waitDelay bounds how long Wait blocks on pipes a grandchild still holds after the deadline.
const waitDelay = 10 * time.Second

func keyGuardFails(rawListing, plainListing []byte) bool {
	return len(bytes.TrimSpace(rawListing)) > 0 && len(bytes.TrimSpace(plainListing)) == 0
}

// obscure writes exactly the bytes of plain to stdin (a BOM or newline would change the crypt key,
// seen 2026-11-29) so the secret stays out of the process list.
func obscure(ctx context.Context, rclone, plain string) (string, error) {
	cmd := exec.CommandContext(ctx, rclone, "obscure", "-")
	cmd.Stdin = bytes.NewReader([]byte(plain))
	cmd.WaitDelay = waitDelay
	out, err := cmd.Output()
	o := strings.TrimSpace(string(out))
	if err != nil || o == "" {
		return "", errors.New("rclone obscure failed")
	}
	return o, nil
}

func appendLine(path, line string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(line + "\n")
	return err
}

func stamp(t time.Time) string { return t.Format("2006-01-02T15:04:05") }

// Run returns rclone's last non-zero sync exit code (0 = ok) or 3 when the key guard aborts.
// err is only for setup failures.
func Run(ctx context.Context, cfg config.Config, run secrets.Runner, opt Options) (int, error) {
	m := cfg.Mirror
	if m == nil {
		return 0, errors.New("mirror is not configured")
	}
	if err := os.MkdirAll(cfg.LogDir, 0o755); err != nil {
		return 0, fmt.Errorf("create log dir: %w", err)
	}
	for _, set := range m.Sets {
		if _, err := os.Stat(set.Filter); err != nil {
			return 0, fmt.Errorf("filter file of set %s: %w", set.Name, err)
		}
	}
	now := time.Now()
	today := opt.Today
	if today.IsZero() {
		today = now
	}
	day := today.Format("2006-01-02")
	dayLog := filepath.Join(cfg.LogDir, "mirror-"+day+".log")
	runsLog := filepath.Join(cfg.LogDir, "mirror-runs.log")

	rclone, err := secrets.FindExe("rclone", "rclone.exe")
	if err != nil {
		return 0, err
	}
	s, err := secrets.List(ctx, run, cfg.BWSTokenFile, cfg.BWSServer, cfg.BWSProject)
	if err != nil {
		return 0, err
	}
	if err := requireSecrets(m, s); err != nil {
		return 0, err
	}
	salt := testSalt(s[m.CryptSaltSecret], opt.DryRun)
	pass, err := obscure(ctx, rclone, s[m.CryptPasswordSecret])
	if err != nil {
		return 0, err
	}
	obsSalt, err := obscure(ctx, rclone, salt)
	if err != nil {
		return 0, err
	}
	env := append(os.Environ(), rcloneEnv(m, s, pass, obsSalt)...)
	s = nil

	rc := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, rclone, args...)
		cmd.Env = env
		cmd.WaitDelay = waitDelay
		return cmd.Output() // stderr is discarded like 2>$null; sync output goes to --log-file
	}

	// Listing errors are ignored on purpose, like the script: only the outputs are compared.
	raw, _ := rc("lsf", "r2:"+m.BucketPath, "--max-depth", "1")
	plain, _ := rc("lsf", "crypt:", "--max-depth", "1")
	if keyGuardFails(raw, plain) {
		if err := appendLine(runsLog, stamp(time.Now())+" mirror ABORT: crypt key does not decrypt existing mirror"); err != nil {
			return abortRC, fmt.Errorf("write runs log: %w", err)
		}
		return abortRC, nil
	}

	code := 0
	start := time.Now()
	for _, set := range m.Sets {
		args := append([]string{"sync", set.Source, "crypt:" + set.Name, "--filter-from", set.Filter,
			"--backup-dir", "crypt:backup/" + set.Name + "/" + day}, commonArgs(dayLog, opt.DryRun)...)
		if _, err := rc(args...); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			} else {
				code = 1
			}
		}
	}

	if !opt.DryRun {
		for _, set := range m.Sets {
			out, _ := rc("lsf", "--dirs-only", "crypt:backup/"+set.Name)
			for _, d := range expiredBackups(strings.Split(string(out), "\n"), today, m.RetentionDays) {
				rc("purge", "crypt:backup/"+set.Name+"/"+d, "--log-file", dayLog, "--log-level", "INFO")
			}
		}
	}

	kind := "run"
	if opt.DryRun {
		kind = "dry-run"
	}
	line := fmt.Sprintf("%s mirror %s rc=%d took=%ds", stamp(time.Now()), kind, code, int(time.Since(start).Seconds()))
	if err := appendLine(runsLog, line); err != nil {
		return code, fmt.Errorf("write runs log: %w", err)
	}
	return code, nil
}
