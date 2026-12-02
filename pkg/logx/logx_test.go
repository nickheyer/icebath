package logx

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

// The terminal's writer shows no record before Show said from which level it shows them, then those from that level up, a record handed
// over with no level among them, and never one whose words the person was told on the terminal already
func TestTheTerminalShowsFromTheLevelSaid(t *testing.T) {
	var drawn bytes.Buffer
	terminal := shown{console: zerolog.ConsoleWriter{Out: &drawn, NoColor: true}}
	t.Cleanup(func() { Show(zerolog.Disabled) })
	record := func(level, message, more string) []byte {
		return []byte(`{"level":"` + level + `","message":"` + message + `"` + more + "}\n")
	}
	if least := zerolog.Level(Out.shown.Load()); least != zerolog.Disabled {
		t.Fatalf("a process that said nothing of its terminal shows records from %s", least)
	}
	terminal.WriteLevel(zerolog.ErrorLevel, record("error", "before anything was said", ""))
	terminal.Write(record("info", "with no level before anything was said", ""))
	if drawn.Len() > 0 {
		t.Fatalf("the terminal showed %q before it was said what it shows", drawn.String())
	}
	Show(zerolog.InfoLevel)
	terminal.WriteLevel(zerolog.DebugLevel, record("debug", "a step", ""))
	terminal.WriteLevel(zerolog.InfoLevel, record("info", "what happens", ""))
	terminal.WriteLevel(zerolog.WarnLevel, record("warn", "told already", `,"`+Told+`":true`))
	terminal.Write(record("info", "handed over with no level", ""))
	for message, wanted := range map[string]bool{"a step": false, "what happens": true, "told already": false,
		"handed over with no level": true} {
		if strings.Contains(drawn.String(), message) != wanted {
			t.Errorf("shown is %t for %q: the terminal drew %q", !wanted, message, drawn.String())
		}
	}
	drawn.Reset()
	Show(zerolog.Disabled)
	terminal.WriteLevel(zerolog.PanicLevel, record("panic", "the worst", ""))
	terminal.Write(record("info", "with no level", ""))
	if drawn.Len() > 0 {
		t.Fatalf("a terminal that shows nothing drew %q", drawn.String())
	}
}

// The records nothing else takes are kept for the logs host and shown nowhere until it took them, whatever the terminal shows by then;
// from then on none is kept and each is drawn on the terminal as far as it shows the log
func TestRecordsAreKeptUntilTakenAndDrawnAfter(t *testing.T) {
	var drawn bytes.Buffer
	sink := &Sink{}
	early := keeper{sink: sink, terminal: shown{console: zerolog.ConsoleWriter{Out: &drawn, NoColor: true}}}
	Show(zerolog.InfoLevel)
	t.Cleanup(func() { Show(zerolog.Disabled) })
	early.WriteLevel(zerolog.InfoLevel, []byte(`{"level":"info","message":"before the logs opened"}`+"\n"))
	if drawn.Len() > 0 {
		t.Fatalf("the terminal drew %q of what is kept for the logs host", drawn.String())
	}
	if held := sink.Held(); len(held) != 1 || !strings.Contains(string(held[0]), "before the logs opened") {
		t.Fatalf("the logs host is handed %q", held)
	}
	early.WriteLevel(zerolog.DebugLevel, []byte(`{"level":"debug","message":"a late step"}`+"\n"))
	early.WriteLevel(zerolog.InfoLevel, []byte(`{"level":"info","message":"after the logs closed"}`+"\n"))
	if said := drawn.String(); strings.Contains(said, "a late step") || !strings.Contains(said, "after the logs closed") {
		t.Errorf("once the logs host took the records, the terminal drew %q", said)
	}
	if held := sink.Held(); len(held) != 0 {
		t.Errorf("%d records were kept after the logs host took them", len(held))
	}
}
