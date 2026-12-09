package cache_test

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/ehmo/gum/internal/cache"
)

func TestSQLiteWALCachePurgeAndWalk(t *testing.T) {
	path := filepath.Join(t.TempDir(), cache.HTTPWALDBFile)
	s, err := cache.OpenSQLiteWAL(cache.SQLiteConfig{Path: path})
	if err != nil {
		t.Fatalf("OpenSQLiteWAL: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if err := s.WriteSentinel(); err != nil {
		t.Fatalf("WriteSentinel: %v", err)
	}
	e1, _ := json.Marshal(cache.HTTPEntry{OpID: "gmail.users.messages.list", ETag: `"1"`, Body: []byte(`{"ok":1}`)})
	e2, _ := json.Marshal(cache.HTTPEntry{OpID: "searchconsole.sites.list", ETag: `"2"`, Body: []byte(`{"ok":2}`)})
	if err := s.Set("k1", e1, time.Hour); err != nil {
		t.Fatalf("Set k1: %v", err)
	}
	if err := s.Set("k2", e2, time.Hour); err != nil {
		t.Fatalf("Set k2: %v", err)
	}

	usage, err := cache.MeasureHTTP(s)
	if err != nil {
		t.Fatalf("MeasureHTTP: %v", err)
	}
	if usage.Entries != 2 || usage.Bytes != int64(len(e1)+len(e2)) {
		t.Fatalf("usage = %+v; want 2 entries", usage)
	}

	removed, err := cache.ClearHTTP(s, "gmail.*")
	if err != nil {
		t.Fatalf("ClearHTTP(gmail.*): %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d; want 1", removed)
	}

	// Empty match deletes 0 rows cleanly.
	if n, err := cache.ClearHTTP(s, "calendar.*"); err != nil || n != 0 {
		t.Fatalf("ClearHTTP(calendar.*) = (%d, %v); want (0, nil)", n, err)
	}

	// Sentinel must survive ClearHTTP("").
	removedAll, err := cache.ClearHTTP(s, "")
	if err != nil {
		t.Fatalf("ClearHTTP all: %v", err)
	}
	if removedAll != 1 {
		t.Fatalf("removedAll = %d; want 1", removedAll)
	}
	ok, err := s.SentinelPresent()
	if err != nil || !ok {
		t.Fatalf("sentinel lost after ClearHTTP: ok=%v err=%v", ok, err)
	}

	// Closed DB surfaces errors on both DeleteWhere and ForEachPayload.
	_ = s.Close()
	if _, err := s.DeleteWhere(func(string, []byte) bool { return true }); err == nil {
		t.Error("DeleteWhere on closed DB = nil; want error")
	}
	if err := s.ForEachPayload(func(string, []byte) {}); err == nil {
		t.Error("ForEachPayload on closed DB = nil; want error")
	}
}

func TestSemanticCacheEvictsExpiredBeforeLiveEntries(t *testing.T) {
	sc := cache.NewSemanticCache(cache.SemanticConfig{
		MaxEntries: 2,
		DefaultTTL: time.Hour,
		PerOpTTL:   map[string]time.Duration{"short": 15 * time.Millisecond},
	})
	sc.Set("hot-expired", []byte("very-large-valuable-payload"), "short")
	for i := 0; i < 5; i++ {
		_, _ = sc.Get("hot-expired")
	}
	sc.Set("live-1", []byte("a"), "long")
	time.Sleep(30 * time.Millisecond)
	// Inserting live-2 exceeds MaxEntries=2; hot-expired must be purged rather than live-1.
	sc.Set("live-2", []byte("b"), "long")
	if _, ok := sc.Get("live-1"); !ok {
		t.Error("live-1 was evicted even though hot-expired was already expired")
	}
	if _, ok := sc.Get("live-2"); !ok {
		t.Error("live-2 missing")
	}
}
