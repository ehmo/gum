package auditlog

import (
	"sync"
	"testing"
	"time"
)

func TestArchiveOrderLessNumericSuffix(t *testing.T) {
	if !archiveOrderLess("audit.2026-12-09T000000Z.jsonl", "audit.2026-12-09T000000Z.1.jsonl") {
		t.Error("base archive should sort before .1 collision suffix")
	}
	if !archiveOrderLess("audit.2026-12-09T000000Z.2.jsonl", "audit.2026-12-09T000000Z.10.jsonl") {
		t.Error(".2 suffix should sort before .10 suffix")
	}
	if !archiveOrderLess("audit.2026-12-08T000000Z.5.jsonl", "audit.2026-12-09T000000Z.jsonl") {
		t.Error("earlier timestamp should sort first")
	}
}

func TestAsyncWriterConcurrentAppendAndCloseNoPanic(t *testing.T) {
	w, err := New(t.TempDir(), WithBufferedChannel(16), WithDrainTimeout(50*time.Millisecond))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				w.Append(map[string]any{"op_id": "test.op", "worker": id, "seq": j})
			}
		}(i)
	}
	_ = w.Close()
	wg.Wait()
}
