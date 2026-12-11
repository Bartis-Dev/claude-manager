// Package install registers claude-manager as the logon task and retires the old scripts.
package install

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"log/slog"
	"time"
	"unicode/utf16"

	"github.com/Bartis-Dev/claude-manager/internal/server"
)

const (
	taskName       = "claude-manager"
	finishTaskName = "claude-manager install-finish"
)

func esc(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// TaskXML is the task definition. Task Scheduler does not restart an action that exits
// non-zero, so a 1-minute repeating TimeTrigger with IgnoreNew is what revives us.
func TaskXML(exe, user string, start time.Time) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.4" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <Triggers>
    <LogonTrigger>
      <Enabled>true</Enabled>
      <UserId>%[2]s</UserId>
    </LogonTrigger>
    <TimeTrigger>
      <StartBoundary>%[3]s</StartBoundary>
      <Enabled>true</Enabled>
      <Repetition>
        <Interval>PT1M</Interval>
        <StopAtDurationEnd>false</StopAtDurationEnd>
      </Repetition>
    </TimeTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>%[2]s</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>HighestAvailable</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <StartWhenAvailable>true</StartWhenAvailable>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <RestartOnFailure>
      <Interval>PT1M</Interval>
      <Count>999</Count>
    </RestartOnFailure>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>conhost.exe</Command>
      <Arguments>--headless "%[1]s" run</Arguments>
    </Exec>
  </Actions>
</Task>
`, esc(exe), esc(user), start.Format("2006-01-02T15:04:05"))
}

// utf16le is the encoding schtasks expects for /XML files (with BOM).
func utf16le(s string) []byte {
	b := []byte{0xFF, 0xFE}
	for _, u := range utf16.Encode([]rune(s)) {
		b = append(b, byte(u), byte(u>>8))
	}
	return b
}

// FinishTaskXML is the on-demand task that runs `install --finish` outside the chat's process tree.
func FinishTaskXML(exe, user string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.4" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <Principals>
    <Principal id="Author">
      <UserId>%[2]s</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>HighestAvailable</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT10M</ExecutionTimeLimit>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>conhost.exe</Command>
      <Arguments>--headless "%[1]s" install --finish</Arguments>
    </Exec>
  </Actions>
</Task>
`, esc(exe), esc(user))
}

// deps are the side effects of Finish, injectable for tests.
type deps struct {
	schtasks func(ctx context.Context, args ...string) error
	self     int // our own PID: Finish runs as claude-manager.exe too
	list     func(image string) ([]server.ProcInfo, error)
	kill     func(pid int) error
}

// serverPIDs matches the Remote Control servers started by claude-manager.
func serverPIDs(list []server.ProcInfo) []int {
	var pids []int
	for _, p := range list {
		if server.IsServerCmd(p.Cmdline, "manager") {
			pids = append(pids, p.PID)
		}
	}
	return pids
}

// finish ends the running server so the new task starts a clean one, then starts the task.
func finish(ctx context.Context, d deps, log *slog.Logger) error {
	// The old manager must go too: with IgnoreNew, /Run is a no-op while it runs,
	// and it would keep the old binary and run level. Its job object takes its server along.
	if err := d.schtasks(ctx, "/End", "/TN", taskName); err != nil {
		log.Info("end claude-manager task", "err", err) // not running
	}
	mgrs, err := d.list("claude-manager.exe")
	if err != nil {
		log.Error("list processes", "image", "claude-manager.exe", "err", err)
	}
	for _, p := range mgrs {
		if p.PID == d.self {
			continue
		}
		if err := d.kill(p.PID); err != nil {
			log.Warn("kill", "pid", p.PID, "err", err)
		} else {
			log.Info("killed", "image", "claude-manager.exe", "pid", p.PID)
		}
	}
	list, err := d.list("claude.exe")
	if err != nil {
		log.Error("list processes", "image", "claude.exe", "err", err)
	}
	for _, pid := range serverPIDs(list) {
		if err := d.kill(pid); err != nil {
			log.Warn("kill", "pid", pid, "err", err)
		} else {
			log.Info("killed", "image", "claude.exe", "pid", pid)
		}
	}
	if err := d.schtasks(ctx, "/Run", "/TN", taskName); err != nil {
		log.Error("start claude-manager", "err", err)
		return fmt.Errorf("start %s: %w", taskName, err)
	}
	log.Info("started claude-manager task")
	// Last: this process runs under the install-finish task; deleting a running task is fine.
	if err := d.schtasks(ctx, "/Delete", "/TN", finishTaskName, "/F"); err != nil {
		log.Warn("delete install-finish task", "err", err)
	} else {
		log.Info("deleted install-finish task")
	}
	return nil
}
