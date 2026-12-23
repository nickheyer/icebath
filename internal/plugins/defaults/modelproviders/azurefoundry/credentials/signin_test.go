package credentials

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	azurefoundryconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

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

// TestEntraBrowserSignInTakesAPastedAddress verifies that the interactive browser member of a Microsoft Entra ID sign-in, run for a
// client whose browser is on another computer (no browser opens here), shows its link with the loopback address it leads back to,
// opens its callback listener through the prompter so that the address the user pastes reaches it, waits for the browser as long as a
// browser sign-in takes rather than the few seconds a local credential gets, and signs in with the code the pasted address carried.
func TestEntraBrowserSignInTakesAPastedAddress(t *testing.T) {
	var form url.Values
	var formMu sync.Mutex
	authority := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		formMu.Lock()
		form, _ = url.ParseQuery(string(body))
		formMu.Unlock()
		if r.Method != http.MethodPost || r.URL.Path != "/organizations/oauth2/v2.0/token" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"access_token":"token-e","expires_in":3600}`)
	}))
	t.Cleanup(authority.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	links := make(chan string, 1)
	opened := make(chan *credentials.Callback, 1)
	var out lockedBuffer
	var asked []string
	var askedMu sync.Mutex
	values := map[string]string{"AZURE_TOKEN_CREDENTIALS": "interactivebrowsercredential", "AZURE_AUTHORITY_HOST": authority.URL}
	p := &credentials.Prompter{
		Ctx: ctx,
		Out: &out,
		Ask: func(label string, _ bool) (string, bool) {
			if strings.HasPrefix(label, "Tenant ID") {
				// Local Azure credentials, which this environment narrows to the interactive browser.
				return "", true
			}
			askedMu.Lock()
			asked = append(asked, label)
			askedMu.Unlock()
			return "", false
		},
		Show: func(link, _ string) {
			select {
			case links <- link:
			default:
			}
		},
		Opened: func(back *credentials.Callback) {
			select {
			case opened <- back:
			default:
			}
		},
		Settings: map[string]string{},
		Env: func(name string) string {
			return values[name]
		},
	}
	type result struct {
		signed credentials.Signed
		err    error
	}
	done := make(chan result, 1)
	go func() {
		signed, err := signInEntra(p)
		done <- result{signed, err}
	}()

	var link string
	select {
	case link = <-links:
	case r := <-done:
		t.Fatalf("the sign-in ended before it showed its link: %v (asked %v, said %q)", r.err, asked, out.String())
	case <-ctx.Done():
		t.Fatal("the sign-in never showed its link")
	}
	var back *credentials.Callback
	select {
	case back = <-opened:
	default:
		t.Fatal("the link was shown before the prompter was told of the listener it leads back to")
	}
	shown, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	redirect, state := shown.Query().Get("redirect_uri"), shown.Query().Get("state")
	if redirect != strings.TrimSuffix(back.Redirect, "/") || state == "" {
		t.Fatalf("link %q leads back to %q with state %q, want the listener at %q", link, redirect, state, back.Redirect)
	}
	// The browser ended on an address this computer's loopback, which it cannot reach; the user pastes it.
	if err := back.Deliver(redirect + "/?code=pasted-code&state=" + url.QueryEscape(state)); err != nil {
		t.Fatalf("the pasted address was refused: %v", err)
	}
	var r result
	select {
	case r = <-done:
	case <-ctx.Done():
		t.Fatal("the sign-in did not finish after the address was pasted")
	}
	if r.err != nil {
		t.Fatalf("signInEntra = %v (asked %v, said %q), want a sign-in", r.err, asked, out.String())
	}
	if mode, _ := r.signed.Fields[azurefoundryconfig.AuthMode].(string); mode != azurefoundryconfig.EntraID {
		t.Fatalf("signed fields = %v, want the Entra ID mode", r.signed.Fields)
	}
	if len(asked) != 0 {
		t.Fatalf("the sign-in asked %v, want no question past the tenant", asked)
	}
	formMu.Lock()
	code, grant := form.Get("code"), form.Get("grant_type")
	formMu.Unlock()
	if code != "pasted-code" || grant != "authorization_code" {
		t.Fatalf("token request carried grant %q and code %q, want the pasted code", grant, code)
	}
	if said := out.String(); !strings.Contains(said, "for up to "+strs.Span(browserWait)+".") {
		t.Fatalf("the sign-in said %q, want it to wait %s for the browser", said, strs.Span(browserWait))
	}
}

// TestEntraBrowserSignInAsksToSaveOnlyOnceItStoppedListening verifies that the interactive browser member of a Microsoft Entra ID
// sign-in is given the wait the client asked each wait of the sign-in to last, that the sign-in waits for the member longer than that,
// and that "Save these Entra ID settings anyway?" comes only once the member's listener closed, so an address the user pastes while it
// listens reaches the listener and is never taken as the answer to that question. The member's wait ends when the browser comes back
// with the provider's refusal, at once, rather than on a timer: the timer of a callback listener is proven in internal/credentials,
// whose tests set its least wait.
func TestEntraBrowserSignInAsksToSaveOnlyOnceItStoppedListening(t *testing.T) {
	authority := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "the browser came back refused, so nothing asks for a token", http.StatusTeapot)
	}))
	t.Cleanup(authority.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// back is the member's listener, which the flow opens and tells of on its own goroutine before it shows its link.
	var back *credentials.Callback
	// listening says, for the question to save anyway, whether the member's listener still took a pasted address when it was asked.
	listening := make(chan bool, 1)
	var out lockedBuffer
	values := map[string]string{"AZURE_TOKEN_CREDENTIALS": "interactivebrowsercredential", "AZURE_AUTHORITY_HOST": authority.URL}
	const wait = time.Second
	p := &credentials.Prompter{
		Ctx:     ctx,
		Out:     &out,
		Timeout: wait,
		Ask: func(label string, _ bool) (string, bool) {
			switch {
			case strings.HasPrefix(label, "Tenant ID"):
				return "", true
			case strings.HasPrefix(label, "Save these Entra ID settings anyway"):
				took := back != nil && back.Deliver(back.Redirect+"?code=late&state=late") == nil
				listening <- took
				return "n", true
			}
			return "", false
		},
		Show: func(link, _ string) {
			// The browser comes back with the provider's refusal, as when the user declines the sign-in.
			if back == nil {
				t.Error("the link was shown before the prompter was told of the listener it leads back to")
				return
			}
			if err := back.Deliver(back.Redirect + "?error=access_denied&error_description=declined"); err != nil {
				t.Errorf("the browser's return was refused: %v", err)
			}
		},
		Opened:   func(listener *credentials.Callback) { back = listener },
		Settings: map[string]string{},
		Env:      func(name string) string { return values[name] },
	}
	_, err := signInEntra(p)
	if !credentials.Cancelled(err) {
		t.Fatalf("signInEntra = %v (said %q), want it cancelled by the answer not to save", err, out.String())
	}
	select {
	case took := <-listening:
		if took {
			t.Fatalf("the sign-in asked whether to save anyway while the member still listened for the browser (said %q)", out.String())
		}
	default:
		t.Fatalf("the sign-in never asked whether to save anyway (said %q)", out.String())
	}
	said := out.String()
	if !strings.Contains(said, "for up to "+strs.Span(wait+exchangeWait)+".") {
		t.Fatalf("the sign-in said %q, want it to wait %s for the browser and its token", said, strs.Span(wait+exchangeWait))
	}
	if !strings.Contains(said, "Provider denied sign-in: declined.") {
		t.Fatalf("the sign-in said %q, want the refusal the browser came back with", said)
	}
}

// TestTheBrowserMemberIsGivenTheWaitTheClientAsked verifies that the interactive browser member of a sign-in's chain waits for the
// browser as long as the client asked each wait of the sign-in to last, and a runtime member as long as it always has.
func TestTheBrowserMemberIsGivenTheWaitTheClientAsked(t *testing.T) {
	env := environment(func(name string) (string, bool) {
		if name == "AZURE_TOKEN_CREDENTIALS" {
			return "interactivebrowsercredential", true
		}
		return "", false
	})
	for _, want := range []time.Duration{time.Second, callbackWait} {
		built, err := defaultChain(env, machine{vars: func() map[string]string { return nil }}, false, func(string) error { return nil },
			credentials.Listen, want, func(string) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		if len(built.members) != 1 {
			t.Fatalf("the chain holds %d members, want the interactive browser member alone", len(built.members))
		}
		if member, ok := built.members[0].(*browser); !ok || member.wait != want {
			t.Fatalf("the chain holds %#v, want the interactive browser member waiting %s", built.members[0], want)
		}
	}
}

// TestRuntimeBrowserMemberWaitsAsItAlwaysHas verifies that the token minter a provider uses outside a sign-in, whose interactive browser
// member listens with no prompter to tell, still waits five minutes for the browser and gives a token from it six minutes, as it did
// before a sign-in's client could set the member's wait.
func TestRuntimeBrowserMemberWaitsAsItAlwaysHas(t *testing.T) {
	t.Setenv("AZURE_TOKEN_CREDENTIALS", "interactivebrowsercredential")
	s := &Source{minters: map[string]*minter{}}
	m := s.minter(credentials.Account{})
	if m.failed != nil {
		t.Fatalf("the minter failed to build: %v", m.failed)
	}
	c, ok := m.credential.(*chain)
	if !ok || len(c.members) != 1 {
		t.Fatalf("the minter built %#v, want a chain of the interactive browser member alone", m.credential)
	}
	member, ok := c.members[0].(*browser)
	if !ok {
		t.Fatalf("the chain holds %T, want the interactive browser member", c.members[0])
	}
	if member.wait != 5*time.Minute || member.listen == nil || member.open == nil {
		t.Fatalf("the runtime browser member waits %v (listen set %t, open set %t), want 5m with its own listener and browser", member.wait,
			member.listen != nil, member.open != nil)
	}
	if got := m.wait(); got != 6*time.Minute {
		t.Fatalf("a token from the runtime browser member is waited for %v, want 6m", got)
	}
}
