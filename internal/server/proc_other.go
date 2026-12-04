//go:build !windows

package server

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// termGrace is how long the server may take to exit on SIGTERM before the group gets SIGKILL.
var termGrace = 5 * time.Second

type execProc struct {
	cmd   *exec.Cmd
	files []*os.File

	mu    sync.Mutex
	done  bool        // reaped; the group id may be reused, so never signal it again
	timer *time.Timer // pending SIGKILL escalation
}

func (p *execProc) Wait() error {
	err := p.cmd.Wait()
	p.mu.Lock()
	p.done = true
	if p.timer != nil {
		p.timer.Stop()
	}
	p.mu.Unlock()
	for _, f := range p.files {
		f.Close()
	}
	// The leader is gone; end whatever it left behind in its group (the job object's KILL_ON_JOB_CLOSE).
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	return err
}

// Kill ends the whole process group: SIGTERM first so Claude can close its
// sessions, SIGKILL if it is still there after termGrace.
func (p *execProc) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done {
		return nil
	}
	pgid := p.cmd.Process.Pid
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
		return fmt.Errorf("signal process group: %w", err)
	}
	p.timer = time.AfterFunc(termGrace, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if !p.done {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
	})
	return nil
}

// Start runs the same command as on Windows; its own process group stands in
// for the job object.
func (s ClaudeStarter) Start(context.Context) (Proc, error) {
	if err := os.MkdirAll(s.LogDir, 0o755); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	// Truncated per start, like the old script.
	out, err := os.Create(filepath.Join(s.LogDir, "remote-control.out.log"))
	if err != nil {
		return nil, fmt.Errorf("open out log: %w", err)
	}
	errf, err := os.Create(filepath.Join(s.LogDir, "remote-control.err.log"))
	if err != nil {
		out.Close()
		return nil, fmt.Errorf("open err log: %w", err)
	}
	cmd := exec.Command(s.Exe, serverArgs...)
	cmd.Dir = s.Projects
	cmd.Stdout, cmd.Stderr = out, errf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		out.Close()
		errf.Close()
		return nil, fmt.Errorf("start %s: %w", s.Exe, err)
	}
	return &execProc{cmd: cmd, files: []*os.File{out, errf}}, nil
}

// ListProcs lists this user's processes with their command lines; image is ignored,
// IsServerCmd does the matching.
func ListProcs(string) ([]ProcInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), scanTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-U", strconv.Itoa(os.Getuid()), "-o", "pid=,args=")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	return parsePS(string(out)), nil
}

func parsePS(out string) []ProcInfo {
	var list []ProcInfo
	for _, l := range strings.Split(out, "\n") {
		pid, args, ok := strings.Cut(strings.TrimSpace(l), " ")
		n, err := strconv.Atoi(pid)
		if ok && err == nil {
			list = append(list, ProcInfo{n, strings.TrimSpace(args)})
		}
	}
	return list
}

// killPID ends a stray server with its group when it leads one, else just the process.
func killPID(pid int) error {
	if err := syscall.Kill(-pid, syscall.SIGKILL); err == nil {
		return nil
	}
	return syscall.Kill(pid, syscall.SIGKILL)
}
