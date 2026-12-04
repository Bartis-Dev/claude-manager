// Package control is the local control endpoint: a loopback HTTP server the
// resident process runs, and the client the CLI subcommands use to reach it.
package control

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Handlers struct {
	Status  func() any
	Restart func()
	Update  func(checkOnly bool) (any, error)
}

type info struct {
	Port  int    `json:"port"`
	Token string `json:"token"`
	Pid   int    `json:"pid"`
}

func infoPath(stateDir string) string { return filepath.Join(stateDir, "control.json") }

func readInfo(stateDir string) (port int, token string, err error) {
	b, err := os.ReadFile(infoPath(stateDir))
	if err != nil {
		return 0, "", fmt.Errorf("read control.json: %w", err)
	}
	var i info
	if err := json.Unmarshal(b, &i); err != nil {
		return 0, "", fmt.Errorf("parse control.json: %w", err)
	}
	return i.Port, i.Token, nil
}

// Serve listens on a random loopback port until ctx is done. It refuses to
// start when another instance already answers, which is the single-instance check.
func Serve(ctx context.Context, stateDir string, h Handlers) error {
	// A file naming our own pid predates this process (pid reuse); we have not written yet.
	if b, err := os.ReadFile(infoPath(stateDir)); err == nil {
		var i info
		if json.Unmarshal(b, &i) == nil && i.Pid == os.Getpid() {
			removeIfOurs(stateDir, i)
		}
	}
	if Live(stateDir) {
		return errors.New("another claude-manager is already running")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		ln.Close()
		return fmt.Errorf("token: %w", err)
	}
	me := info{Port: ln.Addr().(*net.TCPAddr).Port, Token: hex.EncodeToString(raw), Pid: os.Getpid()}
	if err := writeInfo(stateDir, me); err != nil {
		ln.Close()
		return err
	}
	defer removeIfOurs(stateDir, me)

	srv := &http.Server{Handler: handler(me.Token, h), ReadHeaderTimeout: 5 * time.Second}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		<-drained // Serve returns as soon as Shutdown starts; wait for in-flight handlers
		return nil
	}
	return fmt.Errorf("serve: %w", err)
}

func writeInfo(stateDir string, i info) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("state dir: %w", err)
	}
	b, _ := json.Marshal(i)
	tmp := infoPath(stateDir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return fmt.Errorf("write control.json: %w", err)
	}
	if err := os.Rename(tmp, infoPath(stateDir)); err != nil {
		return fmt.Errorf("rename control.json: %w", err)
	}
	return nil
}

func removeIfOurs(stateDir string, me info) {
	b, err := os.ReadFile(infoPath(stateDir))
	if err != nil {
		return
	}
	var cur info
	if json.Unmarshal(b, &cur) == nil && cur == me {
		os.Remove(infoPath(stateDir))
	}
}

func handler(token string, h Handlers) http.Handler {
	want := []byte("Bearer " + token)
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, h.Status())
	})
	mux.HandleFunc("/restart", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		accept(w)
		go h.Restart()
	})
	mux.HandleFunc("/update", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Query().Get("check") == "1" {
			res, err := h.Update(true)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		accept(w)
		go h.Update(false)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// accept sends 202 to the client before the caller starts an action that may end the process.
func accept(w http.ResponseWriter) {
	w.WriteHeader(http.StatusAccepted)
	w.(http.Flusher).Flush()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// Call sends one authenticated request to the running instance.
func Call(stateDir, method, path string) (int, []byte, error) {
	timeout := 5 * time.Second
	if strings.Contains(path, "check=1") {
		timeout = 60 * time.Second // the check queries GitHub
	}
	return call(stateDir, method, path, timeout)
}

func call(stateDir, method, path string, timeout time.Duration) (int, []byte, error) {
	port, token, err := readInfo(stateDir)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequest(method, "http://127.0.0.1:"+strconv.Itoa(port)+path, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("call %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, fmt.Errorf("read body: %w", err)
	}
	return resp.StatusCode, body, nil
}

// Live reports whether a manager answers on the port in control.json. A dead
// pid means a crashed instance left the file behind, so whatever answers on
// that port is not it.
func Live(stateDir string) bool {
	if b, err := os.ReadFile(infoPath(stateDir)); err == nil {
		var i info
		if json.Unmarshal(b, &i) == nil && i.Pid > 0 && !pidAlive(i.Pid) {
			removeIfOurs(stateDir, i)
			return false
		}
	}
	code, body, err := call(stateDir, http.MethodGet, "/status", 2*time.Second)
	if err != nil || code != http.StatusOK {
		return false
	}
	var st map[string]any // a foreign service on a reused port must not pass for a manager
	return json.Unmarshal(body, &st) == nil && st["version"] != nil
}
