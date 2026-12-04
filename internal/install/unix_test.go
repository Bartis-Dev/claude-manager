package install

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type calls struct {
	list []string
	fail map[string]error // keyed by the full command line
	out  map[string]string
}

func (c *calls) run(_ context.Context, name string, args ...string) ([]byte, error) {
	line := name + " " + strings.Join(args, " ")
	c.list = append(c.list, line)
	return []byte(c.out[line]), c.fail[line]
}

func testEnv(t *testing.T, c *calls) (unixEnv, *bytes.Buffer) {
	t.Helper()
	home := t.TempDir()
	self := filepath.Join(t.TempDir(), "claude-manager")
	if err := os.WriteFile(self, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	return unixEnv{
		Home: home, User: "alice", Self: self, UID: 501, Run: c.run, Out: &out,
		Getenv: func(k string) string {
			if k == "PATH" {
				return "/opt/npm/bin:/usr/bin"
			}
			return ""
		},
	}, &out
}

func equal(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestInstallLinux(t *testing.T) {
	c := &calls{out: map[string]string{"loginctl show-user alice -p Linger": "Linger=no\n"}}
	e, out := testEnv(t, c)
	if err := installLinux(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(e.Home, ".local", "bin", "claude-manager")
	if b, err := os.ReadFile(bin); err != nil || string(b) != "binary" {
		t.Errorf("binary not copied: %v", err)
	}
	if fi, _ := os.Stat(bin); runtime.GOOS != "windows" && fi.Mode()&0o111 == 0 {
		t.Error("binary not executable")
	}
	unit, err := os.ReadFile(filepath.Join(e.Home, ".config", "systemd", "user", "claude-manager.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ExecStart=" + sdQuote(bin, true) + " run", "Restart=always", `Environment="PATH=/opt/npm/bin:/usr/bin"`, "WantedBy=default.target"} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	equal(t, c.list, []string{
		"systemctl --user daemon-reload",
		"systemctl --user enable --now claude-manager.service",
		"loginctl show-user alice -p Linger",
	})
	if !strings.Contains(out.String(), "sudo loginctl enable-linger alice") {
		t.Errorf("no linger hint:\n%s", out)
	}
}

func TestInstallLinuxReinstallRestartsAndSkipsLingerHint(t *testing.T) {
	c := &calls{out: map[string]string{"loginctl show-user alice -p Linger": "Linger=yes\n"}}
	e, out := testEnv(t, c)
	if err := installLinux(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	c.list = nil
	out.Reset()
	if err := installLinux(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	equal(t, c.list, []string{
		"systemctl --user daemon-reload",
		"systemctl --user enable --now claude-manager.service",
		"systemctl --user restart claude-manager.service",
		"loginctl show-user alice -p Linger",
	})
	if strings.Contains(out.String(), "enable-linger") {
		t.Errorf("linger hint shown although linger is on:\n%s", out)
	}
}

func TestInstallLinuxHonoursXDGConfigHome(t *testing.T) {
	c := &calls{}
	e, _ := testEnv(t, c)
	xdg := t.TempDir()
	base := e.Getenv
	e.Getenv = func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdg
		}
		return base(k)
	}
	if err := installLinux(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(xdg, "systemd", "user", "claude-manager.service")); err != nil {
		t.Error(err)
	}
}

func TestInstallLinuxSystemctlFailure(t *testing.T) {
	c := &calls{fail: map[string]error{"systemctl --user daemon-reload": errors.New("no bus")}}
	e, _ := testEnv(t, c)
	if err := installLinux(context.Background(), e); err == nil || !strings.Contains(err.Error(), "systemd user session") {
		t.Errorf("err = %v", err)
	}
}

func TestUninstallLinux(t *testing.T) {
	c := &calls{}
	e, _ := testEnv(t, c)
	if err := installLinux(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	c.list = nil
	if err := uninstallLinux(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	equal(t, c.list, []string{
		"systemctl --user disable --now claude-manager.service",
		"systemctl --user daemon-reload",
	})
	for _, p := range []string{unitPath(e), linuxBin(e.Home)} {
		if exists(p) {
			t.Errorf("%s still exists", p)
		}
	}
}

func TestSystemdQuoting(t *testing.T) {
	u := SystemdUnit(`/home/a b/100%/$x`, "")
	if !strings.Contains(u, `ExecStart="/home/a b/100%%/$$x" run`) || strings.Contains(u, "Environment=") {
		t.Errorf("unit:\n%s", u)
	}
}

func TestInstallDarwin(t *testing.T) {
	c := &calls{}
	e, _ := testEnv(t, c)
	if err := installDarwin(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(e.Home, "Library", "Application Support", "claude-manager", "bin", "claude-manager")
	if b, err := os.ReadFile(bin); err != nil || string(b) != "binary" {
		t.Errorf("binary not copied: %v", err)
	}
	pp := filepath.Join(e.Home, "Library", "LaunchAgents", "claude-manager.plist")
	plist, err := os.ReadFile(pp)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<string>claude-manager</string>", "<string>" + bin + "</string>", "<string>run</string>",
		"<key>RunAtLoad</key>\n\t<true/>", "<key>KeepAlive</key>\n\t<true/>", "<string>/opt/npm/bin:/usr/bin</string>",
		filepath.Join(e.Home, "Library", "Logs", "claude-manager", "launchd.log")} {
		if !strings.Contains(string(plist), want) {
			t.Errorf("plist lacks %q:\n%s", want, plist)
		}
	}
	equal(t, c.list, []string{
		"launchctl bootout gui/501/claude-manager",
		"launchctl bootstrap gui/501 " + pp,
	})
}

func TestUninstallDarwin(t *testing.T) {
	c := &calls{}
	e, _ := testEnv(t, c)
	if err := installDarwin(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	c.list = nil
	if err := uninstallDarwin(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	equal(t, c.list, []string{"launchctl bootout gui/501/claude-manager"})
	for _, p := range []string{plistPath(e.Home), darwinBin(e.Home)} {
		if exists(p) {
			t.Errorf("%s still exists", p)
		}
	}
}

func TestPlistEscapesXML(t *testing.T) {
	p := LaunchdPlist("/a&b/claude-manager", "/x<y", "/l.log")
	if !strings.Contains(p, "/a&amp;b/") || !strings.Contains(p, "/x&lt;y") {
		t.Errorf("not escaped:\n%s", p)
	}
}

func TestCopyBinaryNoopWhenSame(t *testing.T) {
	f := filepath.Join(t.TempDir(), "x")
	os.WriteFile(f, []byte("a"), 0o755)
	if err := copyBinary(f, f); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f); string(b) != "a" {
		t.Error("file changed")
	}
}
