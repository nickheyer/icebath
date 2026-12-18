package logx

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

// TestTheTerminalShowsFromTheLevelSaid verifies that console output ignores records below the configured level and skips Told records.
func TestTheTerminalShowsFromTheLevelSaid(t *testing.T) {
	var drawn bytes.Buffer
	terminal := shown{console: zerolog.ConsoleWriter{Out: &drawn, NoColor: true}}
	t.Cleanup(func() { Show(zerolog.Disabled) })
	record := func(level, message, more string) []byte {
		return []byte(`{"level":"` + level + `","message":"` + message + `"` + more + "}\n")
	}
	if least := zerolog.Level(Out().shown.Load()); least != zerolog.Disabled {
		t.Fatalf("initial console level = %s, want disabled", least)
	}
	terminal.WriteLevel(zerolog.ErrorLevel, record("error", "before Show", ""))
	terminal.Write(record("info", "unleveled before Show", ""))
	if drawn.Len() > 0 {
		t.Fatalf("console output before Show() = %q, want empty", drawn.String())
	}
	Show(zerolog.InfoLevel)
	terminal.WriteLevel(zerolog.DebugLevel, record("debug", "a step", ""))
	terminal.WriteLevel(zerolog.InfoLevel, record("info", "what happens", ""))
	terminal.WriteLevel(zerolog.WarnLevel, record("warn", "already printed", `,"`+Told+`":true`))
	terminal.Write(record("info", "unleveled record", ""))
	for message, wanted := range map[string]bool{"a step": false, "what happens": true, "already printed": false,
		"unleveled record": true} {
		if strings.Contains(drawn.String(), message) != wanted {
			t.Errorf("record %q visibility mismatch (want %t): %q", message, wanted, drawn.String())
		}
	}
	drawn.Reset()
	Show(zerolog.Disabled)
	terminal.WriteLevel(zerolog.PanicLevel, record("panic", "the worst", ""))
	terminal.Write(record("info", "with no level", ""))
	if drawn.Len() > 0 {
		t.Fatalf("console output when disabled = %q, want empty", drawn.String())
	}
}

// TestRecordsAreKeptUntilTakenAndDrawnAfter verifies that keeper buffers records until Held() is called and writes subsequent records to
// terminal.
func TestRecordsAreKeptUntilTakenAndDrawnAfter(t *testing.T) {
	var drawn bytes.Buffer
	sink := &Sink{}
	early := keeper{sink: sink, terminal: shown{console: zerolog.ConsoleWriter{Out: &drawn, NoColor: true}}}
	Show(zerolog.InfoLevel)
	t.Cleanup(func() { Show(zerolog.Disabled) })
	early.WriteLevel(zerolog.InfoLevel, []byte(`{"level":"info","message":"before the logs opened"}`+"\n"))
	if drawn.Len() > 0 {
		t.Fatalf("terminal output before Held() = %q, want empty", drawn.String())
	}
	if held := sink.Held(); len(held) != 1 || !strings.Contains(string(held[0]), "before the logs opened") {
		t.Fatalf("Held() returned %q, want 1 record", held)
	}
	early.WriteLevel(zerolog.DebugLevel, []byte(`{"level":"debug","message":"a late step"}`+"\n"))
	early.WriteLevel(zerolog.InfoLevel, []byte(`{"level":"info","message":"after the logs closed"}`+"\n"))
	if said := drawn.String(); strings.Contains(said, "a late step") || !strings.Contains(said, "after the logs closed") {
		t.Errorf("terminal output after Held() = %q", said)
	}
	if held := sink.Held(); len(held) != 0 {
		t.Errorf("Held() after drain returned %d records, want 0", len(held))
	}
}
