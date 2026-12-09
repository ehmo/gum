package jcs

import "testing"

func TestUTF16LessSurrogatePairOrder(t *testing.T) {
	// Two keys with the same leading astral character (surrogate pair) exercise
	// both high-surrogate and low-surrogate paths in utf16Less.
	if !utf16Less("😀a", "😀b") {
		t.Error("expected 😀a < 😀b")
	}
	if utf16Less("😀b", "😀a") {
		t.Error("expected !(😀b < 😀a)")
	}
	// Astral U+1F600 (high surrogate 0xD83D) sorts BEFORE BMP U+E000 in UTF-16.
	if !utf16Less("😀", "\uE000") {
		t.Error("expected astral U+1F600 < U+E000 in UTF-16 order")
	}
}
