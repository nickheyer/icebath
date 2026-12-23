package config

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// declare makes the masker take this chat app's declaration the way the kernel hands it over.
func declare(t *testing.T) {
	t.Helper()
	gatewaytest.Config(t, Register, nil)
}

// leaks fails the test when a secret appears in out.
func leaks(t *testing.T, out string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(out, secret) {
			t.Errorf("%q leaked in %q", secret, out)
		}
	}
}

// keeps fails the test when a part that must stay readable is missing from out.
func keeps(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(out, part) {
			t.Errorf("%q is missing from %q", part, out)
		}
	}
}

// A bot token masks its secret and keeps the bot's number, bare, behind a long digit run and after an escape or a color code, while
// an escape that decodes to a letter or a digit continues a longer name.
func TestTokensMask(t *testing.T) {
	declare(t)
	out := redact.Shapes("bot123456789:ABCDEfghij-KLMNopqrst_UVWXyz12345", redact.Mode{})
	leaks(t, out, "ABCDEfghij")
	keeps(t, out, "123456789:***")
	leaks(t, redact.Shapes("12345678901:ABCDEfghijKLMNopqrstUVWXyz1234567890", redact.Mode{}), "ABCDEfghij")
	long := "_typelessdata: " + strings.Repeat("0", 100_000) + "\n"
	if redact.Shapes(long, redact.Mode{Force: true}) != long {
		t.Errorf("long digit run was modified")
	}
	out = redact.Shapes(strings.Repeat("0", 1000)+" bot123456789:ABCDEfghij-KLMNopqrst_UVWXyz12345", redact.Mode{Force: true})
	leaks(t, out, "ABCDEfghij")
	keeps(t, out, "123456789:***")
	for _, boundary := range []string{`\n`, `\x20`, "%0A", "\x1b[31m", `\x1b[0m`} {
		out := redact.Shapes("data"+boundary+"bot123456789:ABCDEfghij-KLMNopqrst_UVWXyz12345", redact.Mode{Force: true})
		leaks(t, out, "ABCDEfghij")
		keeps(t, out, boundary+"bot123456789:***")
	}
	// Escapes decoding to letters or digits continue an identifier rather than starting a bot ID.
	for _, glued := range []string{`\x41`, "%5F", `\u0039`} {
		text := "id" + glued + "123456789:ABCDEfghij-KLMNopqrst_UVWXyz12345"
		if got := redact.Shapes(text, redact.Mode{Force: true}); got != text {
			t.Errorf("redact.Shapes(%q) changed it to %q", text, got)
		}
	}
}

// surfaces runs payload through forced, forced-code, non-secret command, and egress modes.
func surfaces(payload string) []string {
	return []string{redact.Shapes(payload, redact.Mode{Force: true}), redact.Shapes(payload, redact.Mode{Force: true, Code: true}),
		redact.Command("", payload, "python synthetic.py", redact.Mode{Force: true}, nil), redact.Egress("", payload, false, false)}
}

// Bot tokens mask after escapes, percent-encoding, ANSI colors, and non-identifier boundaries, while identifier-escaped prefixes and
// business IDs stay as they are.
func TestTokenBoundaries(t *testing.T) {
	declare(t)
	bs := `\`
	body := strings.Repeat("Qa_7-", 7)
	neighbor := "ghp_" + strings.Repeat("y", 36)
	cjk := string([]rune{0x51ed, 0x636e})
	for _, bot := range []string{"", "bot"} {
		for _, left := range []string{bs + "n", bs + "t", bs + "r", bs + "b", bs + "f", bs + "v", bs + "x1b", bs + "u0000",
			bs + "u4ee4" + bs + "u724c", bs + "u0020", bs + "U0001f600", "%0A", "%0a", "%09", "%20", "%3A", "https://example.invalid/?message=%0A"} {
			for i, out := range surfaces(left + bot + "987654321:" + body + " " + neighbor) {
				if !strings.HasPrefix(out, left+bot+"987654321:***") || strings.Contains(out, "Qa_7-") || strings.Contains(out, neighbor) {
					t.Errorf("surface %d after %q gave %q", i, left, out)
				}
			}
		}
		for spelled, message := range map[string]string{bs + "n": "\n", bs + "t": "\t", bs + "u51ed" + bs + "u636e": cjk} {
			for i, out := range surfaces(`{"message": "` + spelled + bot + "987654321:" + body + `"}`) {
				var decoded map[string]string
				if err := json.Unmarshal([]byte(out), &decoded); err != nil || decoded["message"] != message+bot+"987654321:***" {
					t.Errorf("surface %d of a JSON message after %q gave %q", i, spelled, out)
				}
			}
		}
		for _, left := range []string{bs + "u0061", bs + "u005f", bs + "u0031", bs + "u0661", bs + "x41", "%41", "%5F", "%31"} {
			if text := left + bot + "987654321:q-" + strings.Repeat("z", 32); redact.Shapes(text, redact.Mode{Force: true}) != text {
				t.Errorf("an identifier spelled %q followed by digits changed", left)
			}
		}
		token := bot + "123456789:" + strings.Repeat("Ab_9-", 7)
		other := "ghp_" + strings.Repeat("x", 36)
		for _, left := range []string{"", " ", "\n", "\t", "\x00", "\x1b", "'", `"`, "(", "=", "/", ":", string([]rune{0x4ee4, 0x724c, 0xff1a}),
			string([]rune{0x4ee4, 0x724c}), "https://api.telegram.org/"} {
			out := redact.Shapes(left+token+" "+other, redact.Mode{Force: true})
			if !strings.HasPrefix(out, left+bot+"123456789:***") || strings.Contains(out, "Ab_9-") || strings.Contains(out, other) {
				t.Errorf("a token after %q gave %q", left, out)
			}
		}
	}
	for _, left := range []string{bs + "n", bs + "u0020", "%0A"} {
		if text := "dump: " + left + strings.Repeat("0", 100_000) + "\n"; redact.Shapes(text, redact.Mode{Force: true}) != text {
			t.Errorf("a long digit run after %q changed", left)
		}
	}
	if got, want := redact.Command("", `{'message': '`+bs+"n987654321:"+body+`'}`, "python synthetic.py", redact.Mode{Force: true}, nil),
		`{'message': '`+bs+`n987654321:***'}`; got != want {
		t.Errorf("a repr message gave %q, not %q", got, want)
	}
	for _, prefix := range []string{"a", "Z", "_", "job-a", "a0"} {
		for _, run := range []string{"q-", "rv-", "prior-"} {
			identity := "ITEM-000042:job-" + prefix + "12345678:" + run + strings.Repeat("a", 32)
			if text := `{"research_pending": [{"key": "` + identity + `"}]}`; redact.Shapes(text, redact.Mode{Force: true}) != text {
				t.Errorf("a business id %q changed", identity)
			}
		}
	}
	for _, color := range []string{"\x1b[32m", "\x1b[1;32m", "\x1b[0m"} {
		escaped := strings.Replace(color, "\x1b", bs+"u001b", 1)
		for _, payload := range []string{color + "987654321:" + body + "\x1b[0m", `"` + escaped + "987654321:" + body + `"`} {
			for i, out := range surfaces(payload) {
				if strings.Contains(out, "Qa_7-") || !strings.Contains(out, "987654321:***") {
					t.Errorf("surface %d of a token after a colour code gave %q", i, out)
				}
			}
		}
	}
}
