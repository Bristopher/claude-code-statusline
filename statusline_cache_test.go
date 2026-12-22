package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func readState(t *testing.T, home, id string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(home, ".claude", ".cache-state", id+".json"))
	if err != nil {
		t.Fatalf("state file missing: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestWriteCacheStateWritesAuthoritativePayload(t *testing.T) {
	home := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	writeCacheState(home, "abc-123", EpochOrISO(1_800_003_000), 4, "1h", true, 90000, now)
	m := readState(t, home, "abc-123")
	if m["expires_at"].(float64) != 1_800_003_000 || m["ttl"] != "1h" || m["requests"].(float64) != 4 ||
		m["warm"] != true || m["recache_tokens_if_cold"].(float64) != 90000 || m["written_at"].(float64) != 1_800_000_000 {
		t.Fatalf("unexpected payload: %v", m)
	}
	ents, _ := os.ReadDir(filepath.Join(home, ".claude", ".cache-state"))
	if len(ents) != 1 {
		t.Fatalf("tmp file left behind: %v", ents)
	}
}

func TestWriteCacheStateSkipsNonAuthoritative(t *testing.T) {
	home := t.TempDir()
	now := time.Now()
	writeCacheState(home, "s1", 0, 3, "1h", true, 0, now)             // no expiry
	writeCacheState(home, "s2", 1_800_003_000, 0, "1h", true, 0, now) // no requests yet
	writeCacheState(home, "", 1_800_003_000, 3, "1h", true, 0, now)   // no id
	writeCacheState(home, "../evil", 1_800_003_000, 3, "1h", true, 0, now)
	dir := filepath.Join(home, ".claude", ".cache-state")
	if ents, err := os.ReadDir(dir); err == nil && len(ents) != 0 {
		t.Fatalf("expected nothing written, got %v", ents)
	}
}

func TestWriteCacheStateOverwrites(t *testing.T) {
	home := t.TempDir()
	writeCacheState(home, "s1", 1_800_001_000, 1, "1h", false, 0, time.Unix(1_800_000_000, 0))
	writeCacheState(home, "s1", 1_800_009_000, 2, "1h", true, 0, time.Unix(1_800_005_400, 0))
	if m := readState(t, home, "s1"); m["expires_at"].(float64) != 1_800_009_000 {
		t.Fatalf("not overwritten: %v", m)
	}
}
