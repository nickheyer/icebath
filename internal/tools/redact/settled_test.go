package redact

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// settleKeep is a no-op scrubber for testing structural Settled boundary rules independently of masks.
func settleKeep(text string) string {
	return text
}

// Base64 alphabet for synthetic test values.
const settleBase64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// settleValue generates a deterministic base64 test string of the given length and seed.
func settleValue(length int, seed uint64) string {
	rnd := rand.New(rand.NewPCG(seed, seed))
	b := make([]byte, length)
	for i := range b {
		b[i] = settleBase64[rnd.IntN(len(settleBase64))]
	}
	return string(b)
}

// settleCredentials formats a synthetic JSON credentials block for streaming tests.
func settleCredentials(label, value string) string {
	return "Temporary credentials:\n```json\n{\n  \"Credentials\": {\n    \"" + label + "\": \"" + value +
		"\",\n    \"Expiration\": \"2026-11-12T12:00:00Z\"\n  }\n}\n```\nDone."
}

// settleDeltas splits text into deterministic 1-4 rune streaming chunks.
func settleDeltas(text string, seed uint64) []string {
	rnd := rand.New(rand.NewPCG(seed, seed))
	r := []rune(text)
	var out []string
	for i := 0; i < len(r); {
		k := min(rnd.IntN(4)+1, len(r)-i)
		out = append(out, string(r[i:i+k]))
		i += k
	}
	return out
}

// settleRuns returns any 8-character substrings of secret found verbatim across texts.
func settleRuns(texts []string, secret string) []string {
	const width = 8
	runs := map[string]bool{}
	for i := 0; i+width <= len(secret); i++ {
		runs[secret[i:i+width]] = true
	}
	var found []string
	for _, text := range texts {
		for i := 0; i+width <= len(text); i++ {
			if run := text[i : i+width]; runs[run] {
				found = append(found, run)
				delete(runs, run)
			}
		}
	}
	return found
}

// settleStream simulates incremental streaming through Settled followed by the final done=true call.
func settleStream(pieces []string, scrub func(string) string) ([]string, string) {
	var frames []string
	text, scrubbed := "", ""
	for _, piece := range pieces {
		var end int
		text, end = Settled(text+piece, scrubbed, false, scrub)
		scrubbed = text[:end]
		frames = append(frames, scrubbed)
	}
	final, _ := Settled(text, scrubbed, true, scrub)
	return frames, final
}

// settleUnstable returns the first frame index not prefixed by the preceding frame, or -1 if prefix-stable.
func settleUnstable(frames []string) int {
	for i := 1; i < len(frames); i++ {
		if !strings.HasPrefix(frames[i], frames[i-1]) {
			return i
		}
	}
	return -1
}

// Long labelled credentials (600-2000 chars) are buffered while streaming, ensuring prefix-stable and leak-free frames.
func TestSettledHoldsALongLabelledValue(t *testing.T) {
	for _, label := range []string{"SessionToken", "api_key"} {
		for _, length := range []int{1000, 2000} {
			t.Run(fmt.Sprintf("%s %d", label, length), func(t *testing.T) {
				t.Parallel()
				value := settleValue(length, uint64(length))
				text := settleCredentials(label, value)
				if runs := settleRuns([]string{chatScrub(text)}, value); len(runs) > 0 {
					t.Fatalf("the reply masked whole shows %q of the value", runs[0])
				}
				frames, final := settleStream(settleDeltas(text, uint64(length)), chatScrub)
				if runs := settleRuns(frames, value); len(runs) > 0 {
					t.Fatalf("a frame showed %q of the value", runs[0])
				}
				if runs := settleRuns([]string{final}, value); len(runs) > 0 {
					t.Fatalf("final redacted reply leaked %q", runs[0])
				}
				if i := settleUnstable(frames); i >= 0 {
					t.Fatalf("frame %d (%q) does not start with previous frame (%q)", i, frames[i], frames[i-1])
				}
				if last := frames[len(frames)-1]; !strings.HasPrefix(final, last) {
					t.Fatalf("final reply (%q) does not start with last frame (%q)", final, last)
				}
			})
		}
	}
}

// Values longer than settleLookback with committed prefixes are redacted from line start on completion.
func TestSettledMasksALongValueFromItsLabelAtTheEnd(t *testing.T) {
	value := settleValue(1500, 7)
	text := "Config:\n{\"api_key\": \"" + value + "\", \"region\": \"us-east-1\"}\nDone."
	head := text[:strings.Index(text, value)+1200]
	final, end := Settled(text, head, true, chatScrub)
	if runs := settleRuns([]string{final}, value); len(runs) > 0 {
		t.Fatalf("final redacted reply leaked %q", runs[0])
	}
	if end != len(final) {
		t.Fatalf("final reply settled to %d of %d bytes", end, len(final))
	}
}

// Double-quoted values containing an apostrophe 600 chars after the label remain buffered until closed.
func TestSettledHoldsAQuotedValuePastAnApostrophe(t *testing.T) {
	value := settleValue(600, 5) + "'bravo charlie delta"
	text := "Config:\n{\"password\": \"" + value + "\", \"user\": \"bob\"}\nDone."
	if runs := settleRuns([]string{chatScrub(text)}, value); len(runs) > 0 {
		t.Fatalf("the reply masked whole shows %q of the value", runs[0])
	}
	frames, final := settleStream(settleDeltas(text, 5), chatScrub)
	if runs := settleRuns(frames, value); len(runs) > 0 {
		t.Fatalf("a frame showed %q of the value", runs[0])
	}
	if runs := settleRuns([]string{final}, value); len(runs) > 0 {
		t.Fatalf("final redacted reply leaked %q", runs[0])
	}
}

// An unlabelled key that a declared run opens mid-word is buffered from its first character until its whole 84-character body
// completes.
func TestSettledHoldsAKeyThatOpensMidWordUntilWhole(t *testing.T) {
	declare(t)
	secret := "wfa." + strings.Repeat("V", 84)
	const preface = "Result: "
	if strings.Contains(chatScrub(preface+secret), secret) {
		t.Fatal("full scrub leaked token")
	}
	for _, partial := range []string{"w", "wf", "wfa", "wfa.", secret[:40], secret[:len(secret)-1]} {
		if preview, end := Settled(preface+partial, "", false, chatScrub); preview[:end] != preface {
			t.Errorf("for partial %q settled prefix is %q, want %q", partial, preview[:end], preface)
		}
	}
	if final, end := Settled(preface+secret, preface, true, chatScrub); strings.Contains(final[:end], secret) {
		t.Fatalf("final reply leaked token: %q", final[:end])
	}
}

// Mixed replies remain prefix-stable and leak-free across arbitrary streaming chunk sizes.
func TestSettledFramesArePrefixStable(t *testing.T) {
	key := "sk-proj-Zq3vT8mLx2Wc9RbN4kHd7HsJ1fGy6tBnQe5uYa0D"
	bearer := "Hd7HsJ1fGy6tBnQe5uYa0DZq3vT8mLx2Wc9RbN4k"
	body := [2]string{settleValue(64, 3), settleValue(64, 4)}
	token := "ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5q6R7r8"
	reply := "Here is what I found in the logs.\n" +
		"export API_KEY=" + key + "\n" +
		"Authorization: Bearer " + bearer + "\n" +
		"The deploy key:\n-----BEGIN RSA PRIVATE KEY-----\n" + body[0] + "\n" + body[1] + "\n-----END RSA PRIVATE KEY-----\n" +
		"Token " + token + " was revoked.\n" +
		"See https://example.com/docs for more.\nDone."
	for seed := uint64(1); seed <= 3; seed++ {
		frames, final := settleStream(settleDeltas(reply, seed), chatScrub)
		if i := settleUnstable(frames); i >= 0 {
			t.Fatalf("seed %d: frame %d (%q) does not start with previous frame (%q)", seed, i, frames[i], frames[i-1])
		}
		if last := frames[len(frames)-1]; !strings.HasPrefix(final, last) {
			t.Fatalf("seed %d: final reply (%q) does not start with last frame (%q)", seed, final, last)
		}
		shown := append([]string{final}, frames...)
		for _, secret := range []string{key, bearer, body[0], body[1], token} {
			if runs := settleRuns(shown, secret); len(runs) > 0 {
				t.Fatalf("seed %d: frame showed %q of %q", seed, runs[0], secret)
			}
		}
	}
}

// Split prefixed keys, JWTs, and age keys are buffered before emitting until complete (allowing the bare digit a digit-led prefix
// starts with, and preceding ANSI escapes).
func TestSettledNeverShowsTheHeadOfASplitKey(t *testing.T) {
	declare(t)
	const lead = "Here it is: "
	for _, c := range []struct {
		name, colour, key, reset string
		// Maximum leading bytes of the key allowed before completion.
		shown int
	}{
		{name: "github", key: "ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5q6R7r8"},
		{name: "generic", key: "sk-Zq3vT8mLx2Wc9RbN4kHd7HsJ1fGy6tBnQe5uYa0D"},
		{name: "aws", key: "AKIAZ7Q3M5T2W8R4N6X0"},
		{name: "declared", key: "zoxb-2048-1024-Zq3vT8mLx2Wc9RbN"},
		{name: "gitlab", key: "glpat-Zq3vT8mLx2Wc9RbN4kHd"},
		{name: "jwt", key: "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.Zq3vT8mLx2Wc9RbN4kHd7HsJ1fGy6tBnQe5uYa0D"},
		{name: "age", key: "AGE-SECRET-KEY-1QYZ7Q3M5T2W8R4N6X0ABCDEFGHJKLMNPQRSTUVWX"},
		{name: "digit-led prefix", key: "9//9AbCdEfGhIjKlMnOpQrStUvWx", shown: 1},
		{name: "coloured", colour: "\x1b[32m", key: "AKIAZ7Q3M5T2W8R4N6X0", reset: "\x1b[0m"},
	} {
		t.Run(c.name, func(t *testing.T) {
			text := lead + c.colour + c.key + c.reset + " and that is all.\n"
			whole, mayShow := len(lead)+len(c.colour)+len(c.key), len(lead)+len(c.colour)+c.shown
			var frames []string
			acc, scrubbed, raw := "", "", 0
			for _, piece := range settleDeltas(text, 31) {
				var end int
				acc, end = Settled(acc+piece, scrubbed, false, chatScrub)
				scrubbed, raw = acc[:end], raw+len(piece)
				frames = append(frames, scrubbed)
				if raw < whole && len(scrubbed) > mayShow {
					t.Fatalf("at %d arrived bytes, frame %q leaked key prefix", raw, scrubbed)
				}
			}
			for _, frame := range frames {
				if strings.Contains(frame, c.key[:7]) {
					t.Fatalf("a frame showed the key: %q", frame)
				}
			}
			if i := settleUnstable(frames); i >= 0 {
				t.Fatalf("frame %d (%q) does not start with previous frame (%q)", i, frames[i], frames[i-1])
			}
			if last, want := frames[len(frames)-1], fixpoint(text, chatScrub); last != want {
				t.Fatalf("last frame is %q, want %q", last, want)
			}
		})
	}
}

// Open labels are buffered with their incoming values until the value completes.
func TestSettledLabelWaitsForItsValue(t *testing.T) {
	const lead = "Send it like this.\n"
	const value = "Zq3vT8mLx2Wc9RbN4kHd7HsJ1fGy6tBn"
	for _, c := range []struct{ label, closing string }{
		{"Authorization: Bearer ", "\n"},
		{"curl --password ", "\n"},
		{`{"client_secret": "`, "\"}\n"},
		{"export DB_PASSWORD=", "\n"},
	} {
		t.Run(c.label, func(t *testing.T) {
			text := lead + c.label + value + c.closing
			labelled := len(lead) + len(c.label)
			var frames []string
			acc, scrubbed, raw := "", "", 0
			for _, piece := range settleDeltas(text, 41) {
				var end int
				acc, end = Settled(acc+piece, scrubbed, false, chatScrub)
				scrubbed, raw = acc[:end], raw+len(piece)
				frames = append(frames, scrubbed)
				if raw >= labelled && raw < labelled+len(value) && len(scrubbed) >= labelled {
					t.Fatalf("at %d arrived bytes, frame %q exposed label without value", raw, scrubbed)
				}
			}
			final, _ := Settled(acc, scrubbed, true, chatScrub)
			if runs := settleRuns(append([]string{final}, frames...), value); len(runs) > 0 {
				t.Fatalf("a frame showed %q of the value", runs[0])
			}
			if i := settleUnstable(frames); i >= 0 {
				t.Fatalf("frame %d (%q) does not start with previous frame (%q)", i, frames[i], frames[i-1])
			}
		})
	}
}

// Incremental lookback re-scans only newly settled text plus settleLookback runes, keeping streaming work O(N).
func TestSettledLookbackKeepsTheWorkLinear(t *testing.T) {
	words := []string{"river", "stone", "cloud", "maple", "quiet", "lunar", "ember", "delta"}
	work := func(count int) (total, longest int) {
		scrub := func(text string) string {
			total += len(text)
			longest = max(longest, len(text))
			return text
		}
		pieces := make([]string, count)
		for i := range pieces {
			pieces[i] = " " + words[i%len(words)]
		}
		frames, final := settleStream(pieces, scrub)
		if want := strings.Join(pieces, ""); final != want || frames[len(frames)-1] != want {
			t.Fatalf("passthrough reply was modified: %q", final)
		}
		if i := settleUnstable(frames); i >= 0 {
			t.Fatalf("frame %d does not start with previous frame", i)
		}
		return total, longest
	}
	short, _ := work(1000)
	long, longest := work(4000)
	if longest > settleLookback+16 {
		t.Errorf("scrub received %d bytes at once (limit ~%d)", longest, settleLookback)
	}
	if long > 5*short {
		t.Errorf("4x input cost %d bytes vs %d (superlinear)", long, short)
	}
}

// Settled boundary never retreats past already-committed text even when a later character completes a deferred pattern.
func TestSettledNeverMovesBack(t *testing.T) {
	const text = "Authorization: Bearer abc"
	if end := settledEnd(text, settleKeep); end != 0 {
		t.Fatalf("open label settled to %d, want 0", end)
	}
	got, end := Settled(text, "Authorization: ", false, settleKeep)
	if got != text || end != len("Authorization: ") {
		t.Fatalf("Settled returned %q to %d, want committed prefix len %d", got, end, len("Authorization: "))
	}
}

// Text that would alter an already-sent prefix is buffered until reply completion, then redacted across the full line.
func TestSettledHoldsWhatWouldChangeTextSent(t *testing.T) {
	scrub := func(text string) string { return strings.ReplaceAll(text, "one two", "*** ***") }
	text, end := Settled("say one ", "", false, scrub)
	if text != "say one " || end != len(text) {
		t.Fatalf("Settled returned %q to %d, want full text", text, end)
	}
	text, end = Settled(text+"two", text[:end], false, scrub)
	if text != "say one two" || end != len("say one ") {
		t.Fatalf("after prefix-altering word, Settled returned %q to %d", text, end)
	}
	text, end = Settled(text+" three\n", text[:end], false, scrub)
	if text != "say one two three\n" || end != len("say one ") {
		t.Fatalf("after line end, Settled returned %q to %d, want boundary at %q", text, end, "say one ")
	}
	final, end := Settled(text, text[:end], true, scrub)
	if final != "say *** *** three\n" || end != len(final) {
		t.Fatalf("on completion, Settled returned %q to %d", final, end)
	}
}

// settledEnd defers open labels, unclosed key blocks, PuTTY bodies, the starts of declared keys, and secret prefixes (raw and
// shadowed).
func TestSettledEndHoldsOpenShapes(t *testing.T) {
	declare(t)
	closedKey := "x\n-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY-----\nok\n"
	certificate := "x\n-----BEGIN CERTIFICATE-----\nMIIB\n"
	putty := "Private-Lines: 2\nAAAA\nPrivate-MAC: ab\n"
	for _, c := range []struct {
		text string
		want int
	}{
		{"", 0},
		{"plain words\n", 12},
		{"send Authorization: Bearer abc", 5},
		{"then bearer ", 5},
		{"run --api-key ", 4},
		{"docker login -p ", 13},
		{"set token=", 4},
		{`{"password": "abc def`, 1},
		{"host=db password=abc def", 8},
		{"Cookie: a=1; b=", 0},
		{"x\n-----BEGIN RSA PRIVATE KEY-----\nMIIE\n", 2},
		{closedKey, len(closedKey)},
		{certificate, len(certificate)},
		{"x\n-----BEG", 2},
		{"Private-Lines: 2\nAAAAB3NzaC1yc2E\n", 0},
		{putty, len(putty)},
		{"id 0123456789abcdef", 3},
		{"code 9", 6},
		{"code 9/", 5},
		{"stream_accepted", 15},
		{"x \x1b[32mAK", 2},
		{"Result: w", 8},
		{"a eyJ", 2},
		{"see ghp_", 4},
	} {
		if got := settledEnd(c.text, settleKeep); got != c.want {
			t.Errorf("settledEnd(%q) = %d, want %d", c.text, got, c.want)
		}
	}
}

// SettledEnd probes trailing tokens with chatScrub (catching newline/DEL splits and the first parts of declared keys).
func TestSettledEndProbesWithTheChatScrub(t *testing.T) {
	declare(t)
	for text, want := range map[string]int{
		"":                             0,
		"plain words\n":                12,
		"see ghp_abcdefgh\n":           4,
		"see ghp_abcd\x7fefgh\n":       4,
		"id 0123456789abcdef01234567~": 3,
		"sent 1234567890!":             5,
	} {
		if got := SettledEnd(text); got != want {
			t.Errorf("SettledEnd(%q) = %d, want %d", text, got, want)
		}
	}
	const text = "see ghp_abcdefgh\n"
	got, end := Settled(text, "", false, nil)
	want, wantEnd := Settled(text, "", false, chatScrub)
	if got != want || end != wantEnd {
		t.Fatalf("Settled(nil) returned %q to %d, want %q to %d", got, end, want, wantEnd)
	}
}
