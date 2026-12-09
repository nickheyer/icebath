package redact

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// A scrub that masks nothing, for the rules of the settled boundary that no mask decides
func settleKeep(text string) string {
	return text
}

// Characters of a base64 value
const settleBase64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// A base64 value of length characters, the same for the same seed
func settleValue(length int, seed uint64) string {
	rnd := rand.New(rand.NewPCG(seed, seed))
	b := make([]byte, length)
	for i := range b {
		b[i] = settleBase64[rnd.IntN(len(settleBase64))]
	}
	return string(b)
}

// Temporary credentials as a model writes them in a reply, the value under the label given
func settleCredentials(label, value string) string {
	return "Temporary credentials:\n```json\n{\n  \"Credentials\": {\n    \"" + label + "\": \"" + value +
		"\",\n    \"Expiration\": \"2026-11-12T12:00:00Z\"\n  }\n}\n```\nDone."
}

// The text cut into pieces of one to four characters, as a model streams it, the same for the same seed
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

// Runs of eight characters of the secret that the texts show as written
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

// The frames a chat stream sends for the pieces, each piece joining the text and the settled part of each tick being its frame, then
// the text masked once the reply ends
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

// Index of the first frame that does not start with the frame before it, -1 when every one does
func settleUnstable(frames []string) int {
	for i := 1; i < len(frames); i++ {
		if !strings.HasPrefix(frames[i], frames[i-1]) {
			return i
		}
	}
	return -1
}

// A credential value longer than any fixed window of the scan, an STS SessionToken of 600 to 2000 base64 characters or a JSON api_key,
// never goes out raw while it streams in small pieces: the hold lasts from its label until the value ends, every frame starts with the
// one before it, and the text masked once the reply ends starts with the last frame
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
					t.Fatalf("the reply masked once it ended shows %q of the value", runs[0])
				}
				if i := settleUnstable(frames); i >= 0 {
					t.Fatalf("frame %d, %q, does not start with the frame before it, %q", i, frames[i], frames[i-1])
				}
				if last := frames[len(frames)-1]; !strings.HasPrefix(final, last) {
					t.Fatalf("the reply masked once it ended, %q, does not start with the last frame, %q", final, last)
				}
			})
		}
	}
}

// A value longer than the lookback, with the settled part reaching deep inside it, is masked from its label once the reply ends: the
// masking at the end goes back to the start of its line
func TestSettledMasksALongValueFromItsLabelAtTheEnd(t *testing.T) {
	value := settleValue(1500, 7)
	text := "Config:\n{\"api_key\": \"" + value + "\", \"region\": \"us-east-1\"}\nDone."
	head := text[:strings.Index(text, value)+1200]
	final, end := Settled(text, head, true, chatScrub)
	if runs := settleRuns([]string{final}, value); len(runs) > 0 {
		t.Fatalf("the reply masked once it ended shows %q of the value", runs[0])
	}
	if end != len(final) {
		t.Fatalf("the reply masked once it ended is settled to %d of its %d bytes", end, len(final))
	}
}

// A double quoted value with an apostrophe 600 characters past its label never goes out raw: the apostrophe is the last quote of the
// line, and the value's own opening quote still anchors the search for its label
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
		t.Fatalf("the reply masked once it ended shows %q of the value", runs[0])
	}
}

// A Discord mfa. token with no label is held from its first character until it is whole: the pass that knows it takes only the complete
// 84 character body, so without the hold 83 characters of it would go out first
func TestSettledHoldsADiscordMFATokenUntilWhole(t *testing.T) {
	secret := "mfa." + strings.Repeat("V", 84)
	const preface = "Result: "
	if strings.Contains(chatScrub(preface+secret), secret) {
		t.Fatal("the reply masked whole shows the token")
	}
	for _, partial := range []string{"m", "mf", "mfa", "mfa.", secret[:40], secret[:len(secret)-1]} {
		if preview, end := Settled(preface+partial, "", false, chatScrub); preview[:end] != preface {
			t.Errorf("with %q arrived the settled part is %q, want %q", partial, preview[:end], preface)
		}
	}
	if final, end := Settled(preface+secret, preface, true, chatScrub); strings.Contains(final[:end], secret) {
		t.Fatalf("the reply masked once it ended shows the token: %q", final[:end])
	}
}

// Every frame of a reply mixing prose, a secret assignment, an Authorization header, a private key, a vendor token and a link starts with
// the frame before it, whatever pieces the reply comes in; no frame shows a secret, and the reply masked once it ends starts with the
// last frame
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
			t.Fatalf("with pieces %d, frame %d, %q, does not start with the frame before it, %q", seed, i, frames[i], frames[i-1])
		}
		if last := frames[len(frames)-1]; !strings.HasPrefix(final, last) {
			t.Fatalf("with pieces %d, the reply masked once it ended, %q, does not start with the last frame, %q", seed, final, last)
		}
		shown := append([]string{final}, frames...)
		for _, secret := range []string{key, bearer, body[0], body[1], token} {
			if runs := settleRuns(shown, secret); len(runs) > 0 {
				t.Fatalf("with pieces %d, a frame showed %q of %q", seed, runs[0], secret)
			}
		}
	}
}

// A key that the stream splits across ticks never shows its head: while it arrives, the frame ends before its first character, and
// once it is whole the frame shows it masked. A bare digit may go out first, as the mask of a refresh token keeps 1//0 in sight, and an
// escape sequence before a key goes out while the key it colours is held
func TestSettledNeverShowsTheHeadOfASplitKey(t *testing.T) {
	const lead = "Here it is: "
	for _, c := range []struct {
		name, colour, key, reset string
		// Bytes of the key that may go out before it is whole
		shown int
	}{
		{name: "github", key: "ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5q6R7r8"},
		{name: "generic", key: "sk-Zq3vT8mLx2Wc9RbN4kHd7HsJ1fGy6tBnQe5uYa0D"},
		{name: "aws", key: "AKIAZ7Q3M5T2W8R4N6X0"},
		{name: "slack", key: "xoxb-2048-1024-Zq3vT8mLx2Wc9RbN"},
		{name: "gitlab", key: "glpat-Zq3vT8mLx2Wc9RbN4kHd"},
		{name: "jwt", key: "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.Zq3vT8mLx2Wc9RbN4kHd7HsJ1fGy6tBnQe5uYa0D"},
		{name: "age", key: "AGE-SECRET-KEY-1QYZ7Q3M5T2W8R4N6X0ABCDEFGHJKLMNPQRSTUVWX"},
		{name: "refresh token", key: "1//0AbCdEfGhIjKlMnOpQrStUvWx", shown: 1},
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
					t.Fatalf("with %d bytes of the reply arrived the frame is %q, which shows the head of the key", raw, scrubbed)
				}
			}
			for _, frame := range frames {
				if strings.Contains(frame, c.key[:7]) {
					t.Fatalf("a frame showed the key: %q", frame)
				}
			}
			if i := settleUnstable(frames); i >= 0 {
				t.Fatalf("frame %d, %q, does not start with the frame before it, %q", i, frames[i], frames[i-1])
			}
			if last, want := frames[len(frames)-1], fixpoint(text, chatScrub); last != want {
				t.Fatalf("the last frame is %q, want the reply masked whole, %q", last, want)
			}
		})
	}
}

// A label waits for its value: while the value arrives the frame never holds the whole label, so no cut parts the two, and once the
// value is whole the frame shows it masked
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
					t.Fatalf("with %d bytes of the reply arrived the frame %q holds the label without its value", raw, scrubbed)
				}
			}
			final, _ := Settled(acc, scrubbed, true, chatScrub)
			if runs := settleRuns(append([]string{final}, frames...), value); len(runs) > 0 {
				t.Fatalf("a frame showed %q of the value", runs[0])
			}
			if i := settleUnstable(frames); i >= 0 {
				t.Fatalf("frame %d, %q, does not start with the frame before it, %q", i, frames[i], frames[i-1])
			}
		})
	}
}

// Each tick masks again only the newly settled text and a lookback of settleLookback characters before it, back to the start of a word,
// so the masking work grows in step with the length of a reply: four times the words cost about four times the work, never sixteen,
// and no text the scrub is given is longer than the lookback and the words around it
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
			t.Fatalf("a reply the scrub leaves as it is came out changed: %q", final)
		}
		if i := settleUnstable(frames); i >= 0 {
			t.Fatalf("frame %d does not start with the frame before it", i)
		}
		return total, longest
	}
	short, _ := work(1000)
	long, longest := work(4000)
	if longest > settleLookback+16 {
		t.Errorf("the scrub was given %d bytes at once, more than the lookback of %d and the words around it", longest, settleLookback)
	}
	if long > 5*short {
		t.Errorf("four times the words cost %d bytes of masking against %d, more than linear", long, short)
	}
}

// Text once settled stays settled: a label that a later character completes holds only what follows the part already sent
func TestSettledNeverMovesBack(t *testing.T) {
	const text = "Authorization: Bearer abc"
	if end := settledEnd(text, settleKeep); end != 0 {
		t.Fatalf("the label and its open value settle to %d, want 0", end)
	}
	got, end := Settled(text, "Authorization: ", false, settleKeep)
	if got != text || end != len("Authorization: ") {
		t.Fatalf("Settled gave %q to %d, want the text as it is to the part already sent, %d", got, end, len("Authorization: "))
	}
}

// New text that would change how the text already sent masks is held, with all after it, until the reply ends, and then the line is
// masked whole
func TestSettledHoldsWhatWouldChangeTextSent(t *testing.T) {
	scrub := func(text string) string { return strings.ReplaceAll(text, "one two", "*** ***") }
	text, end := Settled("say one ", "", false, scrub)
	if text != "say one " || end != len(text) {
		t.Fatalf("Settled gave %q to %d, want the whole text", text, end)
	}
	text, end = Settled(text+"two", text[:end], false, scrub)
	if text != "say one two" || end != len("say one ") {
		t.Fatalf("with the word that changes the mask arrived Settled gave %q to %d", text, end)
	}
	text, end = Settled(text+" three\n", text[:end], false, scrub)
	if text != "say one two three\n" || end != len("say one ") {
		t.Fatalf("with the line ended Settled gave %q to %d, want it held after %q", text, end, "say one ")
	}
	final, end := Settled(text, text[:end], true, scrub)
	if final != "say *** *** three\n" || end != len(final) {
		t.Fatalf("once the reply ended Settled gave %q to %d", final, end)
	}
}

// Where the settled part ends for the rules no mask decides: open labels and values, key blocks open or partly written, PuTTY bodies,
// Zhipu ids, the literal starts of the prefix list and the extra ones, judged on the raw token and on its shadow, and a bare number
func TestSettledEndHoldsOpenShapes(t *testing.T) {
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
		{"code 1", 6},
		{"code 1/", 5},
		{"stream_accepted", 15},
		{"x \x1b[32mAK", 2},
		{"Result: m", 8},
		{"a eyJ", 2},
		{"see ghp_", 4},
	} {
		if got := settledEnd(c.text, settleKeep); got != c.want {
			t.Errorf("settledEnd(%q) = %d, want %d", c.text, got, c.want)
		}
	}
}

// SettledEnd judges with the scrub of chat text: a token that a line break splits is held while the next character may join it into a
// key the split pass masks, one a DEL splits too, as the split pass drops DEL with the other control characters, a Zhipu id with its dot
// and a Telegram bot id with its colon are held as a probe completes them into a key, and plain text settles whole. Settled given no
// scrub uses the same one
func TestSettledEndProbesWithTheChatScrub(t *testing.T) {
	for text, want := range map[string]int{
		"":                                     0,
		"plain words\n":                        12,
		"see ghp_abcdefgh\n":                   4,
		"see ghp_abcd\x7fefgh\n":               4,
		"id 0123456789abcdef0123456789abcdef.": 3,
		"sent 1234567890:":                     5,
	} {
		if got := SettledEnd(text); got != want {
			t.Errorf("SettledEnd(%q) = %d, want %d", text, got, want)
		}
	}
	const text = "see ghp_abcdefgh\n"
	got, end := Settled(text, "", false, nil)
	want, wantEnd := Settled(text, "", false, chatScrub)
	if got != want || end != wantEnd {
		t.Fatalf("Settled with no scrub gave %q to %d, want %q to %d", got, end, want, wantEnd)
	}
}
