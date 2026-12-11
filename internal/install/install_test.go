package install

import (
	"context"
	"encoding/xml"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/Bartis-Dev/claude-manager/internal/server"
)

func TestTaskXML(t *testing.T) {
	x := TaskXML(`C:\Users\A&B\claude-manager.exe`, `PC-x-user`, time.Date(2026, 12, 2, 9, 5, 7, 0, time.Local))
	dec := xml.NewDecoder(strings.NewReader(x))
	// The string is UTF-8 until it is written out as UTF-16, so pass the declared charset through.
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	if err := dec.Decode(new(struct{})); err != nil {
		t.Fatalf("not well-formed: %v", err)
	}
	for _, want := range []string{
		`version="1.4"`,
		`<LogonTrigger>`, `<UserId>PC-x-user</UserId>`,
		`<TimeTrigger>`, `<StartBoundary>2026-12-02T09:05:07</StartBoundary>`,
		`<Interval>PT1M</Interval>`, `<StopAtDurationEnd>false</StopAtDurationEnd>`,
		`<LogonType>InteractiveToken</LogonType>`, `<RunLevel>HighestAvailable</RunLevel>`,
		`<MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>`,
		`<DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>`,
		`<StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>`,
		`<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>`,
		`<RestartOnFailure>`, `<Count>999</Count>`,
		`<StartWhenAvailable>true</StartWhenAvailable>`,
		`<Command>conhost.exe</Command>`,
		`<Arguments>--headless "C:\Users\A&amp;B\claude-manager.exe" run</Arguments>`,
	} {
		if !strings.Contains(x, want) {
			t.Errorf("missing %s", want)
		}
	}
}

type fake struct{ calls []string }

func (f *fake) deps(cl []server.ProcInfo) deps {
	return deps{
		schtasks: func(_ context.Context, args ...string) error {
			f.calls = append(f.calls, "schtasks "+strings.Join(args, " "))
			return nil
		},
		self: 7,
		list: func(image string) ([]server.ProcInfo, error) {
			f.calls = append(f.calls, "list "+image)
			if image == "claude-manager.exe" {
				return []server.ProcInfo{{PID: 6}, {PID: 7}}, nil
			}
			return cl, nil
		},
		kill: func(pid int) error {
			f.calls = append(f.calls, "kill "+string(rune('0'+pid)))
			return nil
		},
	}
}

func TestFinishOrder(t *testing.T) {
	f := &fake{}
	d := f.deps([]server.ProcInfo{{PID: 3, Cmdline: `claude.exe remote-control --name other`}, {PID: 4, Cmdline: `claude.exe --resume`}, {PID: 5, Cmdline: `claude.exe remote-control --spawn same-dir --name manager`}})
	if err := finish(context.Background(), d, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"schtasks /End /TN claude-manager",
		"list claude-manager.exe", "kill 6",
		"list claude.exe", "kill 5",
		"schtasks /Run /TN claude-manager",
		"schtasks /Delete /TN claude-manager install-finish /F",
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("got\n%q\nwant\n%q", f.calls, want)
	}
}

func TestMatching(t *testing.T) {
	got := serverPIDs([]server.ProcInfo{
		{PID: 1, Cmdline: "claude.exe remote-control --name=manager"}, {PID: 2, Cmdline: "claude.exe remote-control --name other"},
		{PID: 3, Cmdline: "claude.exe --name manager"}, {PID: 4, Cmdline: "claude.exe remote-control --name manager"},
	})
	if !reflect.DeepEqual(got, []int{1, 4}) {
		t.Fatal(got)
	}
}

func TestFinishTaskXML(t *testing.T) {
	x := FinishTaskXML(`C:\x\cm.exe`, `PC-x-user`)
	dec := xml.NewDecoder(strings.NewReader(x))
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	if err := dec.Decode(new(struct{})); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`<Arguments>--headless "C:\x\cm.exe" install --finish</Arguments>`,
		`<Command>conhost.exe</Command>`, `<ExecutionTimeLimit>PT10M</ExecutionTimeLimit>`, `IgnoreNew`} {
		if !strings.Contains(x, want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(x, "Trigger") || strings.Contains(x, "Repetition") {
		t.Error("must not have triggers")
	}
}

func TestUTF16LE(t *testing.T) {
	const in = "a\u00e4\u20ac\U0001F600"
	b := utf16le(in)
	if b[0] != 0xFF || b[1] != 0xFE {
		t.Fatal("no BOM")
	}
	u := make([]uint16, 0, len(b)/2)
	for i := 2; i < len(b); i += 2 {
		u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
	}
	if got := string(utf16.Decode(u)); got != in {
		t.Fatalf("got %q", got)
	}
}
