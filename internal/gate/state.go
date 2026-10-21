package gate

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	cacheMaxAge  = 10 * time.Second
	sourceMaxAge = 90 * time.Second
	maxSnapshot  = 8192
)

type snapshot struct {
	active  string
	game    string
	updated int64
	cached  int64
	problem string
}

func readSnapshot(path string) snapshot {
	// Linux/WSL: a mistaken FIFO must not hang startup or the watcher in open().
	// Regular files are unaffected by O_NONBLOCK.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return snapshot{problem: "state_unavailable"}
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return snapshot{problem: "state_invalid"}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSnapshot+1))
	if err != nil {
		return snapshot{problem: "state_unavailable"}
	}
	s, err := parseSnapshot(data)
	if err != nil {
		return snapshot{problem: "state_invalid"}
	}
	return s
}

// This is the producer's data format, not shell syntax or a general INI file.
func parseSnapshot(data []byte) (snapshot, error) {
	bad := func() (snapshot, error) { return snapshot{}, fmt.Errorf("invalid game state snapshot") }
	if len(data) == 0 || len(data) > maxSnapshot || data[len(data)-1] != '\n' || !utf8.Valid(data) {
		return bad()
	}
	lines := bytes.Split(data[:len(data)-1], []byte{'\n'})
	if len(lines) != 4 {
		return bad()
	}
	var s snapshot
	seen := make(map[string]bool, 4)
	for _, raw := range lines {
		line := strings.TrimSuffix(string(raw), "\r")
		key, value, ok := strings.Cut(line, "=")
		if !ok || seen[key] {
			return bad()
		}
		seen[key] = true
		switch key {
		case "active":
			if value != "true" && value != "false" && value != "unknown" {
				return bad()
			}
			s.active = value
		case "game":
			var err error
			s.game, err = parseTitle(value)
			if err != nil {
				return bad()
			}
		case "updated_at", "cached_at":
			if value == "" || strings.IndexFunc(value, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
				return bad()
			}
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return bad()
			}
			if key == "updated_at" {
				s.updated = n
			} else {
				s.cached = n
			}
		default:
			return bad()
		}
	}
	if s.active != "true" && s.game != "" {
		return bad()
	}
	return s, nil
}

func parseTitle(value string) (string, error) {
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return "", fmt.Errorf("unquoted title")
	}
	var out strings.Builder
	for i := 1; i < len(value)-1; i++ {
		c := value[i]
		if c == '\\' {
			i++
			if i >= len(value)-1 || !strings.ContainsRune("\\\"$`", rune(value[i])) {
				return "", fmt.Errorf("invalid escape")
			}
			c = value[i]
		} else if c == '"' {
			return "", fmt.Errorf("unescaped quote")
		}
		if c < 32 || c == 127 {
			return "", fmt.Errorf("control byte in title")
		}
		out.WriteByte(c)
		if out.Len() > 2047 {
			return "", fmt.Errorf("title too long")
		}
	}
	return out.String(), nil
}

func (s snapshot) reason(now time.Time) string {
	if s.problem != "" {
		return s.problem
	}
	n := now.Unix()
	if s.cached <= 0 || s.cached > n {
		return "cache_timestamp_invalid"
	}
	if n-s.cached > int64(cacheMaxAge/time.Second) {
		return "cache_stale"
	}
	if s.active == "unknown" {
		return "state_unknown"
	}
	if s.updated <= 0 || s.updated > n {
		return "source_timestamp_invalid"
	}
	if n-s.updated > int64(sourceMaxAge/time.Second) {
		return "source_stale"
	}
	return ""
}
