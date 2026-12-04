package mirror

import (
	"bytes"
	"context"
	"encoding/hex"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Bartis-Dev/claude-manager/internal/config"
)

func TestMain(m *testing.M) {
	if os.Getenv("FAKE_RCLONE") == "1" {
		b := new(bytes.Buffer)
		b.ReadFrom(os.Stdin)
		os.Stdout.WriteString(hex.EncodeToString(b.Bytes()))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

var testMirror = &config.Mirror{
	AccountIDSecret: "acct", AccessKeyIDSecret: "akid", SecretAccessKeySecret: "sak",
	CryptPasswordSecret: "pass", CryptSaltSecret: "salt", BucketPath: "bkt/pre",
}

func TestRcloneEnvHasNoSecretInArgs(t *testing.T) {
	s := map[string]string{"akid": "AKID9", "sak": "SAK9", "acct": "ACC9", "pass": "RAWPASS9", "salt": "RAWSALT9"}
	env := rcloneEnv(testMirror, s, "OBSPASS9", "OBSSALT9")
	joined := strings.Join(env, "\n")
	for _, v := range []string{"AKID9", "SAK9", "ACC9", "OBSPASS9", "OBSSALT9"} {
		if !strings.Contains(joined, v) {
			t.Fatalf("%s missing from env", v)
		}
	}
	for _, want := range []string{
		"RCLONE_CONFIG_R2_TYPE=s3", "RCLONE_CONFIG_R2_PROVIDER=Cloudflare",
		"RCLONE_CONFIG_R2_ENDPOINT=https://ACC9.r2.cloudflarestorage.com",
		"RCLONE_CONFIG_R2_NO_CHECK_BUCKET=true", "RCLONE_CONFIG_CRYPT_TYPE=crypt",
		"RCLONE_CONFIG_CRYPT_REMOTE=r2:bkt/pre",
		"RCLONE_CONFIG_CRYPT_PASSWORD=OBSPASS9", "RCLONE_CONFIG_CRYPT_PASSWORD2=OBSSALT9",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q", want)
		}
	}
	a := strings.Join(commonArgs("/l", false), " ")
	for _, v := range []string{"AKID9", "SAK9", "ACC9", "RAWPASS9", "RAWSALT9", "OBSPASS9", "OBSSALT9"} {
		if strings.Contains(a, v) {
			t.Fatalf("secret %s in args", v)
		}
	}
}

func TestRequireSecrets(t *testing.T) {
	full := func() map[string]string {
		m := map[string]string{}
		for _, k := range requiredSecrets(testMirror) {
			m[k] = "VALUE9"
		}
		return m
	}
	if err := requireSecrets(testMirror, full()); err != nil {
		t.Fatal(err)
	}
	for _, k := range requiredSecrets(testMirror) {
		for _, mutate := range []func(map[string]string){
			func(m map[string]string) { delete(m, k) },
			func(m map[string]string) { m[k] = "" },
		} {
			m := full()
			mutate(m)
			err := requireSecrets(testMirror, m)
			if err == nil || !strings.Contains(err.Error(), k) || strings.Contains(err.Error(), "VALUE9") {
				t.Fatalf("%s: err = %v", k, err)
			}
		}
	}
}

func TestWrongSaltOnlyInDryRun(t *testing.T) {
	t.Setenv("CM_TEST_WRONG_SALT", "1")
	if got := testSalt("s", false); got != "s" {
		t.Fatalf("real run got %q", got)
	}
	if got := testSalt("s", true); got != "sx" {
		t.Fatalf("dry run got %q", got)
	}
	t.Setenv("CM_TEST_WRONG_SALT", "")
	if got := testSalt("s", true); got != "s" {
		t.Fatalf("unset got %q", got)
	}
}

func TestCommonArgsExact(t *testing.T) {
	want := []string{"--fast-list", "--update", "--use-server-modtime", "--local-no-check-updated",
		"--transfers", "16", "--checkers", "32", "--log-file", "f.log", "--log-level", "INFO", "--stats", "0"}
	if got := commonArgs("f.log", false); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if got := commonArgs("f.log", true); !reflect.DeepEqual(got, append(want, "--dry-run")) {
		t.Fatalf("dry got %v", got)
	}
}

func TestExpiredBackups(t *testing.T) {
	today := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	got := expiredBackups([]string{"2026-10-01/", "2026-11-20/", "notes/"}, today, 30)
	if !reflect.DeepEqual(got, []string{"2026-10-01"}) {
		t.Fatalf("got %v", got)
	}
}

func TestKeyGuard(t *testing.T) {
	for _, c := range []struct {
		raw, plain string
		want       bool
	}{{"abc\n", "", true}, {"abc\n", "x/\n", false}, {"", "", false}, {"\n", "", false}} {
		if got := keyGuardFails([]byte(c.raw), []byte(c.plain)); got != c.want {
			t.Fatalf("%q/%q = %v", c.raw, c.plain, got)
		}
	}
}

func TestObscureWritesExactBytes(t *testing.T) {
	exe, _ := os.Executable()
	t.Setenv("FAKE_RCLONE", "1")
	got, err := obscure(context.Background(), exe, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if got != hex.EncodeToString([]byte("pw")) {
		t.Fatalf("stdin hex = %q", got)
	}
}
