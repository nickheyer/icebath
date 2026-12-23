package credentials

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	anthropicconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/config"
)

// scenario is what a fake claude program does when it runs setup-token.
type scenario int

const (
	// signs prints a link cut over two lines, asks for the code, and prints a token once it gets the right one.
	signs scenario = iota
	// quiet prints a line and ends without a token.
	quiet
	// waits prints a link and waits for an answer that never comes.
	waits
	// saves writes a Claude Code sign-in and ends without printing a token.
	saves
)

// The link and token the fake claude program prints, and the code the browser gives.
const (
	fakeLink  = "https://claude.example.test/oauth/authorize?code=true&state=first-half-second-half&scope=user"
	fakeToken = "sk-ant-oat01-fake_Token-123"
	fakeCode  = "the-code#the-state"
	savedKey  = "sk-ant-oat01-from-file"
)

// fakeClaude puts a claude program that does what does says first on PATH, and returns the folder its Claude Code sign-in goes to.
func fakeClaude(t *testing.T, does scenario) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, claudeName), []byte(claudeScripts[does]), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return t.TempDir()
}

// lockedBuffer is a buffer safe to write from the flow and read from the test.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// relayed records what a sign-in relayed to its client: the links shown and opened, the questions asked and the lines said. answer
// answers the questions, and showing and asking tell of each link shown and each question asked.
type relayed struct {
	mu                    sync.Mutex
	shown, opened, labels []string
	out                   lockedBuffer
	answer                func(label string) (string, bool)
	showing, asking       chan string
}

// prompter returns a prompter for the claude configuration folder config whose questions answer gives the answers to.
func (r *relayed) prompter(ctx context.Context, config string) *credentials.Prompter {
	r.showing, r.asking = make(chan string, 8), make(chan string, 8)
	return &credentials.Prompter{
		Ctx: ctx,
		Out: &r.out,
		Ask: func(label string, _ bool) (string, bool) {
			r.mu.Lock()
			r.labels = append(r.labels, label)
			r.mu.Unlock()
			select {
			case r.asking <- label:
			default:
			}
			return r.answer(label)
		},
		Show: func(link, _ string) {
			r.mu.Lock()
			r.shown = append(r.shown, link)
			r.mu.Unlock()
			select {
			case r.showing <- link:
			default:
			}
		},
		Open: func(link string) error {
			r.mu.Lock()
			r.opened = append(r.opened, link)
			r.mu.Unlock()
			return nil
		},
		Env: func(name string) string {
			if name == claudeConfigEnv {
				return config
			}
			return ""
		},
	}
}

// TestSetupTokenRelaysClaudeSetupToken verifies that the setup-token sign-in runs claude setup-token on a pseudo-terminal of its own:
// the link it prints, cut over two lines, is shown and sent to the user's browser whole, the code the user brings back is typed into
// the program, the lines it prints are said apart from the code's echo, and the token it prints is the account's and is never said.
func TestSetupTokenRelaysClaudeSetupToken(t *testing.T) {
	config := fakeClaude(t, signs)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r := &relayed{answer: func(label string) (string, bool) { return fakeCode, true }}
	signed, err := SetupToken.Run(r.prompter(ctx, config))
	if err != nil {
		t.Fatalf("SetupToken.Run = %v (said %q)", err, r.out.String())
	}
	if token, _ := signed.Fields[anthropicconfig.OAuthToken].(string); token != fakeToken {
		t.Fatalf("signed fields = %v, want the token claude setup-token printed (said %q)", signed.Fields, r.out.String())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Equal(r.shown, []string{fakeLink}) || !slices.Equal(r.opened, []string{fakeLink}) {
		t.Errorf("shown %v and opened %v, want the whole link %q once each", r.shown, r.opened, fakeLink)
	}
	if !slices.Equal(r.labels, []string{setupCode}) {
		t.Errorf("asked %v, want only %q", r.labels, setupCode)
	}
	said := r.out.String()
	for _, want := range []string{"Browser did not open? Use the link below to sign in:", "Store this token securely.",
		"Took the token claude setup-token printed."} {
		if !strings.Contains(said, want) {
			t.Errorf("said %q, want it to say %q", said, want)
		}
	}
	for _, never := range []string{"sk-ant-oat", fakeCode, "first-half"} {
		if strings.Contains(said, never) {
			t.Errorf("said %q, which holds %q", said, never)
		}
	}
}

// TestSetupTokenAsksForAPastedTokenWhenNoneWasPrinted verifies that a run of claude setup-token that ends without a token says so and
// falls back to the token the user pastes.
func TestSetupTokenAsksForAPastedTokenWhenNoneWasPrinted(t *testing.T) {
	config := fakeClaude(t, quiet)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r := &relayed{answer: func(label string) (string, bool) { return " sk-ant-oat01-pasted ", true }}
	signed, err := SetupToken.Run(r.prompter(ctx, config))
	if err != nil {
		t.Fatalf("SetupToken.Run = %v (said %q)", err, r.out.String())
	}
	if token, _ := signed.Fields[anthropicconfig.OAuthToken].(string); token != "sk-ant-oat01-pasted" {
		t.Fatalf("signed fields = %v, want the pasted token", signed.Fields)
	}
	said := r.out.String()
	for _, want := range []string{"Nothing to set up here.", "claude setup-token ended without printing a token.",
		"Run claude setup-token on any computer, then paste the token it prints."} {
		if !strings.Contains(said, want) {
			t.Errorf("said %q, want it to say %q", said, want)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Equal(r.labels, []string{"Setup token"}) {
		t.Errorf("asked %v, want only the pasted token", r.labels)
	}
}

// TestSetupTokenTakesTheClaudeCodeSignInTheRunChanged verifies that a run of claude setup-token that printed no token, and left a Claude
// Code sign-in other than the one before, signs in with that sign-in's token.
func TestSetupTokenTakesTheClaudeCodeSignInTheRunChanged(t *testing.T) {
	config := fakeClaude(t, saves)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r := &relayed{answer: func(label string) (string, bool) { return "", false }}
	signed, err := SetupToken.Run(r.prompter(ctx, config))
	if err != nil {
		t.Fatalf("SetupToken.Run = %v (said %q)", err, r.out.String())
	}
	if token, _ := signed.Fields[anthropicconfig.OAuthToken].(string); token != savedKey {
		t.Fatalf("signed fields = %v, want the token of the Claude Code sign-in the run saved (said %q)", signed.Fields, r.out.String())
	}
	if said := r.out.String(); strings.Contains(said, savedKey) || !strings.Contains(said, "Signed in to Claude Code.") {
		t.Errorf("said %q, want the program's line and never its token", said)
	}
}

// TestSetupTokenStopsWhenTheSignInIsCancelled verifies that a sign-in cancelled while claude setup-token waits for the code stops the
// program and ends as cancelled.
func TestSetupTokenStopsWhenTheSignInIsCancelled(t *testing.T) {
	config := fakeClaude(t, waits)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	flow, stop := context.WithCancel(ctx)
	r := &relayed{}
	r.answer = func(string) (string, bool) {
		<-flow.Done()
		return "", false
	}
	p := r.prompter(flow, config)
	done := make(chan error, 1)
	go func() {
		_, err := RunOAuthSetupToken(PoolEnv{Ctx: flow, Env: p.Env}, p)
		done <- err
	}()
	select {
	case link := <-r.showing:
		if link != "https://claude.example.test/oauth/authorize?state=waiting" {
			t.Errorf("shown %q, want the link the program printed", link)
		}
	case err := <-done:
		t.Fatalf("RunOAuthSetupToken = %v before it showed a link (said %q)", err, r.out.String())
	case <-ctx.Done():
		t.Fatal("the program's link was never shown")
	}
	select {
	case <-r.asking:
	case <-ctx.Done():
		t.Fatal("the code was never asked for")
	}
	stop()
	select {
	case err := <-done:
		if !credentials.Cancelled(err) {
			t.Fatalf("RunOAuthSetupToken = %v, want it cancelled", err)
		}
	case <-ctx.Done():
		t.Fatal("RunOAuthSetupToken did not end after the sign-in was cancelled")
	}
	if said := r.out.String(); strings.Contains(said, "Got ") {
		t.Errorf("said %q, want the program stopped before it read an answer", said)
	}
}

// TestSetupTokenPasteTakesTheToken verifies that the paste method asks for the token claude setup-token printed on any computer, keeps it
// as the account's OAuth token and clears its other tokens, and refuses an empty answer.
func TestSetupTokenPasteTakesTheToken(t *testing.T) {
	var out lockedBuffer
	answer := " sk-ant-oat01-pasted "
	var asked []string
	p := &credentials.Prompter{Ctx: context.Background(), Out: &out, Ask: func(label string, secret bool) (string, bool) {
		if !secret {
			t.Errorf("the token was asked for in the open with %q", label)
		}
		asked = append(asked, label)
		return answer, true
	}}
	signed, err := SetupTokenPaste.Run(p)
	if err != nil {
		t.Fatal(err)
	}
	if token, _ := signed.Fields[anthropicconfig.OAuthToken].(string); token != "sk-ant-oat01-pasted" {
		t.Fatalf("signed fields = %v, want the pasted token", signed.Fields)
	}
	for _, cleared := range []string{anthropicconfig.Token, anthropicconfig.RefreshToken, anthropicconfig.TokenExpires} {
		if value, ok := signed.Fields[cleared]; !ok || value != nil {
			t.Errorf("signed field %s = %v, want it cleared", cleared, value)
		}
	}
	if !slices.Equal(asked, []string{"Setup token"}) || !strings.Contains(out.String(), "Run claude setup-token on any computer") {
		t.Errorf("asked %v and said %q", asked, out.String())
	}
	// An empty answer is refused as a sign-in failure of its own, which the server sends to the client as the last step with its
	// sentence and advice.
	answer = "  "
	_, err = SetupTokenPaste.Run(p)
	if refused, ok := errors.AsType[*credentials.AuthError](err); !ok || refused.Code != "no_token" ||
		refused.Message != "No setup token was entered, so no account was added." {
		t.Errorf("an empty answer gave %v, want it refused as no_token with a whole sentence", err)
	}
}

// TestSetupOutputReadsWhatTheProgramDraws verifies how the output of claude setup-token is read: escape sequences, boxes and a carriage
// return's overwritten text are left out, a link cut at the end of a line goes on into the next, a terminal hyperlink gives its whole
// target, a cursor move to another line ends a line, a line drawn again is said once, the echo of a typed answer is never said, a secret
// is masked, and the token, cut over two lines too, is kept and never said.
func TestSetupOutputReadsWhatTheProgramDraws(t *testing.T) {
	var said []string
	o := &setupOutput{said: map[string]bool{}, say: func(line string) { said = append(said, line) }}
	for _, chunk := range []string{
		"\x1b[2K\x1b[1A\x1b[2K\x1b[GBrowser didn't open? Use the url below to sign in:\r\n\r\n",
		"\x1b[2mhttps://claude.example.test/oauth/authorize?code=true&state=first\x1b[22m\r\n\x1b[2m-hal",
		"f&scope=user\x1b[22m\r\n\r\n",
		"╭────╮\r\n│ Paste code here if prompted > │\r\n╰────╯\r\n",
		"│ Paste code here if prompted > │\r\n",
		"\x1b]8;;https://claude.example.test/manage\x07Manage\x1b]8;;\x07 your tokens\r\n",
		"Working\rReady to sign in\r\n",
		"Your key sk-ant-api03-abcdefghijklmnop1234 is masked\r\n",
	} {
		o.feed([]byte(chunk))
	}
	o.typed = []string{fakeCode}
	for _, chunk := range []string{
		"Paste code here > " + fakeCode + "\r\n",
		"Your OAuth token:\r\n\x1b[33msk-ant-oat01-first_part\x1b[39m\r\nsecond-part\r\n\r\nStore this token securely.\r\n",
		"Done\x1b[3;1HLast line",
	} {
		o.feed([]byte(chunk))
	}
	o.quiet()
	wantLinks := []string{"https://claude.example.test/oauth/authorize?code=true&state=first-half&scope=user", "https://claude.example.test/manage"}
	if !slices.Equal(o.links, wantLinks) {
		t.Errorf("links = %q, want %q", o.links, wantLinks)
	}
	if o.kept != "sk-ant-oat01-first_partsecond-part" {
		t.Errorf("kept %q, want the token joined from its two lines", o.kept)
	}
	want := []string{"Browser didn't open? Use the url below to sign in:", "Paste code here if prompted >", "Manage your tokens",
		"Ready to sign in", "Your OAuth token:", "Store this token securely.", "Done", "Last line"}
	var masked string
	for _, line := range said {
		if strings.HasPrefix(line, "Your key ") {
			masked = line
		}
	}
	said = slices.DeleteFunc(said, func(line string) bool { return line == masked })
	if !slices.Equal(said, want) {
		t.Errorf("said %q, want %q", said, want)
	}
	if masked == "" || strings.Contains(masked, "abcdefghijklmnop1234") {
		t.Errorf("said the key line as %q, want it said with the key masked", masked)
	}
}
