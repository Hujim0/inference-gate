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

func BenchmarkAdmissionPolicyCheckWithFreshnessAndCounters(b *testing.B) {
	g := benchmarkGate(b, "http://127.0.0.1:1")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		now := time.Now()
		g.mu.Lock()
		setBenchmarkSnapshotLocked(g, now)
		if g.statusLocked(now).Mode != "open" {
			b.Fatal("not open")
		}
		g.active++
		g.active--
		g.mu.Unlock()
	}
}

func setBenchmarkSnapshotLocked(g *Gate, now time.Time) {
	g.state.cached = now.Unix()
	g.state.updated = now.Unix()
}

func BenchmarkEndToEndLocalHTTPRequests(b *testing.B) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"response":"ok"}`) }))
	defer backend.Close()
	g := benchmarkGate(b, backend.URL)
	proxy := httptest.NewServer(g)
	defer proxy.Close()
	ctxDone := make(chan struct{})
	defer close(ctxDone)
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctxDone:
				return
			case <-ticker.C:
				g.mu.Lock()
				setBenchmarkSnapshotLocked(g, time.Now())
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
