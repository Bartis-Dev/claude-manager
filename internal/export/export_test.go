package export

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const good = `{"tables":{"notes":[{"key":"a","body":"Grüße\r\n"}],"todos":[]}}`

func TestFetchDoesNotFollowRedirect(t *testing.T) {
	hit := false
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer second.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL, http.StatusFound)
	}))
	defer first.Close()
	if _, err := Fetch(context.Background(), first.URL, "KEY9", "ua-test/1"); err == nil {
		t.Fatal("redirect accepted")
	}
	if hit {
		t.Fatal("redirect was followed")
	}
}

func TestFetchHeadersAndErrors(t *testing.T) {
	var auth, ua, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, ua, path = r.Header.Get("Authorization"), r.Header.Get("User-Agent"), r.URL.Path
		if r.URL.Query().Get("fail") != "" {
			http.Error(w, "BODY9", http.StatusForbidden)
			return
		}
		w.Write([]byte(good))
	}))
	defer srv.Close()
	b, err := Fetch(context.Background(), srv.URL, "KEY9", "ua-test/1")
	if err != nil || string(b) != good {
		t.Fatalf("%v %q", err, b)
	}
	if auth != "Bearer KEY9" || ua != "ua-test/1" || path != "/export" {
		t.Fatalf("%q %q %q", auth, ua, path)
	}
	_, err = Fetch(context.Background(), srv.URL+"/x?fail=1#", "KEY9", "ua-test/1")
	if err == nil || strings.Contains(err.Error(), "KEY9") || strings.Contains(err.Error(), "BODY9") {
		t.Fatalf("err = %v", err)
	}
}

func TestWriteRefusesEmptyNotes(t *testing.T) {
	dir := t.TempDir()
	day := time.Date(2026, 12, 2, 0, 0, 0, 0, time.Local)
	p, err := Write([]byte(good), dir, day)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{}`, `{"tables":{"notes":[]}}`, `nope`} {
		if _, err := Write([]byte(bad), dir, day); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
	if b, _ := os.ReadFile(p); string(b) != good {
		t.Fatal("existing file changed")
	}
}

func TestWriteAtomicWeekdayName(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub")
	p, err := Write([]byte(good), dir, time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(p) != "brain-wed.json" {
		t.Fatal(p)
	}
	if e, _ := os.ReadDir(dir); len(e) != 1 {
		t.Fatalf("leftovers: %v", e)
	}
}

func TestDue(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local)
	if !Due(dir, now) {
		t.Fatal("missing file not due")
	}
	p := filepath.Join(dir, "brain-wed.json")
	os.WriteFile(p, []byte(good), 0o644)
	os.Chtimes(p, now.Add(-23*time.Hour), now.Add(-23*time.Hour)) // yesterday 13:00
	if !Due(dir, now) {
		t.Fatal("yesterday's file not due")
	}
	os.Chtimes(p, now.Add(-time.Hour), now.Add(-time.Hour))
	if Due(dir, now) {
		t.Fatal("today's file due")
	}
}

func TestSummary(t *testing.T) {
	got, err := summary([]byte(`{"tables":{"todos":[1],"notes":[1,2]}}`))
	if err != nil || got != "notes=2 todos=1" {
		t.Fatalf("%q %v", got, err)
	}
}
