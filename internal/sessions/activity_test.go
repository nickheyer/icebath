package sessions

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestActivityVocabulary verifies ActivityMax and the five provenance wire values.
func TestActivityVocabulary(t *testing.T) {
	if ActivityMax != 120 {
		t.Fatalf("ActivityMax = %d, want 120", ActivityMax)
	}
	want := []string{"unknown", "agent.compression", "agent.compression_timeout", "agent.compression_cooldown", "agent.compression_turnhold"}
	got := []string{ProvenanceUnknown, ProvenanceCompression, ProvenanceCompressionTimeout, ProvenanceCompressionCooldown,
		ProvenanceCompressionTurnhold}
	if strings.Join(got, ",") != strings.Join(want, ",") || strings.Join(provenances[:], ",") != strings.Join(want, ",") {
		t.Fatalf("provenances = %v / %v, want %v", got, provenances, want)
	}
	for _, provenance := range want {
		if normalized := NormalizeProvenance(provenance); normalized != provenance {
			t.Errorf("NormalizeProvenance(%q) = %q, want %q", provenance, normalized, provenance)
		}
	}
}

// TestBoundActivity verifies whitespace trimming, UTF-8 sanitization, and 120-rune truncation.
func TestBoundActivity(t *testing.T) {
	for _, c := range []struct{ description, want string }{
		{"", ""},
		{"   ", ""},
		{" walking ", "walking"},
		{strings.Repeat("x", 119), strings.Repeat("x", 119)},
		{strings.Repeat("x", 120), strings.Repeat("x", 120)},
		{strings.Repeat("x", 121), strings.Repeat("x", 117) + "..."},
		{" " + strings.Repeat("y", 120) + " ", strings.Repeat("y", 120)},
		{strings.Repeat("z", 500), strings.Repeat("z", 117) + "..."},
		{strings.Repeat("x", ActivityMax+80), strings.Repeat("x", 117) + "..."},
		// Budget counts runes rather than bytes.
		{strings.Repeat("\U000000e9", 120), strings.Repeat("\U000000e9", 120)},
		{strings.Repeat("\U000000e9", 121), strings.Repeat("\U000000e9", 117) + "..."},
		// PyStrip removes Unicode whitespace and 0x1c-0x1f separators at boundaries while preserving interior text.
		{"\x1c\U00003000\t reading a file \U000000a0\x1f\n", "reading a file"},
		{"line one\nline two", "line one\nline two"},
		{"\x00 kept", "\x00 kept"},
		// Truncation preserves whitespace immediately preceding the cut point.
		{strings.Repeat("a", 116) + "  " + strings.Repeat("b", 10), strings.Repeat("a", 116) + " ..."},
		{strings.Repeat("a", 116) + "\x1f" + strings.Repeat("b", 10), strings.Repeat("a", 116) + "\x1f..."},
		// Invalid UTF-8 sequences collapse to one replacement rune per invalid run.
		{"tool \xff\xfe ran", "tool " + string(utf8.RuneError) + " ran"},
		{"\xff" + strings.Repeat("x", 130), string(utf8.RuneError) + strings.Repeat("x", 116) + "..."},
	} {
		got := BoundActivity(c.description)
		if got != c.want {
			t.Errorf("BoundActivity(%q) = %q, want %q", c.description, got, c.want)
		}
		if n := utf8.RuneCountInString(got); n > ActivityMax || !utf8.ValidString(got) {
			t.Errorf("BoundActivity(%q) rune count = %d (max %d), valid UTF-8 = %v", c.description, n, ActivityMax, utf8.ValidString(got))
		}
	}
}

// TestNormalizeProvenance verifies exact case-sensitive matching after trimming whitespace.
func TestNormalizeProvenance(t *testing.T) {
	for provenance, want := range map[string]string{
		"":                           ProvenanceUnknown,
		"  ":                         ProvenanceUnknown,
		"unknown":                    ProvenanceUnknown,
		"bogus":                      ProvenanceUnknown,
		"not-a-real-source":          ProvenanceUnknown,
		"agent.activity":             ProvenanceUnknown,
		"tool":                       ProvenanceUnknown,
		"AGENT.COMPRESSION":          ProvenanceUnknown,
		"agent.compression_TURNHOLD": ProvenanceUnknown,
		"agent. compression":         ProvenanceUnknown,
		" agent.compression ":        ProvenanceCompression,
		"agent.compression\n":        ProvenanceCompression,
		"agent.compression_timeout":  ProvenanceCompressionTimeout,
		"\x1cagent.compression_cooldown\U00003000": ProvenanceCompressionCooldown,
		"\tagent.compression_turnhold":             ProvenanceCompressionTurnhold,
	} {
		if got := NormalizeProvenance(provenance); got != want {
			t.Errorf("NormalizeProvenance(%q) = %q, want %q", provenance, got, want)
		}
	}
}

// TestTerminalCompression verifies which provenance values indicate compression has stopped.
func TestTerminalCompression(t *testing.T) {
	for provenance, want := range map[string]bool{
		ProvenanceCompressionTimeout:               true,
		ProvenanceCompressionCooldown:              true,
		ProvenanceCompressionTurnhold:              true,
		" " + ProvenanceCompressionTurnhold + "\n": true,
		ProvenanceCompression:                      false,
		ProvenanceUnknown:                          false,
		"":                                         false,
		"bogus":                                    false,
		"AGENT.COMPRESSION_TIMEOUT":                false,
	} {
		if got := TerminalCompression(provenance); got != want {
			t.Errorf("TerminalCompression(%q) = %v, want %v", provenance, got, want)
		}
	}
}
