package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsServerCmd(t *testing.T) {
	cases := []struct {
		cmd  string
		want bool
	}{
		{`claude.exe remote-control --spawn same-dir --name manager`, true},
		{`claude.exe remote-control --spawn same-dir --chrome --name manager`, true},
		{`claude.exe remote-control --name=manager`, true},
		{`claude.exe remote-control --name hub`, true},
		{`claude.exe remote-control --name=hub`, true},
		{`claude.exe remote-control --name other`, false},
		{`claude.exe --name hub`, false},
		{`claude.exe --session-id x`, false},
		{`claude.exe remote-control --name`, false},
	}
	for _, c := range cases {
		if got := IsServerCmd(c.cmd, "manager", "hub"); got != c.want {
			t.Errorf("%q: got %v want %v", c.cmd, got, c.want)
		}
	}
	if IsServerCmd(`claude.exe remote-control --name hub`, "manager") {
		t.Error("hub must not match manager only")
	}
}

func TestStrayPIDs(t *testing.T) {
	got := strayPIDs([]ProcInfo{
		{1, `claude.exe remote-control --name manager`},
		{2, `claude.exe --session-id x`},
		{3, `claude.exe remote-control --name other`},
		{4, `claude.exe remote-control --spawn same-dir --name=manager`},
	})
	if len(got) != 2 || got[0] != 1 || got[1] != 4 {
		t.Fatalf("got %v", got)
	}
}

type fakeProc struct {
	done   chan struct{}
	once   sync.Once
	killed bool
	mu     sync.Mutex
}

func (p *fakeProc) Wait() error { <-p.done; return nil }
func (p *fakeProc) Kill() error {
	p.mu.Lock()
	p.killed = true
	p.mu.Unlock()
	p.exit()
	return nil
}
func (p *fakeProc) exit() { p.once.Do(func() { close(p.done) }) }

type fakeStarter struct {
	started chan *fakeProc
	err     error
	calls   atomic.Int32
}

func (s *fakeStarter) Start(context.Context) (Proc, error) {
	s.calls.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	p := &fakeProc{done: make(chan struct{})}
	s.started <- p
	return p, nil
}

func next(t *testing.T, s *fakeStarter) *fakeProc {
	t.Helper()
	select {
	case p := <-s.started:
		return p
	case <-time.After(2 * time.Second):
		t.Fatal("no start")
		return nil
	}
}

func run(ctx context.Context, s Starter, restart chan struct{}, hook func(context.Context) error) <-chan struct{} {
	d := make(chan struct{})
	go func() { Supervise(ctx, s, 10*time.Millisecond, restart, hook); close(d) }()
	return d
}

func TestSuperviseRestartsAfterExit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &fakeStarter{started: make(chan *fakeProc, 4)}
	d := run(ctx, s, nil, nil)
	p := next(t, s)
	p.exit()
	next(t, s)
	cancel()
	<-d
}

func TestSuperviseRestartSignal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &fakeStarter{started: make(chan *fakeProc, 4)}
	restart := make(chan struct{}, 1)
	hooks := 0
	d := run(ctx, s, restart, func(context.Context) error { hooks++; return nil })
	p := next(t, s)
	restart <- struct{}{}
	next(t, s)
	p.mu.Lock()
	killed := p.killed
	p.mu.Unlock()
	if !killed || hooks != 1 {
		t.Fatalf("killed=%v hooks=%d", killed, hooks)
	}
	cancel()
	<-d
}

func TestUpdateFailureKeepsGoing(t *testing.T) {
	var buf syncBuf
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	ctx, cancel := context.WithCancel(context.Background())
	s := &fakeStarter{started: make(chan *fakeProc, 4)}
	restart := make(chan struct{}, 1)
	d := run(ctx, s, restart, func(context.Context) error { return errors.New("boom") })
	next(t, s)
	restart <- struct{}{}
	next(t, s)
	cancel()
	<-d
	if !strings.Contains(buf.String(), "boom") {
		t.Fatalf("error not logged: %q", buf.String())
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestSuperviseCancelKills(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &fakeStarter{started: make(chan *fakeProc, 4)}
	d := run(ctx, s, nil, nil)
	p := next(t, s)
	cancel()
	<-d
	if !p.killed {
		t.Fatal("not killed")
	}
}

func TestSuperviseStartErrorRetries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &fakeStarter{err: errors.New("nope"), started: make(chan *fakeProc, 1)}
	d := run(ctx, s, nil, nil)
	time.Sleep(50 * time.Millisecond)
	cancel()
	if n := s.calls.Load(); n < 2 {
		t.Fatalf("Start called %d times, want >= 2", n)
	}
	select {
	case <-d:
	case <-time.After(2 * time.Second):
		t.Fatal("did not return")
	}
}

func TestUpdateClaude(t *testing.T) {
	versions := []string{"1.0.0\r\n", "1.1.0\n"}
	var calls [][]string
	runner := func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		calls = append(calls, args)
		if args[0] == "update" {
			return nil, nil
		}
		v := versions[0]
		versions = versions[1:]
		return []byte(v), nil
	}
	b, a, err := UpdateClaude(context.Background(), runner)
	if err != nil || b != "1.0.0" || a != "1.1.0" || len(calls) != 3 {
		t.Fatalf("%q %q %v %v", b, a, err, calls)
	}
}

func TestUpdateClaudeFailure(t *testing.T) {
	runner := func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		if args[0] == "update" {
			return nil, errors.New("fail")
		}
		return []byte("1.0.0"), nil
	}
	b, a, err := UpdateClaude(context.Background(), runner)
	if err == nil || b != "1.0.0" || a != "1.0.0" {
		t.Fatalf("%q %q %v", b, a, err)
	}
}

// Spawned Remote Control sessions get Claude in Chrome only with --chrome.
func TestServerArgsEnableChrome(t *testing.T) {
	if !strings.Contains(strings.Join(serverArgs, " "), "--chrome") {
		t.Fatalf("serverArgs %v lacks --chrome", serverArgs)
	}
	if !IsServerCmd("claude.exe "+strings.Join(serverArgs, " "), "manager") {
		t.Fatalf("IsServerCmd does not recognise serverArgs %v", serverArgs)
	}
}
