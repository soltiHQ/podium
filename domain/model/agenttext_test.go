package model

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCapAgentText(t *testing.T) {
	const marker = "…"
	for _, tc := range []struct {
		name string
		in   string
	}{
		{"no text", ""},
		{"a short text", "agent said no"},
		{"a text of the most", strings.Repeat("x", MaxAgentTextBytes)},
		{"a text one byte over", strings.Repeat("x", MaxAgentTextBytes+1)},
		{"a text of a MiB", strings.Repeat("x", 1<<20)},
		{"two-byte runes", "a" + strings.Repeat("é", MaxAgentTextBytes)},
		{"two-byte runes, cut the other way", strings.Repeat("é", MaxAgentTextBytes)},
		{"three-byte runes", strings.Repeat("世", MaxAgentTextBytes)},
		{"three-byte runes, shifted by one", "a" + strings.Repeat("世", MaxAgentTextBytes)},
		{"three-byte runes, shifted by two", "ab" + strings.Repeat("世", MaxAgentTextBytes)},
		{"four-byte runes", strings.Repeat("😀", MaxAgentTextBytes)},
		{"four-byte runes, shifted by one", "a" + strings.Repeat("😀", MaxAgentTextBytes)},
		{"four-byte runes, shifted by two", "ab" + strings.Repeat("😀", MaxAgentTextBytes)},
		{"four-byte runes, shifted by three", "abc" + strings.Repeat("😀", MaxAgentTextBytes)},
		{"bytes that are no UTF-8", strings.Repeat("\x80", 2*MaxAgentTextBytes)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CapAgentText(tc.in)

			if len(tc.in) <= MaxAgentTextBytes {
				if got != tc.in {
					t.Fatalf("CapAgentText cut a text of %d bytes", len(tc.in))
				}
				return
			}
			if len(got) > MaxAgentTextBytes+len(marker) || !strings.HasSuffix(got, marker) {
				t.Fatalf("got %d bytes ending %q, want at most %d, ending with the marker", len(got), got[len(got)-4:], MaxAgentTextBytes+len(marker))
			}
			kept := strings.TrimSuffix(got, marker)
			if !strings.HasPrefix(tc.in, kept) {
				t.Fatal("what is kept is not the start of the text")
			}
			if utf8.ValidString(tc.in) && !utf8.ValidString(got) {
				t.Fatalf("a valid text was cut inside a rune: %q", got[len(got)-8:])
			}
			if utf8.ValidString(tc.in) && len(kept) <= MaxAgentTextBytes-utf8.UTFMax {
				t.Fatalf("kept %d bytes, a rune boundary is at most %d bytes below the limit", len(kept), utf8.UTFMax-1)
			}
			if again := CapAgentText(got); again != got {
				t.Fatal("capping a capped text changed it")
			}
		})
	}
}
