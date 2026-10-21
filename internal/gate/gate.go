// Package gate provides an inference admission gate and streaming reverse proxy.
package gate

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"
)

type Config struct {
	Backend      string
	StatePath    string
	PollInterval time.Duration
	RestoreDelay time.Duration
	Logger       *log.Logger
}

type Status struct {
	State          string `json:"state"`
	Game           string `json:"game"`
	Mode           string `json:"mode"`
	Reason         string `json:"reason"`
	ActiveRequests int    `json:"active_requests"`
	Drained        bool   `json:"drained"`
	RestoreAfterMS int64  `json:"restore_after_ms"`
	UpdatedAt      int64  `json:"updated_at"`
	CachedAt       int64  `json:"cached_at"`
}

type Gate struct {
	mu            sync.Mutex
	state         snapshot
	inactiveSince time.Time
	active        int
	stopping      bool
	config        Config
	proxy         *httputil.ReverseProxy
	transport     *http.Transport
	lastLog       string
}

type bufferPool struct{ pool sync.Pool }

func (p *bufferPool) Get() []byte {
	if b := p.pool.Get(); b != nil {
		return b.([]byte)
	}
	return make([]byte, 32*1024)
}
func (p *bufferPool) Put(b []byte) { p.pool.Put(b) }

func New(c Config) (*Gate, error) {
	u, err := url.Parse(c.Backend)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("backend must be an http(s) origin without credentials, path, query, or fragment")
	}
	if c.StatePath == "" || c.PollInterval <= 0 || c.RestoreDelay < 0 {
		return nil, fmt.Errorf("state path is required, poll interval must be positive, and restore delay must be nonnegative")
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil // Local model traffic must not inherit HTTP_PROXY.
	t.MaxIdleConns = 4
	t.MaxIdleConnsPerHost = 4
	t.IdleConnTimeout = 60 * time.Second
	g := &Gate{config: c, transport: t}
	g.proxy = &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(u)
			// Do not trust client-supplied forwarded identity headers.
		},
		Transport:     t,
		BufferPool:    &bufferPool{},
		FlushInterval: -1,
		ErrorLog:      c.Logger,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				return
			}
			if c.Logger != nil {
				c.Logger.Printf("backend request failed: %v", err)
			}
			writeBackendError(w, r, http.StatusBadGateway, "backend_unavailable", "Inference backend is unavailable.")
		},
	}
	g.Refresh(time.Now())
	return g, nil
}

// Refresh is serialized with admission. The file is reopened for atomic replacements.
// Call from one watcher only; requests never perform filesystem I/O.
func (g *Gate) Refresh(now time.Time) {
	s := readSnapshot(g.config.StatePath)
	g.mu.Lock()
	defer g.mu.Unlock()
	previousInactive := g.state.reason(now) == "" && g.state.active == "false"
	if s.reason(now) == "" && s.active == "false" {
		if !previousInactive || g.inactiveSince.IsZero() {
			g.inactiveSince = now
		}
	} else {
		g.inactiveSince = time.Time{}
	}
	g.state = s
	g.logLocked(now)
}

func (g *Gate) Watch(ctx context.Context) {
	ticker := time.NewTicker(g.config.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			g.Refresh(time.Now())
		}
	}
}

func (g *Gate) statusLocked(now time.Time) Status {
	s := Status{State: g.state.active, Game: g.state.game, Mode: "blocked", ActiveRequests: g.active, Drained: g.active == 0, UpdatedAt: g.state.updated, CachedAt: g.state.cached}
	s.Reason = g.state.reason(now)
	if s.Reason != "" {
		s.State = "unknown"
		s.Game = ""
	}
	if g.stopping {
		s.Reason = "shutting_down"
		return s
	}
	if s.Reason != "" {
		return s
	}
	if s.State == "true" {
		s.Reason = "game_active"
		return s
	}
	remaining := g.config.RestoreDelay - now.Sub(g.inactiveSince)
	if g.inactiveSince.IsZero() || remaining > 0 {
		s.Reason = "restore_delay"
		if remaining > 0 {
			s.RestoreAfterMS = remaining.Milliseconds() + 1
		}
		return s
	}
	s.Mode = "open"
	s.Reason = "inactive"
	return s
}

func (g *Gate) Status() Status {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.statusLocked(time.Now())
}

func (g *Gate) logLocked(now time.Time) {
	s := g.statusLocked(now)
	key := s.Mode + ":" + s.Reason
	if key != g.lastLog {
		if g.config.Logger != nil {
			g.config.Logger.Printf("admission=%s reason=%s active_requests=%d", s.Mode, s.Reason, s.ActiveRequests)
		}
		g.lastLog = key
	}
}

// BeginShutdown closes admission before net/http starts draining connections.
func (g *Gate) BeginShutdown() {
	g.mu.Lock()
	g.stopping = true
	g.logLocked(time.Now())
	g.mu.Unlock()
}

func (g *Gate) CloseIdleConnections() { g.transport.CloseIdleConnections() }

// Only these exact read-only routes bypass admission. Unknown/new backend routes
// are gated by default, including model loading and administrative mutations.
func readOnly(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if r.URL.RawQuery != "" || r.URL.EscapedPath() != r.URL.Path {
		return false
	}
	switch r.URL.Path {
	case "/", "/health", "/api/version", "/api/tags", "/api/ps", "/v1/models":
		return true
	default:
		return false
	}
}

func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/gate/status" || r.URL.Path == "/gate/health" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Use GET or HEAD.")
			return
		}
		if r.URL.Path == "/gate/health" {
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
		writeJSON(w, http.StatusOK, g.Status())
		return
	}
	if readOnly(r) {
		g.proxy.ServeHTTP(w, r)
		return
	}
	g.mu.Lock()
	s := g.statusLocked(time.Now())
	if s.Mode != "open" {
		g.mu.Unlock()
		w.Header().Set("Retry-After", "2")
		writeBackendError(w, r, http.StatusServiceUnavailable, s.Reason, "Inference is paused: "+s.Reason+".")
		return
	}
	g.active++
	g.mu.Unlock()
	defer func() { g.mu.Lock(); g.active--; g.mu.Unlock() }()
	g.proxy.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}

type errorDetail struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
}

func writeError(w http.ResponseWriter, code int, reason, message string) {
	writeJSON(w, code, struct {
		Error errorDetail `json:"error"`
	}{errorDetail{message, "inference_gate", reason}})
}

func writeBackendError(w http.ResponseWriter, r *http.Request, code int, reason, message string) {
	// Ollama native clients decode error as a string. OpenAI clients expect an object.
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeJSON(w, code, struct {
			Error string `json:"error"`
			Type  string `json:"type"`
			Code  string `json:"code"`
		}{message, "inference_gate", reason})
		return
	}
	writeError(w, code, reason, message)
}
