package secrets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeToken(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestListPassesTokenOnlyInEnv(t *testing.T) {
	var gotEnv, gotArgs []string
	run := func(_ context.Context, env []string, args ...string) ([]byte, error) {
		gotEnv, gotArgs = env, args
		return []byte(`[]`), nil
	}
	if _, err := List(context.Background(), run, writeToken(t, "tok123\r\n"), "https://bw.example", "proj-id"); err != nil {
		t.Fatal(err)
	}
	wantArgs := []string{"--server-url", "https://bw.example", "--output", "json", "secret", "list", "proj-id"}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("args = %v, want %v", gotArgs, wantArgs)
	}
	if !reflect.DeepEqual(gotEnv, []string{"BWS_ACCESS_TOKEN=tok123"}) {
		t.Fatalf("env = %v", gotEnv)
	}
	for _, a := range gotArgs {
		if strings.Contains(a, "tok123") {
			t.Fatal("token leaked into args")
		}
	}
}

func TestListParsesKeys(t *testing.T) {
	run := func(context.Context, []string, ...string) ([]byte, error) {
		return []byte(`[{"key":"a","value":"1"},{"key":"b","value":"2"}]`), nil
	}
	got, err := List(context.Background(), run, writeToken(t, "t"), "https://bw.example", "p")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]string{"a": "1", "b": "2"}) {
		t.Fatalf("got %v", got)
	}
}

func TestListErrorHasNoValues(t *testing.T) {
	run := func(context.Context, []string, ...string) ([]byte, error) {
		return []byte(`[{"key":"a","value":"s3cretvalue"}]`), errors.New("exit status 1: boom")
	}
	_, err := List(context.Background(), run, writeToken(t, "t"), "https://bw.example", "p")
	if err == nil || strings.Contains(err.Error(), "s3cretvalue") {
		t.Fatalf("err = %v", err)
	}

	// Bad JSON must not echo the payload either.
	bad := func(context.Context, []string, ...string) ([]byte, error) {
		return []byte(`{"value":"s3cretvalue"`), nil
	}
	_, err = List(context.Background(), bad, writeToken(t, "t"), "https://bw.example", "p")
	if err == nil || strings.Contains(err.Error(), "s3cretvalue") {
		t.Fatalf("err = %v", err)
	}
}

func TestListMissingTokenFile(t *testing.T) {
	if _, err := List(context.Background(), nil, filepath.Join(t.TempDir(), "nope"), "https://bw.example", "p"); err == nil {
		t.Fatal("want error")
	}
}

// TestMain lets the test binary act as a fake program for ExecRunner.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_PROG") == "1" {
		fmt.Print("s3cretvalue")
		fmt.Fprintln(os.Stderr, "first line")
		fmt.Fprintln(os.Stderr, "last stderr line")
		fmt.Println(os.Getenv("EXTRA"))
		if os.Getenv("FAKE_FAIL") == "1" {
			os.Exit(7)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestExecRunnerErrorHasNoStdout(t *testing.T) {
	exe, _ := os.Executable()
	run := ExecRunner(exe)
	_, err := run(context.Background(), []string{"FAKE_PROG=1", "FAKE_FAIL=1"})
	if err == nil {
		t.Fatal("want error")
	}
	msg := err.Error()
	if strings.Contains(msg, "s3cretvalue") || strings.Contains(msg, "first line") {
		t.Fatalf("leak: %q", msg)
	}
	if !strings.Contains(msg, "exit status 7") || !strings.Contains(msg, "last stderr line") {
		t.Fatalf("missing status/stderr: %q", msg)
	}
}

func TestExecRunnerReturnsStdoutAndAppendsEnv(t *testing.T) {
	exe, _ := os.Executable()
	out, err := ExecRunner(exe)(context.Background(), []string{"FAKE_PROG=1", "EXTRA=hello"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "s3cretvalue") || !strings.Contains(string(out), "hello") {
		t.Fatalf("out = %q", out)
	}
}

func TestFindExeFromPath(t *testing.T) {
	exe, _ := os.Executable()
	t.Setenv("PATH", filepath.Dir(exe))
	got, err := FindExe(filepath.Base(exe), "nomatch")
	if err != nil || got == "" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestFindExeWinGetFallback(t *testing.T) {
	local := t.TempDir()
	dir := filepath.Join(local, "Microsoft", "WinGet", "Packages", "Pkg_1", "sub")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "tool-xyz.exe")
	if err := os.WriteFile(want, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv("LOCALAPPDATA", local)
	got, err := FindExe("tool-xyz", "tool-xyz.exe")
	if err != nil || got != want {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := FindExe("absent-xyz", "absent-xyz.exe"); err == nil {
		t.Fatal("want error")
	}
}

func TestListStripsBOMFromToken(t *testing.T) {
	var gotEnv []string
	run := func(_ context.Context, env []string, _ ...string) ([]byte, error) {
		gotEnv = env
		return []byte(`[]`), nil
	}
	if _, err := List(context.Background(), run, writeToken(t, "\xef\xbb\xbftok123\n"), "https://bw.example", "p"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotEnv, []string{"BWS_ACCESS_TOKEN=tok123"}) {
		t.Fatalf("env = %v", gotEnv)
	}
}
