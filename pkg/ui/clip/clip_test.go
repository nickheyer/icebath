package clip

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

func mapLookup(vals map[string]string) Lookup {
	return func(k string) (string, bool) {
		v, ok := vals[k]
		return v, ok
	}
}

func TestCopyWithTmuxAndScreenMultiplexers(t *testing.T) {
	t.Run("tmux load-buffer -w success emits no sequence", func(t *testing.T) {
		env := mapLookup(map[string]string{
			"TMUX":           "/tmp/tmux-1000/default,1,0",
			"SSH_CONNECTION": "1.2.3.4 1 5.6.7.8 22",
		})
		start := func(_ context.Context, cmd string, args []string, stdin *string) bool {
			return cmd == "tmux" && len(args) == 3 && args[0] == "load-buffer" && args[1] == "-w" && stdin != nil && *stdin == "hello"
		}
		if got := copyWith(t.Context(), "hello", "linux", env, start, nil); got != "" {
			t.Fatalf("copyWith = %q, want empty string", got)
		}
	})

	t.Run("tmux load failure emits plain OSC 52 when passthrough is off", func(t *testing.T) {
		env := mapLookup(map[string]string{
			"TMUX":           "/tmp/tmux-1000/default,1,0",
			"SSH_CONNECTION": "1.2.3.4 1 5.6.7.8 22",
		})
		start := func(context.Context, string, []string, *string) bool { return false }
		got := copyWith(t.Context(), "hello", "linux", env, start, func(context.Context) bool { return false })
		want := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte("hello")) + "\x07"
		if got != want {
			t.Fatalf("copyWith = %q, want plain %q", got, want)
		}
		if strings.Contains(got, "\x1bPtmux;") {
			t.Errorf("copyWith unexpectedly wrapped in tmux passthrough: %q", got)
		}
	})

	t.Run("tmux load failure wraps passthrough when allow-passthrough is enabled", func(t *testing.T) {
		env := mapLookup(map[string]string{
			"TMUX":           "/tmp/tmux-1000/default,1,0",
			"SSH_CONNECTION": "1.2.3.4 1 5.6.7.8 22",
		})
		start := func(context.Context, string, []string, *string) bool { return false }
		got := copyWith(t.Context(), "hello", "linux", env, start, func(context.Context) bool { return true })
		wantPlain := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte("hello")) + "\x07"
		if want := tmuxPassthrough(wantPlain); got != want {
			t.Fatalf("copyWith = %q, want %q", got, want)
		}
	})

	t.Run("screen splits 4 KiB payload into bounded DCS chunks", func(t *testing.T) {
		env := mapLookup(map[string]string{
			"STY":            "1234.pts-0.host",
			"SSH_CONNECTION": "1.2.3.4 1 5.6.7.8 22",
		})
		start := func(context.Context, string, []string, *string) bool { return false }
		payload := strings.Repeat("a", 4096)
		got := copyWith(t.Context(), payload, "linux", env, start, nil)
		wantPlain := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(payload)) + "\x07"

		var assembled strings.Builder
		chunks := 0
		rest := got
		for len(rest) > 0 {
			if !strings.HasPrefix(rest, "\x1bP") {
				t.Fatalf("chunk %d missing DCS prefix: %q", chunks, rest[:min(len(rest), 20)])
			}
			end := strings.Index(rest[2:], "\x1b\\")
			if end < 0 {
				t.Fatalf("chunk %d missing ST terminator", chunks)
			}
			chunkLen := 2 + end + 2
			if chunkLen > 516 {
				t.Fatalf("chunk %d length = %d, want <= 516", chunks, chunkLen)
			}
			assembled.WriteString(rest[2 : 2+end])
			rest = rest[chunkLen:]
			chunks++
		}
		if chunks < 2 {
			t.Fatalf("expected multiple DCS chunks for 4 KiB payload, got %d", chunks)
		}
		if assembled.String() != wantPlain {
			t.Fatalf("reassembled payload length = %d, want %d", assembled.Len(), len(wantPlain))
		}
	})
}
