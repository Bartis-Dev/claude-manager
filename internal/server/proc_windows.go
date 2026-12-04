//go:build windows

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type jobProc struct {
	cmd    *exec.Cmd
	job    windows.Handle
	files  []*os.File
	mu     sync.Mutex
	closed bool // job handle closed; Kill must not touch it (the handle value could be reused)
}

func (p *jobProc) Wait() error {
	err := p.cmd.Wait()
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		windows.CloseHandle(p.job) // KILL_ON_JOB_CLOSE reaps any leftover children
	}
	p.mu.Unlock()
	for _, f := range p.files {
		f.Close()
	}
	return err
}

func (p *jobProc) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	return windows.TerminateJobObject(p.job, 1)
}

func (s ClaudeStarter) Start(context.Context) (Proc, error) {
	if err := os.MkdirAll(s.LogDir, 0o755); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	var files []*os.File
	closeAll := func() {
		for _, f := range files {
			f.Close()
		}
	}
	// Truncated per start, like the old script.
	for _, n := range []string{"remote-control.out.log", "remote-control.err.log"} {
		f, err := os.Create(filepath.Join(s.LogDir, n))
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("open %s: %w", n, err)
		}
		files = append(files, f)
	}

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("create job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		closeAll()
		return nil, fmt.Errorf("set job limits: %w", err)
	}

	cmd := exec.Command(s.Exe, serverArgs...)
	cmd.Dir = s.Projects
	cmd.Stdout, cmd.Stderr = files[0], files[1]
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Start(); err != nil {
		windows.CloseHandle(job)
		closeAll()
		return nil, fmt.Errorf("start %s: %w", s.Exe, err)
	}
	// Assigned after Start: os/exec exposes no thread handle for CREATE_SUSPENDED, so a
	// child spawned in the first microseconds could escape the job. Accepted.
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err == nil {
		err = windows.AssignProcessToJobObject(job, h)
		windows.CloseHandle(h)
	}
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		windows.CloseHandle(job)
		closeAll()
		return nil, fmt.Errorf("assign to job object: %w", err)
	}
	return &jobProc{cmd: cmd, job: job, files: files}, nil
}

// ListProcs lists the processes with the given image name (e.g. "claude.exe") and their command lines.
func ListProcs(image string) ([]ProcInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), scanTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command",
		fmt.Sprintf(`Get-CimInstance Win32_Process -Filter "Name='%s'" | Select-Object ProcessId,CommandLine | ConvertTo-Json`, image))
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	out = []byte(strings.TrimSpace(string(out)))
	if len(out) == 0 {
		return nil, nil
	}
	if out[0] == '{' { // ConvertTo-Json emits a bare object for a single result
		out = append(append([]byte{'['}, out...), ']')
	}
	var rows []struct {
		ProcessId   int
		CommandLine string
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, fmt.Errorf("parse process list: %w", err)
	}
	list := make([]ProcInfo, len(rows))
	for i, r := range rows {
		list[i] = ProcInfo{r.ProcessId, r.CommandLine}
	}
	return list, nil
}

func killPID(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
