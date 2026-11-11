package gate

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func publish(t *testing.T, path, text string) {
	t.Helper()
	tmp, err := os.CreateTemp(filepath.Dir(path), "state-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tmp.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err = tmp.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		t.Fatal(err)
	}
}

func fresh(t *testing.T, path, active string) {
	t.Helper()
	n := time.Now().Unix()
	title := ""
	if active == "true" {
		title = "Test Game"
	}
	publish(t, path, stateData(active, title, n, n))
}

func newGate(t *testing.T, backend string, delay time.Duration) (*Gate, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gamestatus")
	fresh(t, path, "false")
	g, err := New(Config{Backend: backend, StatePath: path, PollInterval: 10 * time.Millisecond, RestoreDelay: delay})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.CloseIdleConnections)
	return g, path
}

func eventually(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition did not become true within 3s")
}

func request(t *testing.T, client *http.Client, method, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, string(b)
}

func TestPolicyDebounceFreshnessStallRecoveryAndActivation(t *testing.T) {
	g, path := newGate(t, "http://127.0.0.1:1", 30*time.Second)
	now := time.Now()
	n := now.Unix()
	statusAt := func(at time.Time) Status { g.mu.Lock(); defer g.mu.Unlock(); return g.statusLocked(at) }
	if s := statusAt(now); s.Reason != "restore_delay" {
		t.Fatalf("startup: %+v", s)
	}
	for i := 1; i <= 30; i++ {
		at := now.Add(time.Duration(i) * time.Second)
		publish(t, path, stateData("false", "", at.Unix(), at.Unix()))
		g.RefreshFromSingleWatcher(at)
	}
	if s := statusAt(now.Add(30 * time.Second)); s.Mode != "open" {
		t.Fatalf("not restored: %+v", s)
	}
	if s := statusAt(now.Add(41 * time.Second)); s.Reason != "cache_stale" {
		t.Fatalf("watcher stall: %+v", s)
	}
	publish(t, path, stateData("false", "", n+42, n+42))
	g.RefreshFromSingleWatcher(now.Add(42 * time.Second))
	if s := statusAt(now.Add(42 * time.Second)); s.Reason != "restore_delay" {
		t.Fatalf("gap recovery: %+v", s)
	}
	publish(t, path, stateData("true", "Game", n+43, n+43))
	g.RefreshFromSingleWatcher(now.Add(43 * time.Second))
	if s := statusAt(now.Add(43 * time.Second)); s.Reason != "game_active" {
		t.Fatalf("activation: %+v", s)
	}
	publish(t, path, stateData("false", "", n+44, n+44))
	g.RefreshFromSingleWatcher(now.Add(44 * time.Second))
	if s := statusAt(now.Add(44 * time.Second)); s.Reason != "restore_delay" {
		t.Fatal(s)
	}
	publish(t, path, stateData("unknown", "", 0, n+45))
	g.RefreshFromSingleWatcher(now.Add(45 * time.Second))
	if s := statusAt(now.Add(45 * time.Second)); s.State != "unknown" || s.Reason != "state_unknown" {
		t.Fatal(s)
	}
	g.BeginShutdown()
	if s := g.Status(); s.Reason != "shutting_down" {
		t.Fatal(s)
	}
}

func TestIntegrationRoutesAndForwarding(t *testing.T) {
	var hits atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/api/generate" {
			body, _ := io.ReadAll(r.Body)
			if string(body) != `{"prompt":"hi"}` || r.URL.RawQuery != "x=1" || r.Header.Get("Authorization") != "Bearer test" || r.Header.Get("Forwarded") != "" || r.Header.Get("X-Forwarded-For") != "" {
				t.Errorf("forwarded request: %s %s headers=%v body=%s", r.Method, r.URL, r.Header, body)
			}
			w.Header().Set("X-Backend", "yes")
			w.WriteHeader(201)
			_, _ = w.Write([]byte("answer"))
			return
		}
		_, _ = w.Write([]byte("metadata"))
	}))
	defer backend.Close()
	g, path := newGate(t, backend.URL, 0)
	server := httptest.NewServer(g)
	defer server.Close()
	client := server.Client()
	client.Timeout = 3 * time.Second
	req, _ := http.NewRequest("POST", server.URL+"/api/generate?x=1", strings.NewReader(`{"prompt":"hi"}`))
	req.Header.Set("Authorization", "Bearer test")
	req.Header.Set("Forwarded", "for=spoof")
	req.Header.Set("X-Forwarded-For", "spoof")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 201 || string(data) != "answer" || res.Header.Get("X-Backend") != "yes" {
		t.Fatalf("forwarding: %+v %q", res, string(data))
	}
	fresh(t, path, "true")
	g.RefreshFromSingleWatcher(time.Now())
	before := hits.Load()
	for _, route := range []string{"/api/generate", "/api/chat", "/api/embed", "/v1/chat/completions", "/v1/completions", "/v1/embeddings", "/api/pull", "/api/load", "/new-api", "/v1/models?load=true", "/v1/%6dodels", "//v1/models"} {
		for _, method := range []string{"GET", "POST"} {
			code, body := request(t, client, method, server.URL+route)
			if code != 503 || !strings.Contains(body, "game_active") {
				t.Errorf("%s %s: %d %s", method, route, code, body)
			}
		}
	}
	if hits.Load() != before {
		t.Fatal("blocked request reached backend")
	}
	for _, route := range []string{"/", "/health", "/api/version", "/api/tags", "/api/ps", "/v1/models"} {
		for _, method := range []string{"GET", "HEAD"} {
			code, _ := request(t, client, method, server.URL+route)
			if code != 200 {
				t.Errorf("metadata %s %s: %d", method, route, code)
			}
		}
		code, _ := request(t, client, "POST", server.URL+route)
		if code != 503 {
			t.Errorf("mutation bypass: %s %d", route, code)
		}
	}
	code, body := request(t, client, "GET", server.URL+"/gate/status")
	var s Status
	if err := json.Unmarshal([]byte(body), &s); err != nil || code != 200 || s.Reason != "game_active" || !s.Drained {
		t.Fatalf("status: %d %s %v", code, body, err)
	}
	code, _ = request(t, client, "GET", server.URL+"/gate/health")
	if code != 200 {
		t.Fatal(code)
	}
	code, _ = request(t, client, "POST", server.URL+"/gate/status")
	if code != 405 {
		t.Fatal(code)
	}
}

func TestIntegrationStreamingDrain(t *testing.T) {
	for _, contentType := range []string{"text/event-stream", "application/x-ndjson"} {
		t.Run(contentType, func(t *testing.T) {
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", contentType)
				fmt.Fprintln(w, `{"token":"first"}`)
				w.(http.Flusher).Flush()
				select {
				case <-release:
					fmt.Fprintln(w, `{"token":"last"}`)
				case <-r.Context().Done():
				}
			}))
			defer backend.Close()
			g, path := newGate(t, backend.URL, 0)
			server := httptest.NewServer(g)
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "POST", server.URL+"/api/chat", nil)
			res, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			reader := bufio.NewReader(res.Body)
			line, err := reader.ReadString('\n')
			if err != nil || !strings.Contains(line, "first") {
				t.Fatalf("first chunk: %q %v", line, err)
			}
			if s := g.Status(); s.ActiveRequests != 1 || s.Drained {
				t.Fatal(s)
			}
			fresh(t, path, "true")
			g.RefreshFromSingleWatcher(time.Now())
			code, _ := request(t, server.Client(), "POST", server.URL+"/api/chat")
			if code != 503 {
				t.Fatal(code)
			}
			if s := g.Status(); s.Mode != "blocked" || s.ActiveRequests != 1 {
				t.Fatal(s)
			}
			unblock()
			last, err := io.ReadAll(reader)
			if err != nil || !strings.Contains(string(last), "last") {
				t.Fatalf("last chunk: %q %v", last, err)
			}
			eventually(t, func() bool { return g.Status().Drained })
		})
	}
}

func TestIntegrationCancellationAndBackendFailure(t *testing.T) {
	canceled := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(canceled)
	}))
	g, _ := newGate(t, backend.URL, 0)
	server := httptest.NewServer(g)
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", server.URL+"/api/chat", nil)
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	res.Body.Close()
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("client cancellation did not reach backend")
	}
	eventually(t, func() bool { return g.Status().Drained })
	backend.Close()
	code, body := request(t, server.Client(), "POST", server.URL+"/api/chat")
	if code != 502 || !strings.Contains(body, "backend_unavailable") {
		t.Fatalf("%d %s", code, body)
	}
	if !g.Status().Drained {
		t.Fatal("failed backend leaked active request")
	}
}

func TestIntegrationWatcherAndConcurrentAdmission(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	defer backend.Close()
	g, path := newGate(t, backend.URL, 20*time.Millisecond)
	server := httptest.NewServer(g)
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); g.Watch(ctx) }()
	defer func() { cancel(); <-done }()
	eventually(t, func() bool { return g.Status().Mode == "open" })
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				code, _ := request(t, server.Client(), "POST", server.URL+"/api/generate")
				if code != 200 && code != 503 {
					t.Errorf("unexpected %d", code)
				}
			}
		}()
	}
	for i := 0; i < 12; i++ {
		fresh(t, path, "true")
		g.RefreshFromSingleWatcher(time.Now())
		if s := g.Status(); s.Reason != "game_active" {
			t.Fatal(s)
		}
		fresh(t, path, "false")
		g.RefreshFromSingleWatcher(time.Now())
	}
	wg.Wait()
	if !g.Status().Drained {
		t.Fatal("leaked active requests")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return g.Status().Reason == "state_unavailable" })
	fresh(t, path, "false")
	eventually(t, func() bool { return g.Status().Mode == "open" })
}

func TestIntegrationBadSnapshotsBlock(t *testing.T) {
	g, path := newGate(t, "http://127.0.0.1:1", 0)
	n := time.Now().Unix()
	for _, tc := range []struct{ text, reason string }{
		{"bad\n", "state_invalid"},
		{stateData("false", "", n, n-11), "cache_stale"},
		{stateData("false", "", n-91, n), "source_stale"},
		{stateData("false", "", n+60, n), "source_timestamp_invalid"},
		{stateData("false", "", n, n+60), "cache_timestamp_invalid"},
		{stateData("unknown", "", 0, n), "state_unknown"},
	} {
		publish(t, path, tc.text)
		g.RefreshFromSingleWatcher(time.Now())
		r := httptest.NewRecorder()
		g.ServeHTTP(r, httptest.NewRequest("POST", "/api/chat", nil))
		if r.Code != 503 || !strings.Contains(r.Body.String(), tc.reason) {
			t.Fatalf("want %s: %d %s", tc.reason, r.Code, r.Body)
		}
	}
}

func TestInvalidConfig(t *testing.T) {
	for _, backend := range []string{"", "://", "ftp://localhost", "http://:123", "http://user:pass@localhost", "http://localhost/path", "http://localhost?q=1", "http://localhost?", "http://localhost/#fragment"} {
		if _, err := New(Config{Backend: backend, StatePath: "state", PollInterval: time.Second}); err == nil {
			t.Errorf("accepted %s", backend)
		}
	}
	for _, c := range []Config{{Backend: "http://localhost", PollInterval: time.Second}, {Backend: "http://localhost", StatePath: "state"}, {Backend: "http://localhost", StatePath: "state", PollInterval: time.Second, RestoreDelay: -1}} {
		if _, err := New(c); err == nil {
			t.Error("accepted invalid config")
		}
	}
}

func TestNonregularStateDoesNotBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan snapshot, 1)
	go func() { done <- readRegularSnapshotNonblocking(path) }()
	select {
	case s := <-done:
		if s.problem != "state_invalid" {
			t.Fatal(s)
		}
	case <-time.After(time.Second):
		t.Fatal("FIFO blocked state reader")
	}
	if s := readRegularSnapshotNonblocking(t.TempDir()); s.problem != "state_invalid" {
		t.Fatal(s)
	}
}

func TestAdmissionRechecksFreshnessWithoutRefresh(t *testing.T) {
	g, _ := newGate(t, "http://127.0.0.1:1", 0)
	g.mu.Lock()
	g.state.cached = time.Now().Unix() - 11
	g.mu.Unlock()
	r := httptest.NewRecorder()
	g.ServeHTTP(r, httptest.NewRequest("POST", "/api/chat", nil))
	if r.Code != 503 || !strings.Contains(r.Body.String(), "cache_stale") {
		t.Fatalf("stalled watcher admitted work: %d %s", r.Code, r.Body)
	}
}

func TestIntegrationBackendAbortsStream(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
			panic(http.ErrAbortHandler)
		case <-r.Context().Done():
		}
	}))
	defer backend.Close()
	g, _ := newGate(t, backend.URL, 0)
	server := httptest.NewServer(g)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", server.URL+"/api/chat", nil)
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	reader := bufio.NewReader(res.Body)
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	unblock()
	if _, err := io.ReadAll(reader); err == nil {
		t.Fatal("truncated backend stream looked successful")
	}
	eventually(t, func() bool { return g.Status().Drained })
}
