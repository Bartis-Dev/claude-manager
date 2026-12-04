package install

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	serviceName  = "claude-manager.service"
	launchdLabel = "claude-manager"
)

// Runner runs one external command; it is injected so tests can check the exact calls.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// unixEnv is everything the Linux and macOS install steps read from the machine.
type unixEnv struct {
	Home, User, Self string
	Getenv           func(string) string
	UID              int
	Run              Runner
	Out              io.Writer
}

func (e unixEnv) run(ctx context.Context, name string, args ...string) error {
	out, err := e.Run(ctx, name, args...)
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// copyBinary puts self at dst atomically; a no-op when self already is dst.
func copyBinary(self, dst string) error {
	if a, err := os.Stat(self); err == nil {
		if b, err := os.Stat(dst); err == nil && os.SameFile(a, b) {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(dst), err)
	}
	in, err := os.Open(self)
	if err != nil {
		return fmt.Errorf("open executable: %w", err)
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return fmt.Errorf("copy executable: %w", err)
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("copy executable: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("install executable: %w", err)
	}
	return nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func remove(p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// ---- Linux: systemd user unit ----

func linuxBin(home string) string { return filepath.Join(home, ".local", "bin", "claude-manager") }

func unitPath(e unixEnv) string {
	cfg := e.Getenv("XDG_CONFIG_HOME")
	if cfg == "" {
		cfg = filepath.Join(e.Home, ".config")
	}
	return filepath.Join(cfg, "systemd", "user", serviceName)
}

// sdQuote quotes for a systemd unit: specifiers (%) and, in command lines, variables ($) are expanded.
func sdQuote(s string, command bool) string {
	s = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`).Replace(s)
	if command {
		s = strings.ReplaceAll(s, "$", "$$")
	}
	return `"` + s + `"`
}

// SystemdUnit keeps claude-manager running; Restart=always is also what restarts it after a self-update.
// The unit gets the installer's PATH so it finds `claude` (a user manager's own PATH is minimal).
func SystemdUnit(exe, pathEnv string) string {
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=claude-manager (keeps a Claude Code Remote Control server running)\n\n[Service]\n")
	fmt.Fprintf(&b, "ExecStart=%s run\n", sdQuote(exe, true))
	b.WriteString("Restart=always\nRestartSec=10\n")
	if pathEnv != "" {
		fmt.Fprintf(&b, "Environment=%s\n", sdQuote("PATH="+pathEnv, false))
	}
	b.WriteString("\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

func installLinux(ctx context.Context, e unixEnv) error {
	dst := linuxBin(e.Home)
	if err := copyBinary(e.Self, dst); err != nil {
		return err
	}
	up := unitPath(e)
	reinstall := exists(up)
	if err := os.MkdirAll(filepath.Dir(up), 0o755); err != nil {
		return fmt.Errorf("create unit dir: %w", err)
	}
	if err := os.WriteFile(up, []byte(SystemdUnit(dst, e.Getenv("PATH"))), 0o644); err != nil {
		return fmt.Errorf("write unit: %w", err)
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "--now", serviceName}} {
		if err := e.run(ctx, "systemctl", append([]string{"--user"}, args...)...); err != nil {
			return fmt.Errorf("%w (is a systemd user session available?)", err)
		}
	}
	if reinstall { // enable --now does not restart a running unit onto the new binary
		if err := e.run(ctx, "systemctl", "--user", "restart", serviceName); err != nil {
			return err
		}
	}
	fmt.Fprintf(e.Out, "Installed %s and started %s.\n", dst, serviceName)
	if out, err := e.Run(ctx, "loginctl", "show-user", e.User, "-p", "Linger"); err != nil || !strings.Contains(string(out), "Linger=yes") {
		fmt.Fprintf(e.Out, "On a headless server the service stops when you log out. Keep it running with:\n  sudo loginctl enable-linger %s\n", e.User)
	}
	if !strings.Contains(":"+e.Getenv("PATH")+":", ":"+filepath.Dir(dst)+":") {
		fmt.Fprintf(e.Out, "Note: %s is not on your PATH; call %s by its full path.\n", filepath.Dir(dst), "claude-manager")
	}
	return nil
}

func uninstallLinux(ctx context.Context, e unixEnv) error {
	if err := e.run(ctx, "systemctl", "--user", "disable", "--now", serviceName); err != nil {
		fmt.Fprintf(e.Out, "warning: %v\n", err) // not installed or no user session; carry on removing files
	}
	if err := remove(unitPath(e)); err != nil {
		return fmt.Errorf("remove unit: %w", err)
	}
	if err := e.run(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
		fmt.Fprintf(e.Out, "warning: %v\n", err)
	}
	if err := remove(linuxBin(e.Home)); err != nil {
		return fmt.Errorf("remove executable: %w", err)
	}
	fmt.Fprintln(e.Out, "Uninstalled. Config, state and logs were left in place.")
	return nil
}

// ---- macOS: launchd LaunchAgent ----

func darwinBin(home string) string {
	return filepath.Join(home, "Library", "Application Support", "claude-manager", "bin", "claude-manager")
}

func plistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
}

func xmlEsc(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// LaunchdPlist is the LaunchAgent: started at login, restarted on every exit (also after a self-update).
func LaunchdPlist(exe, pathEnv, logFile string) string {
	env := ""
	if pathEnv != "" {
		env = fmt.Sprintf("\t<key>EnvironmentVariables</key>\n\t<dict>\n\t\t<key>PATH</key>\n\t\t<string>%s</string>\n\t</dict>\n", xmlEsc(pathEnv))
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%[1]s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%[2]s</string>
		<string>run</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>10</integer>
	<key>StandardOutPath</key>
	<string>%[3]s</string>
	<key>StandardErrorPath</key>
	<string>%[3]s</string>
%[4]s</dict>
</plist>
`, launchdLabel, xmlEsc(exe), xmlEsc(logFile), env)
}

func installDarwin(ctx context.Context, e unixEnv) error {
	dst := darwinBin(e.Home)
	if err := copyBinary(e.Self, dst); err != nil {
		return err
	}
	logDir := filepath.Join(e.Home, "Library", "Logs", "claude-manager")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return fmt.Errorf("create log dir: %w", err)
	}
	pp := plistPath(e.Home)
	if err := os.MkdirAll(filepath.Dir(pp), 0o755); err != nil {
		return fmt.Errorf("create LaunchAgents dir: %w", err)
	}
	if err := os.WriteFile(pp, []byte(LaunchdPlist(dst, e.Getenv("PATH"), filepath.Join(logDir, "launchd.log"))), 0o644); err != nil {
		return fmt.Errorf("write plist: %w", err)
	}
	domain := fmt.Sprintf("gui/%d", e.UID)
	_ = e.run(ctx, "launchctl", "bootout", domain+"/"+launchdLabel) // loaded by an earlier install; fails when it is not
	if err := e.run(ctx, "launchctl", "bootstrap", domain, pp); err != nil {
		return fmt.Errorf("%w (needs a logged-in macOS user session)", err)
	}
	fmt.Fprintf(e.Out, "Installed %s and loaded LaunchAgent %s.\n", dst, launchdLabel)
	return nil
}

func uninstallDarwin(ctx context.Context, e unixEnv) error {
	if err := e.run(ctx, "launchctl", "bootout", fmt.Sprintf("gui/%d/%s", e.UID, launchdLabel)); err != nil {
		fmt.Fprintf(e.Out, "warning: %v\n", err) // not loaded; carry on removing files
	}
	if err := remove(plistPath(e.Home)); err != nil {
		return fmt.Errorf("remove plist: %w", err)
	}
	if err := remove(darwinBin(e.Home)); err != nil {
		return fmt.Errorf("remove executable: %w", err)
	}
	fmt.Fprintln(e.Out, "Uninstalled. Config, state and logs were left in place.")
	return nil
}
