package gate

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func stateData(active, game string, updated, cached int64) string {
	return fmt.Sprintf("active=%s\ngame=\"%s\"\nupdated_at=%d\ncached_at=%d\n", active, game, updated, cached)
}

func TestSnapshotFormat(t *testing.T) {
	// Match precisely the escaping used by the C cache writer.
	valid := "active=true\ngame=\"Game \\\"Test\\\" \\\\ \\$ \\`\"\nupdated_at=100\ncached_at=101\n"
	s, err := parseSnapshot([]byte(valid))
	if err != nil || s.game != "Game \"Test\" \\ $ `" {
		t.Fatalf("parse title: %#v, %v", s, err)
	}
	for _, text := range []string{valid, strings.ReplaceAll(valid, "\n", "\r\n"), stateData("unknown", "", 0, 101), stateData("false", "", 100, 101)} {
		if _, err := parseSnapshot([]byte(text)); err != nil {
			t.Errorf("valid snapshot rejected: %q: %v", text, err)
		}
	}
	invalid := map[string]string{
		"empty":              "",
		"truncated":          strings.TrimSuffix(valid, "\n"),
		"duplicate":          strings.Replace(valid, "cached_at=101", "updated_at=101", 1),
		"extra":              valid + "extra=1\n",
		"missing":            strings.Replace(valid, "cached_at=101\n", "", 1),
		"invalid state":      strings.Replace(valid, "active=true", "active=yes", 1),
		"negative timestamp": strings.Replace(valid, "updated_at=100", "updated_at=-1", 1),
		"overflow":           strings.Replace(valid, "updated_at=100", "updated_at=99999999999999999999999", 1),
		"signed":             strings.Replace(valid, "updated_at=100", "updated_at=+100", 1),
		"unquoted":           stateData("true", "", 100, 101),
		"unknown escape":     stateData("true", `bad\n`, 100, 101),
		"unescaped quote":    stateData("true", `bad"title`, 100, 101),
		"control":            stateData("true", "bad\t", 100, 101),
		"nul":                stateData("true", "bad\x00", 100, 101),
		"invalid utf8":       stateData("true", "\xff", 100, 101),
		"long title":         stateData("true", strings.Repeat("a", 2048), 100, 101),
		"inactive title":     stateData("false", "game", 100, 101),
		"too large":          strings.Repeat("x", maxSnapshot+1) + "\n",
	}
	invalid["unquoted"] = strings.Replace(invalid["unquoted"], `game=""`, "game=foo", 1)
	for name, text := range invalid {
		t.Run(name, func(t *testing.T) {
			if _, err := parseSnapshot([]byte(text)); err == nil {
				t.Fatalf("accepted %q", text)
			}
		})
	}
}

func TestSnapshotFreshness(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, tc := range []struct {
		name   string
		s      snapshot
		reason string
	}{
		{"fresh", snapshot{active: "false", updated: 910, cached: 990}, ""},
		{"stale source", snapshot{active: "false", updated: 909, cached: 1000}, "source_stale"},
		{"stale cache", snapshot{active: "false", updated: 1000, cached: 989}, "cache_stale"},
		{"future source", snapshot{active: "false", updated: 1001, cached: 1000}, "source_timestamp_invalid"},
		{"future cache", snapshot{active: "false", updated: 1000, cached: 1001}, "cache_timestamp_invalid"},
		{"zero source", snapshot{active: "false", updated: 0, cached: 1000}, "source_timestamp_invalid"},
		{"zero cache", snapshot{active: "false", updated: 1000, cached: 0}, "cache_timestamp_invalid"},
		{"unknown", snapshot{active: "unknown", updated: 0, cached: 1000}, "state_unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.s.reason(now); got != tc.reason {
				t.Fatalf("got %q, want %q", got, tc.reason)
			}
		})
	}
}

func FuzzSnapshot(f *testing.F) {
	f.Add([]byte(stateData("true", `Game \\"title`, 100, 101)))
	f.Add([]byte(stateData("unknown", "", 0, 101)))
	f.Fuzz(func(t *testing.T, data []byte) {
		s, err := parseSnapshot(data)
		if err != nil {
			return
		}
		if s.active != "true" && s.active != "false" && s.active != "unknown" {
			t.Fatal("invalid active")
		}
		if len(s.game) > 2047 {
			t.Fatal("unbounded title")
		}
	})
}
