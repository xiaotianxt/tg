package transcribe

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaotianxt/tg/internal/env"
)

// amr is a payload the service sends without an external decoder.
func amr(name string) []byte { return []byte("#!AMR\n" + name) }

func testService(t *testing.T) *Service {
	t.Helper()
	s := New(env.Env{StateDir: t.TempDir(), TempDir: t.TempDir(), Now: time.Now, Getenv: func(string) string { return "" }})
	t.Cleanup(s.Close)
	return s
}

// heard answers with the uploaded audio after its header.
func heard(w http.ResponseWriter, r *http.Request) {
	f, _, err := r.FormFile("file")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	data, _ := io.ReadAll(f)
	_, _ = io.WriteString(w, `{"text":"heard `+string(data[len("#!AMR\n"):])+`"}`)
}

func complete(s *Service, cfg Config, voices []Voice, audio map[Voice][]byte, budget time.Duration) []Result {
	keys := make([]string, len(voices))
	for i, v := range voices {
		keys[i] = cacheKey("me", "chat", v)
	}
	results := make([]Result, len(voices))
	s.complete(cfg, voices, keys, audio, results, budget)
	return results
}

// Local ids repeat across shards, so the time decides which audio a message
// gets.
func TestSameLocalIDDifferentTime(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(heard))
	defer srv.Close()
	a, b, gone := Voice{LocalID: 7, CreateTime: 1}, Voice{LocalID: 7, CreateTime: 2}, Voice{LocalID: 7, CreateTime: 3}
	s := testService(t)
	got := complete(s, Config{URL: srv.URL}, []Voice{a, b, gone}, map[Voice][]byte{a: amr("a"), b: amr("b")}, time.Minute)
	want := []Result{{Status: Done, Text: "heard a"}, {Status: Done, Text: "heard b"}, {Status: NoAudio}}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("voice %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	en, ok, err := s.cache.get(cacheKey("me", "chat", b))
	if err != nil || !ok || en.Text != "heard b" {
		t.Errorf("cache: %+v %v %v", en, ok, err)
	}
	info, err := os.Stat(s.cache.path(cacheKey("me", "chat", b)))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("cache file mode: %v %v", info, err)
	}
}

// A read returns when its budget ends; the rest finishes in the background
// and is not sent twice.
func TestBudgetLeavesRestToBackground(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := httptest.NewRecorder()
		heard(answer, r)
		if strings.Contains(answer.Body.String(), "old") {
			<-release
		}
		_, _ = w.Write(answer.Body.Bytes())
	}))
	defer srv.Close()
	old, recent := Voice{LocalID: 1, CreateTime: 1}, Voice{LocalID: 2, CreateTime: 2}
	voices := []Voice{old, recent}
	audio := map[Voice][]byte{old: amr("old"), recent: amr("recent")}
	s := testService(t)
	got := complete(s, Config{URL: srv.URL}, voices, audio, 300*time.Millisecond)
	if got[0].Status != Pending || got[1] != (Result{Status: Done, Text: "heard recent"}) {
		t.Fatalf("within budget: %+v", got)
	}
	close(release)
	got = complete(s, Config{URL: srv.URL}, voices[:1], audio, time.Minute)
	if want := (Result{Status: Done, Text: "heard old"}); got[0] != want {
		t.Errorf("after budget: %+v", got[0])
	}
}

// An unusable server is asked at most once per worker, not once per queued
// message, and is tried again on the next read. Audio the server cannot handle is not.
func TestFailures(t *testing.T) {
	status := http.StatusUnauthorized
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	const messages = 20
	var voices []Voice
	audio := map[Voice][]byte{}
	for i := range int64(messages) {
		v := Voice{LocalID: i, CreateTime: i}
		voices = append(voices, v)
		audio[v] = amr("a")
	}
	s := testService(t)
	for _, c := range []struct{ status, reads, min, max int }{
		{http.StatusUnauthorized, 2, 2, 2 * parallel},
		{http.StatusInternalServerError, 2, messages, messages},
	} {
		status = c.status
		requests.Store(0)
		for range c.reads {
			for i, r := range complete(s, Config{URL: srv.URL}, voices, audio, time.Minute) {
				if r.Status != Failed || r.Reason == "" {
					t.Errorf("HTTP %d, voice %d: %+v", c.status, i, r)
				}
			}
		}
		if n := int(requests.Load()); n < c.min || n > c.max {
			t.Errorf("HTTP %d: %d requests, want %d to %d", c.status, n, c.min, c.max)
		}
	}
}

func TestConfigMustBePrivate(t *testing.T) {
	e := env.Env{StateDir: t.TempDir()}
	if _, found, err := LoadConfig(e); found || err != nil {
		t.Fatalf("missing file: %v %v", found, err)
	}
	body := []byte(`{"url":"http://127.0.0.1:1/","api_key":"k"}`)
	if err := os.WriteFile(ConfigPath(e), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadConfig(e); err == nil {
		t.Error("a world-readable key file was accepted")
	}
	if err := os.Chmod(ConfigPath(e), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, found, err := LoadConfig(e); err != nil || !found || cfg.URL != "http://127.0.0.1:1" {
		t.Errorf("%+v %v %v", cfg, found, err)
	}
}
