package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSplit(t *testing.T) {
	same := func(text string) string { return text }
	count := func(text string) int { return len([]rune(text)) }
	if got := Split("  ", 10, same, count); got != nil {
		t.Errorf("empty text gave %q", got)
	}
	if got := Split("short", 0, same, count); len(got) != 1 || got[0] != "short" {
		t.Errorf("no limit gave %q", got)
	}
	text := "first paragraph here\n\nsecond paragraph here\n\nthird paragraph here"
	parts := Split(text, 30, same, count)
	if len(parts) != 3 || parts[0] != "first paragraph here" || parts[2] != "third paragraph here" {
		t.Errorf("paragraphs gave %q", parts)
	}
	for _, part := range Split(strings.Repeat("word ", 200), 64, same, count) {
		if count(part) > 64 {
			t.Errorf("part of %d characters is past the limit: %q", count(part), part)
		}
	}
	code := "intro\n\n```go\n" + strings.Repeat("line of code\n", 20) + "```\n\noutro"
	parts = Split(code, 120, same, count)
	if len(parts) < 3 {
		t.Fatalf("code gave %d parts", len(parts))
	}
	for i, part := range parts {
		if count(part) > 120 {
			t.Errorf("part %d is %d characters, past the limit", i, count(part))
		}
		if strings.Count(part, "```")%2 != 0 {
			t.Errorf("part %d leaves a block of code open: %q", i, part)
		}
	}
	if !strings.HasPrefix(parts[1], "```go\n") {
		t.Errorf("a block cut in two does not open again with its language: %q", parts[1])
	}
	// The limit counts what the app is sent, so a rendering that grows the text cuts sooner
	doubled := func(text string) string { return text + text }
	for _, part := range Split(strings.Repeat("ab ", 100), 40, doubled, count) {
		if count(part) > 40 {
			t.Errorf("rendered part of %d characters is past the limit", count(part))
		}
	}
	if got := Split(strings.Repeat("x", 25), 10, same, count); len(got) != 3 || got[0] != strings.Repeat("x", 10) {
		t.Errorf("text with no place to cut gave %q", got)
	}
}

func TestCommand(t *testing.T) {
	for text, want := range map[string][2]string{
		"/new":                {"new", ""},
		"/Stop@icebath_bot":   {"stop", ""},
		"/model model-a fast": {"model", "model-a fast"},
		"hello /new":          {"", "hello /new"},
		"  /reset\nand more":  {"reset", ""},
	} {
		word, rest := command(text)
		if word != want[0] || (want[0] == "" || want[1] != "") && rest != want[1] {
			t.Errorf("command(%q) = %q, %q, want %q, %q", text, word, rest, want[0], want[1])
		}
	}
}

func TestNumbered(t *testing.T) {
	choices := []string{"red", "green", "blue"}
	if got := numbered("2", choices, false); len(got) != 1 || got[0] != "green" {
		t.Errorf("one number gave %q", got)
	}
	if got := numbered("1, 3", choices, true); len(got) != 2 || got[0] != "red" || got[1] != "blue" {
		t.Errorf("several numbers gave %q", got)
	}
	for _, text := range []string{"1 3", "4", "0", "red", "2 apples"} {
		if got := numbered(text, choices, false); got != nil {
			t.Errorf("numbered(%q) = %q, want none", text, got)
		}
	}
}

func TestKindOfFile(t *testing.T) {
	for name, want := range map[string]string{"a.PNG": Image, "b.ogg": Audio, "c.mp4": Video, "d.gif": Animation, "e.pdf": Document, "f": Document} {
		if got := KindOf(name); got != want {
			t.Errorf("KindOf(%q) = %q, want %q", name, got, want)
		}
	}
}

// An access token a reply and an app's failure quote
const postedToken = "ghp_" + "Ab3Cd4Ef5Gh6Ij7Kl8Mn9Op0Qr1St2Uv3Wx"

// A connection that takes text and refuses every file, saying why in words that quote a credential
type fileless struct {
	wire
}

func (f *fileless) Send(ctx context.Context, chat Chat, message Outgoing) (Sent, error) {
	if len(message.Files) > 0 {
		return Sent{}, Refuse(errors.New("the upload was refused for the account token " + postedToken))
	}
	return f.wire.Send(ctx, chat, message)
}

// Every post has every secret in it masked before it leaves for the chat: a reply the session wrote, a notice a command gives, a result
// sent to a chat, and the notice of a file the app refused, whose reason quotes a credential. The rest of each stays as written
func TestPostsMaskTheSecretsTheyHold(t *testing.T) {
	g, link, agent, _, _ := routed(t)
	conn := &fileless{}
	link.conn = conn
	direct := Chat{ID: "u1", Kind: Direct}
	// A reply of the session
	agent.mu.Lock()
	agent.answer = "The deploy key is " + postedToken + ", keep it safe."
	agent.mu.Unlock()
	asked := wrote(direct, "u1", "where is the deploy key?")
	talk(t, g, link, asked)
	g.catchUp(g.ctx, link, kept(t, g, link, asked))
	if last := conn.last(); !strings.Contains(last, "The deploy key is ") || !strings.HasSuffix(last, ", keep it safe.") {
		t.Fatalf("the reply was posted as %q", last)
	}
	// A notice, and a result with a file the app refuses
	g.tell(g.ctx, link, kept(t, g, link, asked), "Saved the token "+postedToken+" to the vault.")
	report := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(report, []byte("all good"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := g.post(g.ctx, link, Chat{ID: "c1"}, "Rotated "+postedToken+".\nMEDIA:"+report, "", false); err != nil {
		t.Fatal(err)
	}
	conn.mu.Lock()
	posted := slices.Clone(conn.posted)
	conn.mu.Unlock()
	refused := slices.IndexFunc(posted, func(text string) bool { return strings.Contains(text, "could not be sent here") })
	if refused < 0 || !slices.ContainsFunc(posted, func(text string) bool { return strings.Contains(text, "Saved the token ") }) ||
		!slices.ContainsFunc(posted, func(text string) bool { return strings.HasPrefix(text, "c1 Rotated ") }) {
		t.Fatalf("posted %q", posted)
	}
	if raw := rawRuns(posted, postedToken[len("ghp_"):]); len(raw) > 0 {
		t.Fatalf("the chat was shown %q of the token: %q", raw, posted)
	}
}
