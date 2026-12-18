package tty

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestColorScanIgnoresUTF8ContinuationBytesAndReadsUTF8C1(t *testing.T) {
	var got []ColorAnswerMsg
	s := colorScan{send: func(msg tea.Msg) {
		if m, ok := msg.(ColorAnswerMsg); ok {
			got = append(got, m)
		}
	}}

	// UTF-8 characters ending in 0x9d ("❝") and 0x9c ("ќ") must not trigger an OSC reply.
	s.scan([]byte("❝10;xќ"))
	s.scan([]byte("❝"))
	s.scan([]byte("10;xќ"))
	if len(got) != 0 {
		t.Fatalf("UTF-8 continuation bytes emitted %+v, want none", got)
	}
	if len(s.held) != 0 {
		t.Fatalf("UTF-8 continuation bytes left held=%q, want empty", s.held)
	}

	// Two-byte UTF-8 C1 introducer (\xc2\x9d) and terminator (\xc2\x9c) must emit one reply.
	const want = "\xc2\x9d11;rgb:0000/0000/0000\xc2\x9c"
	s.scan([]byte(want))
	if len(got) != 1 || got[0].Reply != want || got[0].Foreground {
		t.Fatalf("UTF-8 C1 OSC 11 emitted %+v, want 1 background reply %q", got, want)
	}

	// Chunked two-byte C1 introducer and standard 7-bit OSC 10 with ST terminator both parse cleanly.
	got = nil
	s.scan([]byte("\xc2"))
	s.scan([]byte("\x9d10;rgb:ffff/ffff/ffff\x1b\\"))
	const wantFG = "\xc2\x9d10;rgb:ffff/ffff/ffff\x1b\\"
	if len(got) != 1 || got[0].Reply != wantFG || !got[0].Foreground {
		t.Fatalf("split C1 OSC 10 emitted %+v, want 1 foreground reply %q", got, wantFG)
	}
}
