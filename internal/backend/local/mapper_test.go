package local

import (
	"strings"
	"testing"
)

func TestMapperRoundTrip(t *testing.T) {
	keys := []string{
		"simple.txt",
		"path/to/file name.txt",
		"中文/视频.mp4",
		"a+b/c%d",
		"dir/",
	}
	m := Mapper{}
	for _, key := range keys {
		rel, hashed, err := m.MapKey(key)
		if err != nil {
			t.Fatalf("MapKey(%q): %v", key, err)
		}
		if hashed {
			t.Fatalf("unexpected hash fallback for %q", key)
		}
		meta := &Meta{Dir: strings.HasSuffix(key, "/")}
		got, err := m.KeyFromRel(rel, meta)
		if err != nil {
			t.Fatalf("KeyFromRel(%q): %v", rel, err)
		}
		if got != key {
			t.Errorf("round trip = %q, want %q", got, key)
		}
	}
}

func TestMapperHashFallback(t *testing.T) {
	key := strings.Repeat("a", 300)
	m := Mapper{}
	rel, hashed, err := m.MapKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if !hashed || !strings.HasPrefix(rel, "_hash/") {
		t.Fatalf("expected hash fallback, got rel=%q hashed=%v", rel, hashed)
	}
	meta := &Meta{Key: key, Hashed: true}
	got, err := m.KeyFromRel(rel, meta)
	if err != nil || got != key {
		t.Fatalf("hash round trip = %q, %v", got, err)
	}
}

func TestMapperRejectsReservedPrefix(t *testing.T) {
	if _, _, err := (Mapper{}).MapKey(".luxi_meta/secret"); err == nil {
		t.Fatal("expected reserved prefix rejection")
	}
}
