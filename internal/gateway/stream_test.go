package gateway

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// board is a test connection supporting message edits and deletions while recording operations.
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

// drafts is a test connection that supports or rejects Draft updates.
type drafts struct {
	board
	none bool
}

func (d *drafts) Draft(_ context.Context, _ Chat, text string) error {
	if d.none {
		d.did = append(d.did, "no draft")
		return errors.New("drafts not supported for this account")
	}
	d.did = append(d.did, "draft "+text)
	return nil
}

// streamed creates a test gateway with a mocked clock and an active conversation route.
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
	// Restarts replace streamed content; unpersisted completions remove the cursor; whitespace-only replies are cleared.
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
		t.Fatalf("whitespace-only reply posted: %q", conn.did)
	}
	// Replies exceeding FreshFinal are reposted cleanly on completion, and the streamed message goes once the repost landed.
	if err := cfg.Set(gatewayconfig.FreshFinal, "30s"); err != nil {
		t.Fatal(err)
	}
	conn.did = nil
	said(Event{Delta: "Thinking hard"})
	*now = now.Add(time.Minute)
	said(Event{Message: last + 1, Text: "Done at last."})
	if want := []string{"post p3 Thinking hard ▉", "post p4 Done at last.", "delete p3"}; !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
	// Rejected edits keep the streamed head and post only the rest; disabling streaming suppresses live updates.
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
	if want := []string{"post p5 Start of it ▉", "post p6 and more of it and yet more."}; !slices.Equal(conn.did, want) {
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
	// Verify each message holds its exact final part without deletions or duplicates.
	held := map[string]string{}
	var order []string
	for _, did := range conn.did {
		verb, rest, _ := strings.Cut(did, " ")
		id, text, _ := strings.Cut(rest, " ")
		if verb == "delete" {
			t.Fatalf("unexpected delete: %q", conn.did)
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
	want := f.link.split(f.route.chat(), whole)
	if len(want) < 3 || !slices.Equal(shown, want) {
		t.Fatalf("shown = %q, want %q", shown, want)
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
	// Group chats stream by editing messages since drafts are single-user only.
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
	// Drafts are attempted once per connection before switching to message edits.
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
	// Suppress updates while text may still match a silence token.
	f.route.Quiet = true
	said(Event{Delta: "[SIL"})
	*now = now.Add(2 * time.Second)
	said(Event{Delta: "ENT]"})
	last := f.route.Sent + 1
	said(Event{Message: last, Text: "[SILENT]"})
	if len(conn.did) != 0 || f.route.Sent != last {
		t.Fatalf("did %q, sent %d", conn.did, f.route.Sent)
	}
	// Withhold potential trailing silence-token lines and strip them on completion.
	said(Event{Delta: "All done."})
	*now = now.Add(2 * time.Second)
	said(Event{Delta: "\n\n[SILE"})
	*now = now.Add(2 * time.Second)
	said(Event{Delta: "NT]"})
	said(Event{Message: last + 1, Text: "All done.\n\n[SILENT]"})
	if want := []string{"post p1 All done. ▉", "edit p1 All done."}; !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
	// If a restarted reply becomes silent, delete streamed messages when permitted or show unexpectedSilence otherwise.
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

// layout is a test connection supporting Richer and RichDrafter markdown table rendering.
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
	// Non-streamed replies use Richer when accepted, otherwise standard Send.
	if err := cfg.Set(gatewayconfig.Streaming, false); err != nil {
		t.Fatal(err)
	}
	last := f.route.Sent + 1
	said(Event{Message: last, Text: "| a | b |"})
	said(Event{Message: last + 1, Text: "plain words"})
	if want := []string{"rich post r1 | a | b |", "post p2 plain words"}; !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
	// Streamed drafts use RichDrafter once rich markdown appears.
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
	// Message-edit streams replace their first message using Richer on completion.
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
	// Errors in Richer fall back to standard message edits.
	conn.did, conn.fails = nil, true
	said(Event{Delta: "More"})
	*now = now.Add(2 * time.Second)
	said(Event{Message: last + 4, Text: "More\n| b |"})
	if want := []string{"post p5 More ▉", "edit p5 More\n| b |"}; !slices.Equal(conn.did, want) {
		t.Fatalf("did %q", conn.did)
	}
}

// Base64 alphabet for generating synthetic long credential values.
const base64Chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// scrambled generates a deterministic base64 string of length from seed.
func scrambled(length int, seed uint64) string {
	rnd := rand.New(rand.NewPCG(seed, seed))
	out := make([]byte, length)
	for i := range out {
		out[i] = base64Chars[rnd.IntN(len(base64Chars))]
	}
	return string(out)
}

// dribbled splits text into deterministic 1-4 rune chunks from seed.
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

// framesOf extracts posted and edited message texts from recorded board operations.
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

// rawRuns returns any 8-byte substrings of secret present in texts.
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
	// Simulate long JSON credential output exceeding the incremental scrub lookback window.
	credentials := func(label, value string) string {
		return "Temporary credentials:\n```json\n{\n  \"Credentials\": {\n    \"" + label + "\": \"" + value +
			"\",\n    \"Expiration\": \"2026-11-12T12:00:00Z\"\n  }\n}\n```\nDone."
	}
	for _, label := range []string{"Session" + "Token", "api_" + "key"} {
		for _, length := range []int{1000, 2000} {
			value := scrambled(length, uint64(length))
			text := credentials(label, value)
			if raw := rawRuns([]string{terminal.RedactChat(cfg, text)}, value); len(raw) > 0 {
				t.Fatalf("%s (%d): RedactChat leaked %q", label, length, raw)
			}
			conn.did = nil
			kept := ""
			for _, piece := range dribbled(text, uint64(length)) {
				g.heard(g.ctx, f, Event{Delta: piece})
				*now = now.Add(2 * time.Second)
				// Verify the scrubbed prefix grows monotonically.
				s := f.stream
				if s == nil {
					t.Fatalf("%s (%d): stream cleared mid-reply", label, length)
				}
				if !strings.HasPrefix(s.scrubbed, kept) || !strings.HasPrefix(s.text.String(), s.scrubbed) {
					t.Fatalf("%s (%d): scrubbed prefix %q did not extend %q", label, length, s.scrubbed, kept)
				}
				kept = s.scrubbed
			}
			g.heard(g.ctx, f, Event{Message: f.route.Sent + 1, Text: text})
			frames := framesOf(conn.did)
			if len(frames) < 2 {
				t.Fatalf("%s (%d): expected incremental frames, got %q", label, length, conn.did)
			}
			if raw := rawRuns(append(frames, kept), value); len(raw) > 0 {
				t.Fatalf("%s (%d): chat leaked secret fragments %q", label, length, raw)
			}
		}
	}
	// Unpersisted replies finalize with full redaction and remove the streaming cursor.
	conn.did = nil
	key := "sk-" + "a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8s9T0"
	for _, piece := range dribbled("Here is the key: "+key+" and keep it safe.", 5) {
		g.heard(g.ctx, f, Event{Delta: piece})
		*now = now.Add(2 * time.Second)
	}
	g.heard(g.ctx, f, Event{Idle: true})
	frames := framesOf(conn.did)
	if len(frames) == 0 || strings.HasSuffix(frames[len(frames)-1], "▉") || !strings.HasSuffix(frames[len(frames)-1], "keep it safe.") {
		t.Fatalf("unpersisted final frames = %q", frames)
	}
	if raw := rawRuns(frames, key[len("sk-"):]); len(raw) > 0 {
		t.Fatalf("chat leaked key fragments %q", raw)
	}
}

func TestStreamedRepliesMaskPhoneNumbersUnlessTheProfileShowsThem(t *testing.T) {
	conn := &board{}
	g, f, now := streamed(t, conn)
	cfg := f.link.Config
	none := func() []config.Option { return nil }
	toolsconfig.Register(cfg, none, func(*config.Config) []config.Option { return nil }, none)
	// A made-up key stands in for what a chat app's plugin declares for its service. It belongs to no real service and has the
	// structure of a key no fixed prefix marks: an account number, an exclamation mark and a secret. The masker takes the declaration
	// the way the kernel hands it over, and goes back to the built-in shapes when the test ends.
	declaredKey := regexp2.MustCompile(`(?<![A-Za-z_\d])(\d{8,})!([-A-Za-z0-9_]{30,})`, regexp2.None)
	maskDeclared := func(text string, _ func(string) string) string {
		if !strings.Contains(text, "!") {
			return text
		}
		return redact.Replace(declaredKey, text, func(m *regexp2.Match) string { return m.GroupByNumber(1).String() + "!***" })
	}
	cfg.Register(config.Credentials{Shapes: []config.CredentialShape{{Title: "Made-up declared key", Loose: true, Mask: maskDeclared}}})
	masks := redact.New()
	masks.Declaring(cfg.CredentialShapes)
	masks.Refresh()
	t.Cleanup(func() { redact.New().Refresh() })
	if err := cfg.Set(gatewayconfig.BufferThreshold, 1); err != nil {
		t.Fatal(err)
	}
	// watched streams text in chunks and returns all rendered post/edit frames.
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
	// Phone numbers are masked by default and when RedactPhones is true.
	for _, shown := range []any{nil, true} {
		if shown != nil {
			if err := cfg.Set(toolsconfig.RedactPhones, shown); err != nil {
				t.Fatal(err)
			}
		}
		frames := watched("Call "+phone+" now.", 1)
		if len(frames) == 0 || !strings.Contains(frames[len(frames)-1], masked) {
			t.Fatalf("%v: frames = %q", shown, frames)
		}
		for _, frame := range frames {
			if strings.Contains(frame, phone) {
				t.Fatalf("%v: leaked unmasked phone in %q", shown, frame)
			}
		}
	}
	// With RedactPhones=false, other secrets remain masked regardless of RedactSecrets.
	secrets := []struct{ name, secret, body string }{
		{"key", "sk-" + "a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8s9T0", "a1B2c3D4e5F6g7H8i9J0"},
		{"access token", "ghp_" + "Ab3Cd4Ef5Gh6Ij7Kl8Mn9Op0Qr1St2Uv3Wx", "Ab3Cd4Ef5Gh6Ij7Kl8Mn9Op0Qr1St2Uv3Wx"},
		{"declared key", "1234567890!" + strings.Repeat("AAH", 13) + "x", strings.Repeat("AAH", 13) + "x"},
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
				t.Fatalf("%s (RedactSecrets=%v): frames = %q", c.name, hides, frames)
			}
			for _, frame := range frames {
				if strings.Contains(frame, c.body) {
					t.Fatalf("%s (RedactSecrets=%v): leaked secret in %q", c.name, hides, frame)
				}
			}
		}
	}
}

// namer is a test connection supporting status updates, thread creation, renaming, and topics.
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
	// Tool progress trails, both combined and per-line.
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
	// Long-running progress notice and typing status text.
	g.still(g.ctx, f.link, f.route, &work{}, "", "Working - 3 min - reading "+token)
	f.work, f.replying = &work{began: time.Now()}, true
	g.doing(g.ctx, f, []Call{{ID: "c1", Tool: "terminal", Arguments: `{"command": "echo ` + token + `"}`}})
	// Errand operations: edits, threads, renames, and topic lookups.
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
			t.Fatalf("missing operation %s: %q", verb, conn.did)
		}
	}
	if raw := rawRuns(texts, token[len("ghp_"):]); len(raw) > 0 {
		t.Fatalf("chat leaked token fragments %q: %q", raw, conn.did)
	}
}

type flakyBoard struct {
	board
	sendErr error
}

func (b *flakyBoard) Send(ctx context.Context, chat Chat, message Outgoing) (Sent, error) {
	if b.sendErr != nil {
		err := b.sendErr
		b.sendErr = nil
		return Sent{}, err
	}
	return b.board.Send(ctx, chat, message)
}

func TestReplacedStreamKeepsTextUntilRepostLands(t *testing.T) {
	conn := &flakyBoard{}
	g, f, now := streamed(t, conn)
	cfg := f.link.Config
	if err := cfg.Set(gatewayconfig.BufferThreshold, 5); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(gatewayconfig.FreshFinal, "30s"); err != nil {
		t.Fatal(err)
	}
	store, err := g.store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	appendRow := func(text string) int64 {
		t.Helper()
		if err := store.Append(g.ctx, f.route.Session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}); err != nil {
			t.Fatal(err)
		}
		rows, err := store.Messages(g.ctx, f.route.Session, sessions.Display)
		if err != nil || len(rows) == 0 {
			t.Fatalf("Messages = %v, %v", rows, err)
		}
		return rows[len(rows)-1].GetId()
	}

	// Permanent refusal on replacement keeps and unsticks the streamed preview instead of deleting it.
	conn.did = nil
	g.heard(g.ctx, f, Event{Delta: "Thinking hard"})
	*now = now.Add(time.Minute)
	refusedRow := appendRow("Done at last.")
	conn.sendErr = &Refusal{Err: errors.New("chat rejected post")}
	g.heard(g.ctx, f, Event{Message: refusedRow, Text: "Done at last."})
	if want := []string{"post p1 Thinking hard ▉", "edit p1 Thinking hard"}; !slices.Equal(conn.did, want) {
		t.Fatalf("after permanent refusal, did = %q, want %q", conn.did, want)
	}
	if f.replaced != nil || f.route.Replaced != nil || f.route.Sent != refusedRow {
		t.Fatalf("after permanent refusal: f.replaced=%v r.Replaced=%+v r.Sent=%d", f.replaced, f.route.Replaced, f.route.Sent)
	}

	// A transient failure unsticks the preview without deleting it. The reply recovery ledger owes the final reply from then on, and
	// the saved r.Replaced deletes the preview once the ledger's retry posts the reply.
	conn.did = nil
	g.heard(g.ctx, f, Event{Delta: "Working now"})
	*now = now.Add(time.Minute)
	retryRow := appendRow("Final answer.")
	conn.sendErr = errors.New("temporary 502")
	g.heard(g.ctx, f, Event{Message: retryRow, Text: "Final answer."})
	if want := []string{"post p2 Working now ▉", "edit p2 Working now"}; !slices.Equal(conn.did, want) {
		t.Fatalf("after transient failure, did = %q, want %q", conn.did, want)
	}
	if f.route.Replaced == nil || f.route.Replaced.Message != retryRow || !slices.Equal(f.route.Replaced.IDs, []string{"p2"}) {
		t.Fatalf("persisted r.Replaced = %+v", f.route.Replaced)
	}
	// The stream held in memory is dropped, so only the saved route state can clean p2 up.
	f.replaced = nil
	f.route.mu.Lock()
	key := f.route.Key
	f.route.mu.Unlock()
	g.redeliver(g.ctx, f.link, authority.ClaimedObligation{Obligation: authority.Obligation{
		ID: obligationID(key, obligationRef(retryRow), "Final answer."), SessionKey: key, Platform: f.link.Platform.Name, Chat: "u1",
		Content: "Final answer.", Profile: f.link.Profile()}, Attempts: 1, Runtime: true})
	if want := []string{"post p2 Working now ▉", "edit p2 Working now", "post p3 Final answer.", "delete p2"}; !slices.Equal(conn.did, want) {
		t.Fatalf("after ledger retry, did = %q, want %q", conn.did, want)
	}
	if f.route.Replaced != nil || f.route.Sent != retryRow {
		t.Fatalf("after ledger retry: r.Replaced=%+v r.Sent=%d", f.route.Replaced, f.route.Sent)
	}

	// Without the ledger the catch-up owes the reply: it posts it on its next pass and deletes the preview from the saved route state.
	if err := cfg.Set(gatewayconfig.DeliveryLedger, false); err != nil {
		t.Fatal(err)
	}
	conn.did = nil
	g.heard(g.ctx, f, Event{Delta: "Looking again"})
	*now = now.Add(time.Minute)
	lateRow := appendRow("Last answer.")
	conn.sendErr = errors.New("temporary 502")
	g.heard(g.ctx, f, Event{Message: lateRow, Text: "Last answer."})
	if want := []string{"post p4 Looking again ▉", "edit p4 Looking again"}; !slices.Equal(conn.did, want) {
		t.Fatalf("after transient failure without the ledger, did = %q, want %q", conn.did, want)
	}
	if f.route.Replaced == nil || f.route.Replaced.Message != lateRow || !slices.Equal(f.route.Replaced.IDs, []string{"p4"}) ||
		f.route.Sent >= lateRow {
		t.Fatalf("without the ledger: r.Replaced=%+v r.Sent=%d", f.route.Replaced, f.route.Sent)
	}
	f.replaced = nil
	f.route.mu.Lock()
	f.route.behind = time.Time{}
	f.route.mu.Unlock()
	g.catchUp(g.ctx, f.link, f.route)
	if want := []string{"post p4 Looking again ▉", "edit p4 Looking again", "post p5 Last answer.", "delete p4"}; !slices.Equal(conn.did, want) {
		t.Fatalf("after catchUp retry, did = %q, want %q", conn.did, want)
	}
	if f.route.Replaced != nil || f.route.Sent != lateRow {
		t.Fatalf("after catchUp retry: r.Replaced=%+v r.Sent=%d", f.route.Replaced, f.route.Sent)
	}
}
