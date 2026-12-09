package profile

import (
	"reflect"
	"testing"
)

func TestTruncateStringsDeterministicallyOverwritesUpstreamFalse(t *testing.T) {
	spec := &TruncateStringsSpec{DefaultChars: 5}
	for i := 0; i < 50; i++ {
		in := map[string]any{
			"body":           "abcdefghij",
			"body_truncated": false,
		}
		got := applyTruncateStrings(in, spec, "").(map[string]any)
		if got["body_truncated"] != true {
			t.Fatalf("iteration %d: body_truncated = %v; want true", i, got["body_truncated"])
		}
	}
}

func TestSplitTopLevelCommasEscapedBackslashAndTraversalGuard(t *testing.T) {
	got := splitTopLevelCommas(`a = "foo\\", b = 2`)
	want := []string{`a = "foo\\"`, ` b = 2`}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("splitTopLevelCommas = %q; want %q", got, want)
	}
	if p, f, ok, err := lookupInDir(t.TempDir(), "../escape"); p != nil || f != nil || ok || err != nil {
		t.Errorf("lookupInDir traversal = (%v,%v,%v,%v); want all zero", p, f, ok, err)
	}
}
