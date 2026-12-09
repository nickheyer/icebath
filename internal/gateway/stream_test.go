package gateway

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// A connection whose messages can be changed and taken back, which keeps what was done through it
type board struct {
	wire
	next   int
	did    []string
	refuse bool
}

func (b *board) Send(_ context.Context, chat Chat, message Outgoing) (Sent, error) {
	b.next++
	id := "p" + string(rune('0'+b.next))
	b.did = append(b.did, "post "+id+" "+message.Text)
	return Sent{IDs: []string{id}}, nil
}

func (b *board) Edit(_ context.Context, _ Chat, id string, message Outgoing) error {
	if b.refuse {
		return errors.New("too many changes")
	}
	b.did = append(b.did, "edit "+id+" "+message.Text)
	return nil
}

func (b *board) Delete(_ context.Context, _ Chat, id string) error {
	b.did = append(b.did, "delete "+id)
	return nil
}

// A connection of an app with drafts, which it gives or not
type drafts struct {
	board
	none bool
}

func (d *drafts) Draft(_ context.Context, _ Chat, text string) error {
	if d.none {
		d.did = append(d.did, "no draft")
		return errors.New("this account has no drafts")
	}
	d.did = append(d.did, "draft "+text)
	return nil
}

// A chat followed by hand over the connection, with a clock the test moves
func streamed(t *testing.T, conn Connection) (*Gateway, *follow, *time.Time) {
	t.Helper()
	g, link, _, _, _ := routed(t)
	link.conn = conn
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clock = func() time.Time { return now }
	t.Cleanup(func() { clock = time.Now })
	if err := g.converse(g.ctx, link, wrote(Chat{ID: "u1", Kind: Direct}, "u1", "question"), true, nil); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	r := g.routes[g.key(link, Chat{ID: "u1", Kind: Direct}, Person{ID: "u1"})]
	g.mu.Unlock()
	return g, &follow{link: link, route: r}, &now
}

func TestRepliesGrowInTheChat(t *testing.T) {
	conn := &board{}
	g, f, now := streamed(t, conn)
	cfg := f.link.Config
	if err := cfg.Set(gatewayconfig.BufferThreshold, 5); err != nil {
		t.Fatal(err)
	}
	said := func(event Event) { g.heard(g.ctx, f, event) }
	said(Event{Delta: "Hel"})
	if len(conn.did) != 0 {
		t.Fatalf("shown before the reply grew enough: %q", conn.did)
	}
	said(Event{Delta: "lo there"})
	said(Event{Delta: ", how are you"})
	*now = now.Add(2 * time.Second)
	said(Event{Delta: " today?"})
	last := f.route.Sent + 1
	said(Event{Message: last, Text: "Hello there, how are you today? Fine."})
	want := []string{"post p1 Hello there ▉", "edit p1 Hello there, how are you today? ▉", "edit p1 Hello there, how are you today? Fine."}
	if !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
	if f.route.Sent != last || f.stream != nil {
		t.Fatalf("sent %d, stream %v", f.route.Sent, f.stream)
	}
	// A reply written again replaces what showed, one that ends unkept loses its mark, and one that held nothing goes
	conn.did = nil
	said(Event{Delta: "A first try"})
	*now = now.Add(2 * time.Second)
	said(Event{Restart: true, Delta: "Second try"})
	said(Event{Idle: true})
	if want := []string{"post p2 A first try ▉", "edit p2 Second try ▉", "edit p2 Second try"}; !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
	conn.did = nil
	said(Event{Delta: "      \n     "})
	said(Event{Idle: true})
	if len(conn.did) != 0 {
		t.Fatalf("a reply of no text showed: %q", conn.did)
	}
	// A long reply is posted again at its end where the profile wants that, in the place of the message that showed it
	if err := cfg.Set(gatewayconfig.FreshFinal, "30s"); err != nil {
		t.Fatal(err)
	}
	conn.did = nil
	said(Event{Delta: "Thinking hard"})
	*now = now.Add(time.Minute)
	said(Event{Message: last + 1, Text: "Done at last."})
	if want := []string{"post p3 Thinking hard ▉", "delete p3", "post p4 Done at last."}; !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
	// An app that takes no more changes gets the reply whole, and a profile that shows none live or leaves the app out gets no updates
	if err := cfg.Set(gatewayconfig.FreshFinal, nil); err != nil {
		t.Fatal(err)
	}
	conn.did = nil
	said(Event{Delta: "Start of it"})
	conn.refuse = true
	*now = now.Add(2 * time.Second)
	said(Event{Delta: " and more of it"})
	*now = now.Add(2 * time.Second)
	said(Event{Delta: " and yet more"})
	said(Event{Message: last + 2, Text: "Start of it and more of it and yet more."})
	if want := []string{"post p5 Start of it ▉", "delete p5", "post p6 Start of it and more of it and yet more."}; !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
	conn.refuse, conn.did = false, nil
	for key, value := range map[string]any{gatewayconfig.Display("testapp", gatewayconfig.LeafStreaming): false,
		gatewayconfig.Streaming: false, gatewayconfig.StreamingTransport: gatewayconfig.TransportOff} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
		said(Event{Delta: "Nothing of this shows"})
		if len(conn.did) != 0 || f.stream != nil {
			t.Fatalf("%s: did %q", key, conn.did)
		}
		if err := cfg.Set(key, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestALongReplyGrowsOnInTheNextMessage(t *testing.T) {
	conn := &board{}
	g, f, now := streamed(t, conn)
	f.link.Platform.Limit = 40
	if err := f.link.Config.Set(gatewayconfig.BufferThreshold, 3); err != nil {
		t.Fatal(err)
	}
	whole := "The first paragraph of the reply.\n\nThe second paragraph of it.\n\nAnd a third one to end."
	for _, piece := range strings.SplitAfter(whole, " ") {
		g.heard(g.ctx, f, Event{Delta: piece})
		*now = now.Add(2 * time.Second)
	}
	g.heard(g.ctx, f, Event{Message: f.route.Sent + 1, Text: whole})
	// Each message ends up holding its part of the reply, none was taken back and none posted twice
	held := map[string]string{}
	var order []string
	for _, did := range conn.did {
		verb, rest, _ := strings.Cut(did, " ")
		id, text, _ := strings.Cut(rest, " ")
		if verb == "delete" {
			t.Fatalf("a message was taken back: %q", conn.did)
		}
		if _, known := held[id]; !known {
			order = append(order, id)
		}
		held[id] = text
	}
	var shown []string
	for _, id := range order {
		shown = append(shown, held[id])
	}
	want := f.link.split(whole)
	if len(want) < 3 || !slices.Equal(shown, want) {
		t.Fatalf("the chat shows %q, want %q", shown, want)
	}
}

func TestALostFollowerLeavesNoHalfReply(t *testing.T) {
	conn := &board{}
	g, f, _ := streamed(t, conn)
	if err := f.link.Config.Set(gatewayconfig.BufferThreshold, 3); err != nil {
		t.Fatal(err)
	}
	g.heard(g.ctx, f, Event{Delta: "Half a reply"})
	g.unshow(g.ctx, f, true)
	if want := []string{"post p1 Half a reply ▉", "delete p1"}; !slices.Equal(conn.did, want) || f.stream != nil {
		t.Fatalf("did %q", conn.did)
	}
}

func TestRepliesShowAsDraftsWhereAnAppHasThem(t *testing.T) {
	conn := &drafts{}
	g, f, _ := streamed(t, conn)
	if err := f.link.Config.Set(gatewayconfig.BufferThreshold, 3); err != nil {
		t.Fatal(err)
	}
	g.heard(g.ctx, f, Event{Delta: "Writing"})
	g.heard(g.ctx, f, Event{Message: f.route.Sent + 1, Text: "Writing is done."})
	if want := []string{"draft Writing ▉", "post p1 Writing is done."}; !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
	// In a chat of several people the reply grows in a message, as drafts are one user's
	conn.did = nil
	f.route.Chat.Kind = Group
	g.heard(g.ctx, f, Event{Delta: "Hello all"})
	if len(conn.did) != 1 || !strings.HasPrefix(conn.did[0], "post p2 Hello all") {
		t.Fatalf("did %q", conn.did)
	}
}

func TestAnAccountWithoutDraftsGrowsItsRepliesInMessages(t *testing.T) {
	conn := &drafts{none: true}
	g, f, _ := streamed(t, conn)
	if err := f.link.Config.Set(gatewayconfig.BufferThreshold, 3); err != nil {
		t.Fatal(err)
	}
	g.heard(g.ctx, f, Event{Delta: "Writing"})
	g.heard(g.ctx, f, Event{Message: f.route.Sent + 1, Text: "Writing is done."})
	g.heard(g.ctx, f, Event{Delta: "Again"})
	// The draft is tried once for the connection, and every reply from then on grows in a message
	want := []string{"no draft", "post p1 Writing ▉", "edit p1 Writing is done.", "post p2 Again ▉"}
	if !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
}

func TestRepliesThatMayBeLeftOutAreHeldBack(t *testing.T) {
	conn := &board{}
	g, f, now := streamed(t, conn)
	if err := f.link.Config.Set(gatewayconfig.BufferThreshold, 2); err != nil {
		t.Fatal(err)
	}
	said := func(event Event) { g.heard(g.ctx, f, event) }
	// Nothing shows while the reply may yet be the word for staying silent, and nothing is posted once it is
	f.route.Quiet = true
	said(Event{Delta: "[SIL"})
	*now = now.Add(2 * time.Second)
	said(Event{Delta: "ENT]"})
	last := f.route.Sent + 1
	said(Event{Message: last, Text: "[SILENT]"})
	if len(conn.did) != 0 || f.route.Sent != last {
		t.Fatalf("did %q, sent %d", conn.did, f.route.Sent)
	}
	// A last line that may yet become the word waits too, and the word closing a reply never shows
	said(Event{Delta: "All done."})
	*now = now.Add(2 * time.Second)
	said(Event{Delta: "\n\n[SILE"})
	*now = now.Add(2 * time.Second)
	said(Event{Delta: "NT]"})
	said(Event{Message: last + 1, Text: "All done.\n\n[SILENT]"})
	if want := []string{"post p1 All done. ▉", "edit p1 All done."}; !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
	// A reply the chat watched grow that is then written again as the word goes where the chat may be left without one, and tells the
	// person who waited for a reply that none came
	conn.did = nil
	said(Event{Delta: "Let me think"})
	*now = now.Add(2 * time.Second)
	said(Event{Restart: true, Delta: "[SILENT]"})
	said(Event{Message: last + 2, Text: "[SILENT]"})
	if want := []string{"post p2 Let me think ▉", "delete p2"}; !slices.Equal(conn.did, want) || f.route.Sent != last+2 {
		t.Fatalf("did %q, sent %d", conn.did, f.route.Sent)
	}
	conn.did, f.route.Quiet = nil, false
	said(Event{Delta: "Let me think"})
	*now = now.Add(2 * time.Second)
	said(Event{Restart: true, Delta: "[SILENT]"})
	said(Event{Message: last + 3, Text: "[SILENT]"})
	if want := []string{"post p3 Let me think ▉", "edit p3 " + unexpectedSilence}; !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
}

// A connection of an app that shows the Markdown of a reply with a table itself
type layout struct {
	drafts
	fails bool
}

func (l *layout) Rich(_ context.Context, _ Chat, into, markdown string, _ Outgoing) (Sent, bool, error) {
	if !strings.Contains(markdown, "|") {
		return Sent{}, false, nil
	}
	if l.fails {
		return Sent{}, false, errors.New("the app is busy")
	}
	if into != "" {
		l.did = append(l.did, "rich "+into+" "+markdown)
		return Sent{IDs: []string{into}}, true, nil
	}
	l.next++
	id := "r" + string(rune('0'+l.next))
	l.did = append(l.did, "rich post "+id+" "+markdown)
	return Sent{IDs: []string{id}}, true, nil
}

func (l *layout) DraftRich(_ context.Context, _ Chat, markdown string) bool {
	if !strings.Contains(markdown, "|") {
		return false
	}
	l.did = append(l.did, "rich draft "+markdown)
	return true
}

func TestAppsThatShowMarkdownThemselves(t *testing.T) {
	conn := &layout{}
	g, f, now := streamed(t, conn)
	cfg := f.link.Config
	if err := cfg.Set(gatewayconfig.BufferThreshold, 2); err != nil {
		t.Fatal(err)
	}
	said := func(event Event) { g.heard(g.ctx, f, event) }
	// A reply nobody watched grow is posted by the app whole when it is the app's to show, and the usual way otherwise
	if err := cfg.Set(gatewayconfig.Streaming, false); err != nil {
		t.Fatal(err)
	}
	last := f.route.Sent + 1
	said(Event{Message: last, Text: "| a | b |"})
	said(Event{Message: last + 1, Text: "plain words"})
	if want := []string{"rich post r1 | a | b |", "post p2 plain words"}; !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
	// The draft of a reply is laid out by the app too, and by the usual draft while the reply holds nothing for it
	conn.did = nil
	if err := cfg.Set(gatewayconfig.Streaming, true); err != nil {
		t.Fatal(err)
	}
	said(Event{Delta: "A table"})
	*now = now.Add(2 * time.Second)
	said(Event{Delta: ":\n| a |"})
	said(Event{Message: last + 2, Text: "A table:\n| a |"})
	if want := []string{"draft A table ▉", "rich draft A table:\n| a |", "rich post r3 A table:\n| a |"}; !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
	// A reply that grew in messages takes its last form in the first of them, the others going
	conn.did = nil
	if err := cfg.Set(gatewayconfig.StreamingTransport, gatewayconfig.TransportEdit); err != nil {
		t.Fatal(err)
	}
	said(Event{Delta: "Rows"})
	*now = now.Add(2 * time.Second)
	said(Event{Message: last + 3, Text: "Rows\n| a |"})
	if want := []string{"post p4 Rows ▉", "rich p4 Rows\n| a |"}; !slices.Equal(conn.did, want) || f.route.Sent != last+3 {
		t.Fatalf("did %q, sent %d", conn.did, f.route.Sent)
	}
	// An app that fails to show it leaves the reply to go the usual way
	conn.did, conn.fails = nil, true
	said(Event{Delta: "More"})
	*now = now.Add(2 * time.Second)
	said(Event{Message: last + 4, Text: "More\n| b |"})
	if want := []string{"post p5 More ▉", "edit p5 More\n| b |"}; !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
}

// Characters of base64, which a long credential value is made of
const base64Chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// A credential value of so many base64 characters, the same for the same seed
func scrambled(length int, seed uint64) string {
	rnd := rand.New(rand.NewPCG(seed, seed))
	out := make([]byte, length)
	for i := range out {
		out[i] = base64Chars[rnd.IntN(len(base64Chars))]
	}
	return string(out)
}

// The text in the pieces of one to four characters an agent writes a reply in, the same for the same seed
func dribbled(text string, seed uint64) []string {
	rnd := rand.New(rand.NewPCG(seed, seed))
	runes := []rune(text)
	var out []string
	for len(runes) > 0 {
		size := min(rnd.IntN(4)+1, len(runes))
		out = append(out, string(runes[:size]))
		runes = runes[size:]
	}
	return out
}

// What the chat was shown by each post and each change of a message the board did
func framesOf(did []string) []string {
	var out []string
	for _, done := range did {
		verb, rest, _ := strings.Cut(done, " ")
		if verb != "post" && verb != "edit" {
			continue
		}
		_, text, _ := strings.Cut(rest, " ")
		out = append(out, text)
	}
	return out
}

// The runs of eight characters of the secret that any of the texts holds
func rawRuns(texts []string, secret string) []string {
	var out []string
	for i := 0; i+8 <= len(secret); i++ {
		run := secret[i : i+8]
		for _, text := range texts {
			if strings.Contains(text, run) && !slices.Contains(out, run) {
				out = append(out, run)
			}
		}
	}
	return out
}

func TestASecretAReplyHoldsNeverShowsBeforeItIsMasked(t *testing.T) {
	conn := &board{}
	g, f, now := streamed(t, conn)
	cfg := f.link.Config
	if err := cfg.Set(gatewayconfig.BufferThreshold, 1); err != nil {
		t.Fatal(err)
	}
	// Temporary credentials as a tool prints them, the labelled value far longer than any stretch a scrub looks back over
	credentials := func(label, value string) string {
		return "Temporary credentials:\n```json\n{\n  \"Credentials\": {\n    \"" + label + "\": \"" + value +
			"\",\n    \"Expiration\": \"2026-11-12T12:00:00Z\"\n  }\n}\n```\nDone."
	}
	for _, label := range []string{"Session" + "Token", "api_" + "key"} {
		for _, length := range []int{1000, 2000} {
			value := scrambled(length, uint64(length))
			text := credentials(label, value)
			if raw := rawRuns([]string{terminal.RedactChat(cfg, text)}, value); len(raw) > 0 {
				t.Fatalf("%s of %d: the reply sent whole shows %q of the value", label, length, raw)
			}
			conn.did = nil
			kept := ""
			for _, piece := range dribbled(text, uint64(length)) {
				g.heard(g.ctx, f, Event{Delta: piece})
				*now = now.Add(2 * time.Second)
				// The masked start of the reply only grows, and the reply goes on from it
				s := f.stream
				if s == nil {
					t.Fatalf("%s of %d: the reply stopped showing as it grew", label, length)
				}
				if !strings.HasPrefix(s.scrubbed, kept) || !strings.HasPrefix(s.text.String(), s.scrubbed) {
					t.Fatalf("%s of %d: the masked start %q does not go on from %q", label, length, s.scrubbed, kept)
				}
				kept = s.scrubbed
			}
			g.heard(g.ctx, f, Event{Message: f.route.Sent + 1, Text: text})
			frames := framesOf(conn.did)
			if len(frames) < 2 {
				t.Fatalf("%s of %d: the reply did not grow in the chat: %q", label, length, conn.did)
			}
			if raw := rawRuns(append(frames, kept), value); len(raw) > 0 {
				t.Fatalf("%s of %d: the chat was shown %q of the value", label, length, raw)
			}
		}
	}
	// A reply that ends without being kept takes its last form whole, with every secret in it masked and without the mark of a reply
	// still being written
	conn.did = nil
	key := "sk-" + "a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8s9T0"
	for _, piece := range dribbled("Here is the key: "+key+" and keep it safe.", 5) {
		g.heard(g.ctx, f, Event{Delta: piece})
		*now = now.Add(2 * time.Second)
	}
	g.heard(g.ctx, f, Event{Idle: true})
	frames := framesOf(conn.did)
	if len(frames) == 0 || strings.HasSuffix(frames[len(frames)-1], "▉") || !strings.HasSuffix(frames[len(frames)-1], "keep it safe.") {
		t.Fatalf("the reply that ended unkept shows %q", frames)
	}
	if raw := rawRuns(frames, key[len("sk-"):]); len(raw) > 0 {
		t.Fatalf("the chat was shown %q of the key", raw)
	}
}

func TestStreamedRepliesMaskPhoneNumbersUnlessTheProfileShowsThem(t *testing.T) {
	conn := &board{}
	g, f, now := streamed(t, conn)
	cfg := f.link.Config
	none := func() []config.Option { return nil }
	toolsconfig.Register(cfg, none, func(*config.Config) []config.Option { return nil }, none)
	if err := cfg.Set(gatewayconfig.BufferThreshold, 1); err != nil {
		t.Fatal(err)
	}
	// What the chat is shown of a reply as it grows and once it was kept
	watched := func(text string, seed uint64) []string {
		conn.did = nil
		for _, piece := range dribbled(text, seed) {
			g.heard(g.ctx, f, Event{Delta: piece})
			*now = now.Add(2 * time.Second)
		}
		g.heard(g.ctx, f, Event{Message: f.route.Sent + 1, Text: text})
		return framesOf(conn.did)
	}
	phone := "+12345678912"
	masked := phone[:4] + "****" + phone[len(phone)-4:]
	// A phone number is masked where the profile leaves the setting alone, and where it says to mask them
	for _, shown := range []any{nil, true} {
		if shown != nil {
			if err := cfg.Set(toolsconfig.RedactPhones, shown); err != nil {
				t.Fatal(err)
			}
		}
		frames := watched("Call "+phone+" now.", 1)
		if len(frames) == 0 || !strings.Contains(frames[len(frames)-1], masked) {
			t.Fatalf("%v: the chat was shown %q", shown, frames)
		}
		for _, frame := range frames {
			if strings.Contains(frame, phone) {
				t.Fatalf("%v: the chat was shown the phone number in %q", shown, frame)
			}
		}
	}
	// A profile that shows phone numbers in replies still has every other secret masked, whether it masks secrets in tool output or not
	secrets := []struct{ name, secret, body string }{
		{"key", "sk-" + "a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8s9T0", "a1B2c3D4e5F6g7H8i9J0"},
		{"access token", "ghp_" + "Ab3Cd4Ef5Gh6Ij7Kl8Mn9Op0Qr1St2Uv3Wx", "Ab3Cd4Ef5Gh6Ij7Kl8Mn9Op0Qr1St2Uv3Wx"},
		{"bot token", "bot1234567890:" + strings.Repeat("AAH", 13) + "x", "1234567890:" + strings.Repeat("AAH", 13) + "x"},
		{"bearer", "Bearer " + "Zq8Xw7Vu6Ts5Rq4Po3Nm2Lk1Ji0Hg9Fe8Dc7", "Zq8Xw7Vu6Ts5Rq4Po3Nm"},
		{"web token", "eyJhbGciOiJIUzI1NiJ9." + "eyJzdWIiOiIxMjM0NTY3ODkwIn0." + strings.Repeat("Sfl", 12),
			"eyJzdWIiOiIxMjM0NTY3ODkwIn0." + strings.Repeat("Sfl", 12)},
		{"database address", "postgres://admin:" + strings.Repeat("Hunter2Pw", 3) + "@db.example.invalid:5432/app", "Hunter2PwHunter2Pw"},
		{"assignment", "\nDB_PASS" + "WORD=" + strings.Repeat("Tr0ub4dor", 3) + "\n", "Tr0ub4dorTr0ub4dor"},
		{"private key", "-----BEGIN RSA PRIVATE KEY-----\nMIIEow" + strings.Repeat("IBAAKCAQEA", 6) + "\n-----END RSA PRIVATE KEY-----",
			"IBAAKCAQEAIBAAKCAQEA"},
	}
	if err := cfg.Set(toolsconfig.RedactPhones, false); err != nil {
		t.Fatal(err)
	}
	for _, hides := range []bool{true, false} {
		if err := cfg.Set(toolsconfig.RedactSecrets, hides); err != nil {
			t.Fatal(err)
		}
		for i, c := range secrets {
			frames := watched("Call "+phone+" now. "+c.secret+" done.", uint64(i+2))
			if len(frames) == 0 || !strings.Contains(frames[len(frames)-1], phone) {
				t.Fatalf("%s, secrets hidden %v: the chat was shown %q", c.name, hides, frames)
			}
			for _, frame := range frames {
				if strings.Contains(frame, c.body) {
					t.Fatalf("%s, secrets hidden %v: the chat was shown the secret in %q", c.name, hides, frame)
				}
			}
		}
	}
}

// A connection whose messages can be changed and taken back, with a line that says what the bot does and threads it names, which keeps
// what was done through it
type namer struct {
	board
}

func (n *namer) ShowStatus(_ context.Context, _ Chat, text string) error {
	n.did = append(n.did, "status "+text)
	return nil
}

func (n *namer) Thread(_ context.Context, chat Chat, _, name string) (Chat, error) {
	n.did = append(n.did, "thread "+name)
	chat.Thread = "t1"
	return chat, nil
}

func (n *namer) Rename(_ context.Context, _ Chat, _, to string) error {
	n.did = append(n.did, "rename "+to)
	return nil
}

func (n *namer) Topic(_ context.Context, chat Chat, name string) (Chat, error) {
	n.did = append(n.did, "topic "+name)
	chat.Thread = "t2"
	return chat, nil
}

func TestTextTheChatIsShownBesideAReplyHasItsSecretsMasked(t *testing.T) {
	conn := &namer{}
	g, f, _ := streamed(t, conn)
	cfg := f.link.Config
	token := "ghp_" + "Ab3Cd4Ef5Gh6Ij7Kl8Mn9Op0Qr1St2Uv3Wx"
	chat := f.route.chat()
	// Lines of tool progress, built up in one message or each in its own
	built := &trail{}
	built.mu.Lock()
	built.add(cfg, "💻 Terminal\n```\ngit push https://x:"+token+"@example.invalid/repo\n```")
	built.mu.Unlock()
	built.together(g.ctx, f.link, conn, chat, false)
	each := &trail{apart: true}
	each.mu.Lock()
	each.add(cfg, "🔎 Search: \"export GITHUB_TOKEN="+token+"\"")
	each.mu.Unlock()
	each.alone(g.ctx, f.link, conn, chat, false)
	if len(built.lines) != 1 || len(each.queued) != 0 || len(conn.did) != 2 {
		t.Fatalf("lines %q, waiting %q, did %q", built.lines, each.queued, conn.did)
	}
	// The notice that a long reply still runs, and the line that says what the bot does
	g.still(g.ctx, f.link, f.route, &work{}, "", "⏳ Working — 3 min — reading "+token)
	f.work, f.replying = &work{began: time.Now()}, true
	g.doing(g.ctx, f, []Call{{ID: "c1", Tool: "terminal", Arguments: `{"command": "echo ` + token + `"}`}})
	// What a feature does in the chat: a message changed, a thread started, renamed and found by its name
	if err := cfg.Set(gatewayconfig.Home("testapp"), chat.ID); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{ErrandEdit, ErrandThread, ErrandRename, ErrandTopic} {
		if _, err := g.Carry(g.ctx, "default", Errand{Aim: "testapp", Kind: kind, Message: "p1", Text: "deploy " + token}); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	var texts []string
	for _, verb := range []string{"post", "status", "edit", "thread", "rename", "topic"} {
		found := false
		for _, done := range conn.did {
			if rest, ok := strings.CutPrefix(done, verb+" "); ok {
				found = true
				texts = append(texts, rest)
			}
		}
		if !found {
			t.Fatalf("nothing was done as %s: %q", verb, conn.did)
		}
	}
	if raw := rawRuns(texts, token[len("ghp_"):]); len(raw) > 0 {
		t.Fatalf("the chat was shown %q of the token: %q", raw, conn.did)
	}
}
