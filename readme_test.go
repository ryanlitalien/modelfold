package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestReadmeTruncationKeepsWholeCharacters(t *testing.T) {
	p := filepath.Join(t.TempDir(), "README.txt")
	if err := os.WriteFile(p, []byte(strings.Repeat("a", 3999)+strings.Repeat("é", 50)), 0o644); err != nil {
		t.Fatal(err)
	}
	_, notes := parseReadmeMetadata(p)
	if !utf8.ValidString(notes) {
		t.Fatalf("notes contain a split character: %q", notes[len(notes)-8:])
	}
	if want := strings.Repeat("a", 3999) + "…"; notes != want {
		t.Fatalf("unexpected cut: got %d bytes, want %d", len(notes), len(want))
	}
}
