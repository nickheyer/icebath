package sessions

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestActivityVocabulary checks the description budget and that the provenance vocabulary is the five wire values the store keeps,
// unknown first, each kept as it is
func TestActivityVocabulary(t *testing.T) {
	if ActivityMax != 120 {
		t.Fatalf("ActivityMax is %d, and the description budget is 120 characters", ActivityMax)
	}
	want := []string{"unknown", "agent.compression", "agent.compression_timeout", "agent.compression_cooldown", "agent.compression_turnhold"}
	got := []string{ProvenanceUnknown, ProvenanceCompression, ProvenanceCompressionTimeout, ProvenanceCompressionCooldown,
		ProvenanceCompressionTurnhold}
	if strings.Join(got, ",") != strings.Join(want, ",") || strings.Join(provenances[:], ",") != strings.Join(want, ",") {
		t.Fatalf("the provenances are %v and %v, want %v", got, provenances, want)
	}
	for _, provenance := range want {
		if normalized := NormalizeProvenance(provenance); normalized != provenance {
			t.Errorf("NormalizeProvenance(%q) = %q, want the value itself", provenance, normalized)
		}
	}
}

// TestBoundActivity checks the upstream vectors of the description budget and the rules around them: the ends lose the white space that
// Python strips, a text of up to 120 characters stays whole, and a longer one keeps 117 characters and three periods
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
		// The budget counts characters, not bytes
		{strings.Repeat("\U000000e9", 120), strings.Repeat("\U000000e9", 120)},
		{strings.Repeat("\U000000e9", 121), strings.Repeat("\U000000e9", 117) + "..."},
		// Python's strip cuts Unicode spaces and the separators from 0x1c to 0x1f, and leaves the inside of the text alone
		{"\x1c\U00003000\t reading a file \U000000a0\x1f\n", "reading a file"},
		{"line one\nline two", "line one\nline two"},
		{"\x00 kept", "\x00 kept"},
		// White space that the cut leaves at the end of the kept characters goes before the periods
		{strings.Repeat("a", 116) + "  " + strings.Repeat("b", 10), strings.Repeat("a", 116) + "..."},
		{strings.Repeat("a", 116) + "\x1f" + strings.Repeat("b", 10), strings.Repeat("a", 116) + "..."},
		// Bytes that are not UTF-8 become one replacement character for each run
		{"tool \xff\xfe ran", "tool " + string(utf8.RuneError) + " ran"},
		{"\xff" + strings.Repeat("x", 130), string(utf8.RuneError) + strings.Repeat("x", 116) + "..."},
	} {
		got := BoundActivity(c.description)
		if got != c.want {
			t.Errorf("BoundActivity(%q) = %q, want %q", c.description, got, c.want)
		}
		if n := utf8.RuneCountInString(got); n > ActivityMax || !utf8.ValidString(got) {
			t.Errorf("BoundActivity(%q) keeps %d characters, valid UTF-8 %v", c.description, n, utf8.ValidString(got))
		}
	}
}

// TestNormalizeProvenance checks the upstream vectors: a member matches exactly and with case once the ends lose their white space, and
// anything else is unknown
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

// TestTerminalCompression checks that a timeout, a block and a turn hold end the compressing time, with or without white space around
// them, and that the heartbeat, unknown and any other source do not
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
