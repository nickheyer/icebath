package slash

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
)

type stubRegistrant []Command

func (s stubRegistrant) Commands(*config.Config) []Command { return s }

// TestSplitAndCommandSupportWhitespaceBoundaries verifies that Split and Registry.Command split the leading command word on any
// whitespace rune, including newlines and tabs, without truncating multi-line arguments.
func TestSplitAndCommandSupportWhitespaceBoundaries(t *testing.T) {
	for _, c := range []struct {
		text, word, rest string
		spaced           bool
	}{
		{"/plan\nbuild a parser", "/plan", "build a parser", true},
		{"/plan\r\nbuild a parser", "/plan", "\nbuild a parser", true},
		{"/plan\tbuild a parser", "/plan", "build a parser", true},
		{"/plan build a parser", "/plan", "build a parser", true},
		{"/plan", "/plan", "", false},
	} {
		word, rest, spaced := Split(c.text)
		if word != c.word || rest != c.rest || spaced != c.spaced {
			t.Errorf("Split(%q) = (%q, %q, %v), want (%q, %q, %v)", c.text, word, rest, spaced, c.word, c.rest, c.spaced)
		}
	}

	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	r := &Registry{}
	r.Register(stubRegistrant{{Name: "plan"}})
	for _, c := range []struct {
		input, arg string
	}{
		{"/plan\nbuild a parser", "build a parser"},
		{"/plan\r\nbuild\ta parser", "build\ta parser"},
		{"  /plan\tbuild\nmore  ", "build\nmore"},
		{"/plan", ""},
	} {
		cmd, arg, ok := r.Command(cfg, c.input)
		if !ok || cmd.Name != "plan" || arg != c.arg {
			t.Errorf("Command(%q) = (%q, %q, %v), want (\"plan\", %q, true)", c.input, cmd.Name, arg, ok, c.arg)
		}
	}
}
