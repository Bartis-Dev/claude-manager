//go:build !windows

package server

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// The server leaves a grandchild behind; ending the server must end the whole group.
func TestKillEndsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	script := filepath.Join(dir, "fake-claude")
	body := "#!/bin/sh\nsleep 300 &\necho $! > " + pidFile + "\nwait\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	p, err := ClaudeStarter{Exe: script, Projects: dir, LogDir: dir}.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var child int
	for i := 0; i < 200 && child == 0; i++ {
		if b, err := os.ReadFile(pidFile); err == nil {
			child, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if child == 0 {
		t.Fatal("child did not start")
	}
	exited := make(chan error, 1)
	go func() { exited <- p.Wait() }()
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("server did not exit")
	}
	for i := 0; i < 200 && alive(child); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if alive(child) {
		syscall.Kill(child, syscall.SIGKILL)
		t.Fatal("grandchild survived")
	}
}

func TestParsePS(t *testing.T) {
	got := parsePS("  12 claude remote-control --name manager\n 345 /bin/sh -c x\nbad line\n")
	if len(got) != 2 || got[0].PID != 12 || !IsServerCmd(got[0].Cmdline, "manager") || got[1].PID != 345 {
		t.Errorf("%+v", got)
	}
}
