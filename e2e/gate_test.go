// These tests build and execute the real CLI with a race-instrumented proxy.
// The fake backend speaks HTTP and streams bytes; no model/GPU is required.
package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "inference-gate-e2e-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	binary = filepath.Join(dir, "inference-gate")
	cmd := exec.Command("go", "build", "-race", "-o", binary, "./cmd/inference-gate")
	cmd.Dir = ".."
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build CLI: %v\n%s", err, out)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type process struct {
	cmd          *exec.Cmd
	done         chan struct{}
	err          error
	url, logPath string
}

func start(t *testing.T, state, backend string, extra ...string) *process {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "gate.log")
	file, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	args := []string{"-listen=127.0.0.1:0", "-backend=" + backend, "-state=" + state, "-poll=10ms", "-restore-delay=150ms", "-shutdown-timeout=2s"}
	args = append(args, extra...)
	cmd := exec.Command(binary, args...)
	cmd.Stdout = file
	cmd.Stderr = file
	cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0")
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &process{cmd: cmd, done: make(chan struct{}), logPath: logPath}
	go func() { p.err = cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = cmd.Process.Kill()
			<-p.done
		}
		if b, _ := os.ReadFile(logPath); bytes.Contains(b, []byte("DATA RACE")) {
			t.Errorf("child data race:\n%s", b)
		}
	})
	re := regexp.MustCompile(`listening on (http://127\.0\.0\.1:[0-9]+)`)
	await(t, func() bool {
		select {
		case <-p.done:
			b, _ := os.ReadFile(logPath)
			t.Fatalf("gate exited during startup: %v\n%s", p.err, b)
		default:
		}
		b, _ := os.ReadFile(logPath)
		match := re.FindSubmatch(b)
		if len(match) == 2 {
			p.url = string(match[1])
			return true
		}
		return false
	})
	return p
}

func (p *process) wait(t *testing.T, wantSuccess bool) {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		t.Fatal("gate did not exit")
	}
	if (p.err == nil) != wantSuccess {
		b, _ := os.ReadFile(p.logPath)
		t.Fatalf("exit err=%v, want success=%v\n%s", p.err, wantSuccess, b)
	}
}

func await(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not reached within 5s")
}

func publish(t *testing.T, path, active string, updated, cached int64) {
	t.Helper()
	title := ""
	if active == "true" {
		title = "Zenless Zone Zero"
	}
	text := fmt.Sprintf("active=%s\ngame=\"%s\"\nupdated_at=%d\ncached_at=%d\n", active, title, updated, cached)
	if err := os.WriteFile(path+".tmp", []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
}

func fresh(t *testing.T, path, active string) {
	t.Helper()
	n := time.Now().Unix()
	publish(t, path, active, n, n)
}

type status struct {
	Mode, Reason, State, Game string
	ActiveRequests            int `json:"active_requests"`
	Drained                   bool
}

var client = &http.Client{Timeout: 4 * time.Second}

func getStatus(t *testing.T, p *process) status {
	t.Helper()
	r, err := client.Get(p.url + "/gate/status")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	var s status
	if err = json.NewDecoder(r.Body).Decode(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func expectRequest(t *testing.T, p *process, method, path string, want int, contains string) {
	t.Helper()
	req, _ := http.NewRequest(method, p.url+path, strings.NewReader(`{"model":"test","prompt":"hi"}`))
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != want || !strings.Contains(string(b), contains) {
		t.Fatalf("%s %s: %d %s, want %d containing %q", method, path, res.StatusCode, b, want, contains)
	}
	if want == 503 && (res.Header.Get("Retry-After") == "" || res.Header.Get("Cache-Control") != "no-store") {
		t.Fatal("blocked response missing retry/cache headers")
	}
	if want >= 400 {
		var payload map[string]any
		if err := json.Unmarshal(b, &payload); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(path, "/api/") {
			if _, ok := payload["error"].(string); !ok {
				t.Fatalf("native Ollama error is not a string: %s", b)
			}
		} else {
			if _, ok := payload["error"].(map[string]any); !ok {
				t.Fatalf("OpenAI error is not an object: %s", b)
			}
		}
	}
}

func TestE2EPolicyStreamingRecoveryAndRestart(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	releaseStream := func() { once.Do(func() { close(release) }) }
	defer releaseStream()
	var hits atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/v1/chat/completions" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: first\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-release:
				fmt.Fprint(w, "data: last\n\ndata: [DONE]\n\n")
			case <-r.Context().Done():
			}
			return
		}
		fmt.Fprint(w, `{"response":"ok"}`)
	}))
	t.Cleanup(backend.Close)
	path := filepath.Join(t.TempDir(), "gamestatus")
	fresh(t, path, "false")
	p := start(t, path, backend.URL)
	await(t, func() bool { return getStatus(t, p).Mode == "open" })
	expectRequest(t, p, "POST", "/api/generate", 200, "ok")
	res, err := client.Post(p.url+"/v1/chat/completions", "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	reader := bufio.NewReader(res.Body)
	line, err := reader.ReadString('\n')
	if err != nil || line != "data: first\n" {
		t.Fatalf("first chunk: %q %v", line, err)
	}
	fresh(t, path, "true")
	await(t, func() bool {
		s := getStatus(t, p)
		return s.Reason == "game_active" && s.ActiveRequests == 1 && !s.Drained && s.Game == "Zenless Zone Zero"
	})
	before := hits.Load()
	expectRequest(t, p, "POST", "/api/generate", 503, "game_active")
	expectRequest(t, p, "POST", "/v1/chat/completions", 503, "game_active")
	if hits.Load() != before {
		t.Fatal("blocked request reached backend")
	}
	expectRequest(t, p, "GET", "/v1/models", 200, "ok")
	releaseStream()
	tail, err := io.ReadAll(reader)
	if err != nil || !strings.Contains(string(tail), "[DONE]") {
		t.Fatalf("stream did not finish while blocked: %q %v", tail, err)
	}
	await(t, func() bool { return getStatus(t, p).Drained })
	fresh(t, path, "false")
	await(t, func() bool { return getStatus(t, p).Reason == "restore_delay" })
	expectRequest(t, p, "POST", "/api/generate", 503, "restore_delay")
	await(t, func() bool { return getStatus(t, p).Mode == "open" })
	expectRequest(t, p, "POST", "/api/generate", 200, "ok")
	n := time.Now().Unix()
	publish(t, path, "false", n, n-11)
	await(t, func() bool { return getStatus(t, p).Reason == "cache_stale" })
	expectRequest(t, p, "POST", "/api/generate", 503, "cache_stale")
	// An active state must survive a gate restart without ever trusting old policy.
	fresh(t, path, "true")
	await(t, func() bool { return getStatus(t, p).Reason == "game_active" })
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	p.wait(t, true)
	p = start(t, path, backend.URL)
	expectRequest(t, p, "POST", "/api/generate", 503, "game_active")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	await(t, func() bool { return getStatus(t, p).Reason == "state_unavailable" })
	expectRequest(t, p, "POST", "/api/generate", 503, "state_unavailable")
	fresh(t, path, "false")
	await(t, func() bool { return getStatus(t, p).Mode == "open" })
	backend.Close()
	expectRequest(t, p, "POST", "/api/generate", 502, "backend_unavailable")
	if !getStatus(t, p).Drained {
		t.Fatal("backend failure leaked active request")
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	p.wait(t, true)
}

func TestE2EShutdownDrainsAndTimesOut(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(fmt.Sprintf("timeout=%v", timeout), func(t *testing.T) {
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			backendCanceled := make(chan struct{})
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				fmt.Fprintln(w, `{"response":"first"}`)
				w.(http.Flusher).Flush()
				select {
				case <-release:
					fmt.Fprintln(w, `{"done":true}`)
				case <-r.Context().Done():
					close(backendCanceled)
				}
			}))
			t.Cleanup(backend.Close)
			path := filepath.Join(t.TempDir(), "gamestatus")
			fresh(t, path, "false")
			extra := []string{"-restore-delay=0s"}
			if timeout {
				extra = append(extra, "-shutdown-timeout=100ms")
			}
			p := start(t, path, backend.URL, extra...)
			res, err := client.Post(p.url+"/api/generate", "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			reader := bufio.NewReader(res.Body)
			line, err := reader.ReadString('\n')
			if err != nil || !strings.Contains(line, "first") {
				t.Fatalf("stream: %q %v", line, err)
			}
			if s := getStatus(t, p); s.ActiveRequests != 1 {
				t.Fatal(s)
			}
			if err = p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			if timeout {
				p.wait(t, false)
				select {
				case <-backendCanceled:
				case <-time.After(3 * time.Second):
					t.Fatal("forced close did not cancel backend")
				}
				return
			}
			select {
			case <-p.done:
				t.Fatal("process exited before stream drained")
			case <-time.After(50 * time.Millisecond):
			}
			unblock()
			tail, err := io.ReadAll(reader)
			if err != nil || !strings.Contains(string(tail), `"done":true`) {
				t.Fatalf("drain: %q %v", tail, err)
			}
			p.wait(t, true)
		})
	}
}

func TestE2ERejectsInvalidConfiguration(t *testing.T) {
	for _, args := range [][]string{{"-backend=ftp://localhost"}, {"-poll=0s"}, {"-restore-delay=-1s"}, {"-shutdown-timeout=0s"}, {"unexpected"}} {
		cmd := exec.Command(binary, args...)
		cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0")
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("accepted %v: %s", args, out)
		}
	}
}
