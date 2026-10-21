package gate

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func benchmarkGate(b *testing.B, backend string) *Gate {
	b.Helper()
	path := filepath.Join(b.TempDir(), "gamestatus")
	n := time.Now().Unix()
	if err := os.WriteFile(path, []byte(stateData("false", "", n, n)), 0600); err != nil {
		b.Fatal(err)
	}
	g, err := New(Config{Backend: backend, StatePath: path, PollInterval: time.Second, RestoreDelay: 0})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(g.CloseIdleConnections)
	return g
}

// Includes time.Now, the freshness/policy check, mutex, and counter updates.
func BenchmarkAdmission(b *testing.B) {
	g := benchmarkGate(b, "http://127.0.0.1:1")
	// Keep synthetic benchmark state fresh for long benchmark runs.
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		now := time.Now()
		g.mu.Lock()
		g.state.cached = now.Unix()
		g.state.updated = now.Unix()
		if g.statusLocked(now).Mode != "open" {
			b.Fatal("not open")
		}
		g.active++
		g.active--
		g.mu.Unlock()
	}
}

// Compare complete localhost HTTP requests, including the client and backend.
// Allocation figures here describe the entire test process, not just the gate.
func BenchmarkHTTP(b *testing.B) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"response":"ok"}`) }))
	defer backend.Close()
	g := benchmarkGate(b, backend.URL)
	proxy := httptest.NewServer(g)
	defer proxy.Close()
	ctxDone := make(chan struct{})
	defer close(ctxDone)
	// Refresh only in this benchmark to prevent the fixture expiring during long runs.
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctxDone:
				return
			case <-ticker.C:
				g.mu.Lock()
				g.state.cached = time.Now().Unix()
				g.state.updated = time.Now().Unix()
				g.mu.Unlock()
			}
		}
	}()
	for _, tc := range []struct{ name, url string }{{"direct", backend.URL}, {"gated", proxy.URL}} {
		b.Run(tc.name, func(b *testing.B) {
			client := &http.Client{Transport: &http.Transport{}}
			defer client.CloseIdleConnections()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := client.Post(tc.url+"/api/generate", "application/json", nil)
				if err != nil {
					b.Fatal(err)
				}
				_, err = io.Copy(io.Discard, res.Body)
				res.Body.Close()
				if err != nil || res.StatusCode != 200 {
					b.Fatalf("status=%d err=%v", res.StatusCode, err)
				}
			}
		})
	}
}
