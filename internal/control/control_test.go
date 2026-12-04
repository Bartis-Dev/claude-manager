package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// start runs Serve in a temp state dir and waits until it answers.
func start(t *testing.T, h Handlers) (dir string, done chan error) {
	t.Helper()
	if h.Status == nil {
		h.Status = func() any { return map[string]string{"version": "t"} } // Live polls /status
	}
	dir = t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan error, 1)
	go func() { done <- Serve(ctx, dir, h) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(3 * time.Second)
	for !Live(dir) {
		if time.Now().After(deadline) {
			t.Fatal("server did not become live")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return dir, done
}

func TestRejectsMissingToken(t *testing.T) {
	dir, _ := start(t, Handlers{})
	port, _, _ := readInfo(dir)
	resp, err := http.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("got %d, want 401", resp.StatusCode)
	}
}

func TestRestartAnswersBeforeActing(t *testing.T) {
	release := make(chan struct{})
	ran := make(chan struct{})
	dir, _ := start(t, Handlers{Restart: func() { <-release; close(ran) }})
	code, _, err := Call(dir, "POST", "/restart")
	if err != nil || code != 202 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	select {
	case <-ran:
		t.Fatal("restart ran before release")
	default:
	}
	close(release)
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("restart never ran")
	}
}

func TestStatusJSON(t *testing.T) {
	dir, _ := start(t, Handlers{Status: func() any { return map[string]string{"version": "t", "state": "ok"} }})
	code, body, err := Call(dir, "GET", "/status")
	if err != nil || code != 200 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	var m map[string]string
	if err := json.Unmarshal(body, &m); err != nil || m["state"] != "ok" {
		t.Fatalf("body %s", body)
	}
}

func TestUpdateRoutes(t *testing.T) {
	var gotCheck chan bool = make(chan bool, 2)
	dir, _ := start(t, Handlers{Update: func(check bool) (any, error) {
		gotCheck <- check
		if check {
			return map[string]bool{"available": true}, nil
		}
		return nil, nil
	}})
	code, body, _ := Call(dir, "POST", "/update?check=1")
	if code != 200 || !strings.Contains(string(body), "available") || !<-gotCheck {
		t.Fatalf("check: %d %s", code, body)
	}
	code, _, _ = Call(dir, "POST", "/update")
	if code != 202 || <-gotCheck {
		t.Fatalf("update: %d", code)
	}
	if code, _, _ = Call(dir, "GET", "/update"); code != 405 {
		t.Fatalf("GET /update: %d", code)
	}
}

func TestLiveFalseForStaleFile(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "control.json"), []byte(`{"port":1,"token":"x","pid":1}`), 0o600)
	if Live(dir) {
		t.Fatal("stale file reported live")
	}
	if Live(t.TempDir()) {
		t.Fatal("missing file reported live")
	}
}

func TestSecondServeRefusedAndFileRemoved(t *testing.T) {
	dir, done := start(t, Handlers{})
	// Serve treats a file with its own pid as stale, so pose as another process.
	port, token, _ := readInfo(dir)
	writeInfo(dir, info{Port: port, Token: token, Pid: os.Getppid()})
	if err := Serve(context.Background(), dir, Handlers{}); err == nil {
		t.Fatal("second Serve should fail")
	}
	// The failed second Serve must not have removed the live file.
	if !Live(dir) {
		t.Fatal("first server lost its control file")
	}
	_ = done
}

// Restart tears the server down immediately; the client must still get its 202.
func TestAcceptedDeliveredWhenRestartCancelsServe(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, dir, Handlers{
			Status:  func() any { return map[string]string{"version": "t"} },
			Restart: cancel,
		})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for !Live(dir) {
		if time.Now().After(deadline) {
			t.Fatal("server did not become live")
		}
		time.Sleep(20 * time.Millisecond)
	}
	code, _, err := Call(dir, "POST", "/restart")
	if err != nil || code != 202 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "control.json")); !os.IsNotExist(err) {
		t.Fatal("control.json not removed")
	}
}

// A dead pid in control.json means the file is stale, whatever answers on its port.
func TestLiveFalseAndFileRemovedForDeadPid(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	dir := t.TempDir()
	b, _ := json.Marshal(info{Port: port, Token: "x", Pid: 2147483646})
	os.WriteFile(filepath.Join(dir, "control.json"), b, 0o600)
	if Live(dir) {
		t.Fatal("dead pid with a 200 on its port reported live")
	}
	if _, err := os.Stat(filepath.Join(dir, "control.json")); !os.IsNotExist(err) {
		t.Fatalf("stale control.json not removed: %v", err)
	}
}

func foreignPort(t *testing.T) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("hello")) }))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	return port
}

// A live pid with a foreign 200 on the old port is not a manager.
func TestLiveFalseForForeign200(t *testing.T) {
	dir := t.TempDir()
	b, _ := json.Marshal(info{Port: foreignPort(t), Token: "x", Pid: os.Getpid()})
	os.WriteFile(filepath.Join(dir, "control.json"), b, 0o600)
	if Live(dir) {
		t.Fatal("foreign 200 reported live")
	}
}

// A file with our own pid is stale; Serve must replace it instead of refusing.
func TestServeReplacesFileWithOwnPid(t *testing.T) {
	dir := t.TempDir()
	fp := foreignPort(t)
	b, _ := json.Marshal(info{Port: fp, Token: "x", Pid: os.Getpid()})
	os.WriteFile(filepath.Join(dir, "control.json"), b, 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, dir, Handlers{Status: func() any { return map[string]string{"version": "t"} }})
	}()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(3 * time.Second)
	for p, _, _ := readInfo(dir); p == fp; p, _, _ = readInfo(dir) {
		select {
		case err := <-done:
			done <- err // for the cleanup
			t.Fatalf("Serve returned: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not become live")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
