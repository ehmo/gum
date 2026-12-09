package embed

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSearchHandlesZeroAvgDLAndUnknownTerms(t *testing.T) {
	emptyIdx := &Index{params: indexParams{N: 1, AvgDL: 0}, docs: []indexDoc{{OpID: "a"}}}
	if got := emptyIdx.Search("gmail", 5); got != nil {
		t.Errorf("Search with AvgDL=0 = %v; want nil", got)
	}

	idx := &Index{
		params: indexParams{K1: bm25K1, B: bm25B, N: 1, AvgDL: 1},
		docs:   []indexDoc{{OpID: "gmail.list", Length: 1, Tokens: map[string]int{"gmail": 1}}},
		df:     map[string]int{"gmail": 1},
	}
	if got := idx.Search("nonexistentterm", 5); got != nil {
		t.Errorf("Search with unknown term = %v; want nil", got)
	}
}

func TestLoadRejectsInvalidMetadata(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "index.json")
	if err := os.WriteFile(path, []byte(`{"version":"bm25-only-v1","params":{"n":99,"avg_dl":0},"docs":[],"df":null}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := Load(dir); !errors.Is(err, ErrIndexCorrupt) {
		t.Fatalf("Load invalid metadata err = %v; want ErrIndexCorrupt", err)
	}
}
