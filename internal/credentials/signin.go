package credentials

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Prompter connects interactive sign-in flows with the UI or CLI terminal.
type Prompter struct {
	Ctx context.Context
	// Output writer for status lines during sign-in.
	Out io.Writer
	// Prompts for a line of input (masked when secret is true); returns false if canceled.
	Ask func(label string, secret bool) (string, bool)
	// Displays the verification URL and optional device code.
	Show func(link, code string)
	// Opens a URL in the local browser.
	Open func(link string) error
	// Listening is told the loopback address where the flow awaits the browser's return, and an empty address once it stops. A flow
	// calls it when its link may leave that address out. Nil when nobody asks.
	Listening func(redirect string)
	// Opened is told of each callback listener the flow opens through Listen or ListenOn, the listener an address the user pastes
	// goes to: the flow's own, found by what it is and never by the address it listens at, which another sign-in can hold too. Nil
	// when nobody asks.
	Opened func(back *Callback)
	// Whether the flow may open a browser automatically.
	Browser bool
	// Step timeout override; zero uses the flow default.
	Timeout time.Duration
	// Named flow options (such as browser, key, or provider-specific options declared in For).
	Options map[string]string
	// True when running in an interactive CLI terminal rather than a GUI page.
	Terminal bool
	// Provider settings read by the frontend before sign-in begins.
	Settings map[string]string
	// Environment lookup on the client host for proxy, CA, and system variables.
	Env httpx.Env
	// Target profile name; if empty, uses the active window's profile.
	Profile string
}

// Option returns the trimmed sign-in option value for name.
func (p *Prompter) Option(name string) string {
	return strings.TrimSpace(p.Options[name])
}

// Wait returns the configured sign-in timeout, or fallback if unset.
func (p *Prompter) Wait(fallback time.Duration) time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return fallback
}

// Say prints a formatted line to p.Out.
func (p *Prompter) Say(format string, args ...any) {
	fmt.Fprintf(p.Out, format+"\n", args...)
}

// Signed holds the account fields and identity produced by a successful sign-in.
type Signed struct {
	Fields map[string]any
	// Email or username used as the default account name when none is given.
	Identity string
}

// SignIn defines an interactive authentication flow exposed in connectors and auth add.
type SignIn struct {
	// Provider spec name.
	Spec string
	// Display label for the connector option (e.g., "Subscription account").
	Title string
	// Optional short description shown next to Title in the /providers connection menu.
	About string
	// Flow type selector for auth add --type (e.g., oauth or api-key).
	Type string
	// Name the flow is started by where several flows of one kind share a type. Empty starts it by its type, or its title without one.
	Name string
	Run  func(p *Prompter) (Signed, error)
	// Additional provider specs that authenticate via this OAuth flow with preset options.
	For map[string]map[string]string
	// Help text for the --browser flow when offered alongside device code.
	Browser string
	// Requires an interactive terminal when auth add runs without --type.
	Attended bool
	// True if signing in with an identity invalidates existing sessions for that identity.
	Exclusive bool
	// Instructions shown when a provider signs in externally rather than via OAuth.
	Elsewhere string
	// Env vars shared with external tools, mapped to status descriptions for auth list.
	Shared map[string]string
}

// SignerIn is implemented by a credential source whose provider kind has sign-in flows.
type SignerIn interface {
	// SignIns returns the sign-in flows of the provider kind.
	SignIns() []SignIn
}

// ProfileSignerIn is implemented by a credential source whose sign-in flows differ from profile to profile, such as the flows the
// extensions of a profile bring.
type ProfileSignerIn interface {
	// SignInsIn returns the sign-in flows the profile of cfg has from this source.
	SignInsIn(ctx context.Context, cfg *config.Config) []SignIn
}

// SignIns collects the sign-in flows every profile has, from every credential source that has some, in registration order.
func (r *Registry) SignIns() []SignIn {
	var ways []SignIn
	for _, registrant := range r.root().registrants {
		if signer, ok := registrant.(SignerIn); ok {
			ways = append(ways, signer.SignIns()...)
		}
	}
	return ways
}

// SignInsIn collects the sign-in flows of the profile of cfg: the ones every profile has, then the ones that profile alone has.
func (r *Registry) SignInsIn(ctx context.Context, cfg *config.Config) []SignIn {
	ways := r.SignIns()
	for _, registrant := range r.root().registrants {
		if signer, ok := registrant.(ProfileSignerIn); ok {
			ways = append(ways, signer.SignInsIn(ctx, cfg)...)
		}
	}
	return ways
}

// Standard sign-in type names accepted by auth add --type.
const (
	OAuth  = "oauth"
	APIKey = "api-key"
)

// remote lists environment variables indicating an SSH or remote workspace without a local browser.
var remote = []string{"SSH_CLIENT", "SSH_TTY", "CLOUD_SHELL", "CODESPACES", "CODESPACE_NAME", "GITPOD_WORKSPACE_ID", "REPL_ID", "STACKBLITZ"}

// Remote reports whether the current process is running in a remote session without a local browser.
func Remote() bool {
	for _, name := range remote {
		if os.Getenv(name) != "" {
			return true
		}
	}
	return false
}

// Pending prints a status message and appends a Ctrl+C hint in terminal sessions.
func (p *Prompter) Pending(text string) {
	if p.Terminal {
		text += " Press ctrl+c to stop."
	}
	p.Say("%s", text)
}

// Instructions displays the verification URL and optional code, then opens the browser if allowed.
func (p *Prompter) Instructions(link, code string) {
	if p.Show != nil {
		p.Show(link, code)
	} else {
		p.Say("")
		p.Say("To continue:")
		p.Say("  1. Open this URL in your browser: %s", link)
		if code != "" {
			p.Say("  2. Enter this code when prompted: %s", code)
		}
	}
	p.OpenBrowser(link, "  Opened in your browser.", "  Could not open browser automatically; open the URL manually.")
}

// OpenBrowser opens link in the local browser when enabled and not remote, printing opened or failed.
func (p *Prompter) OpenBrowser(link, opened, failed string) {
	if !p.Browser || Remote() || p.Open == nil {
		return
	}
	if err := p.Open(link); err != nil {
		p.Say("%s", failed)
		return
	}
	p.Say("%s", opened)
}

// Callback runs a temporary local HTTP server to receive OAuth redirect responses.
type Callback struct {
	// Redirect URI registered with the OAuth provider.
	Redirect string
	listener net.Listener
	server   *http.Server
	answer   chan url.Values
	// mu guards the fields below. An answer is taken under mu (take), and put on answer before mu is let go.
	mu sync.Mutex
	// closed is set by the end of the wait (settle) and by Close, so that neither a pasted address nor the browser's return that comes
	// afterwards is taken for nobody.
	closed bool
	// taken is set once the browser's return or a pasted address answered the flow, so a later paste is told the flow has its answer,
	// and cleared when a cancelled flow drops the answer it had not received (settle). refused says that answer carries the provider's
	// error, so a browser that comes back afterwards is shown the sign-in failed, whatever it carries itself.
	taken, refused bool
}

// leastWait is the shortest wait for the browser a callback listener holds, whatever wait its flow asks for (Wait).
var leastWait = 5 * time.Second

// Listen starts an HTTP callback server on host:port and path, using busy as the error code if the port is unavailable.
func Listen(host string, port int, path, name, busy string) (*Callback, error) {
	c, err := listen(host, port, path, name, busy, nil)
	if err != nil {
		return nil, err
	}
	c.Redirect = fmt.Sprintf("http://localhost:%d%s", c.listener.Addr().(*net.TCPAddr).Port, path)
	return c, nil
}

// Listen starts the flow's callback server as the package's Listen does, and tells Opened of it, so that an address the user pastes
// reaches this listener. A flow whose browser may come back to a listener opens it here.
func (p *Prompter) Listen(host string, port int, path, name, busy string) (*Callback, error) {
	return p.opened(Listen(host, port, path, name, busy))
}

// ListenOn starts the flow's callback listener at redirect as the package's ListenOn does, and tells Opened of it, so that an address
// the user pastes reaches this listener.
func (p *Prompter) ListenOn(redirect, name, busy, certs string) (*Callback, error) {
	return p.opened(ListenOn(redirect, name, busy, certs))
}

// opened tells Opened of back, a listener the flow just opened, and hands back what opening it returned.
func (p *Prompter) opened(back *Callback, err error) (*Callback, error) {
	if err == nil && p.Opened != nil {
		p.Opened(back)
	}
	return back, err
}

// listen starts the local callback server, optionally over TLS.
func listen(host string, port int, path, name, busy string, secure *tls.Config) (*Callback, error) {
	listener, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, &AuthError{Code: busy, Message: fmt.Sprintf("Cannot listen for sign-in callback on %s:%d because another program "+
			"is using that port. Close it and try again.", host, port), Err: err}
	}
	c := &Callback{listener: listener, answer: make(chan url.Values, 1)}
	c.server = &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != path {
			http.Error(w, "Not found.", http.StatusNotFound)
			return
		}
		query := r.URL.Query()
		// The browser's return answers the flow only while its wait goes on, as a pasted address does (Deliver): one that comes as the
		// wait ends, the request already on its way, is not taken, so taken never says the flow has an answer it did not use. The page
		// says what the flow goes on with, this answer or one taken before: the provider's error, or a code; once the wait ended with
		// none, or the flow was cancelled (settle), it says the sign-in stopped waiting.
		c.mu.Lock()
		c.take(query)
		answered, refused := c.taken, c.refused
		c.mu.Unlock()
		page := "<h1>You are signed in to %s.</h1>You can close this tab and return to icebath."
		switch {
		case !answered:
			page = "<h1>The sign-in to %s is no longer waiting for the browser.</h1>Close this tab and return to icebath for details."
		case refused:
			page = "<h1>Sign-in to %s failed.</h1>Close this tab and return to icebath for details."
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, "<html><body>"+page+"</body></html>", html.EscapeString(name))
	})}
	served := listener
	if secure != nil {
		served = tls.NewListener(listener, secure)
		// Suppress handshake errors from browsers initially rejecting the self-signed certificate.
		c.server.ErrorLog = log.New(io.Discard, "", 0)
	}
	go c.server.Serve(served)
	return c, nil
}

// Wait blocks until the browser redirects back, timeout elapses, or ctx is canceled, and validates state and code.
func (c *Callback) Wait(ctx context.Context, timeout time.Duration, state, provider string) (string, error) {
	defer c.Close()
	timer := time.NewTimer(max(timeout, leastWait))
	defer timer.Stop()
	var query url.Values
	select {
	case <-ctx.Done():
		// A cancelled flow goes on with nothing, not even an answer taken as it was cancelled.
		c.settle(false)
		return "", errors.Join(ErrCancelled, ctx.Err())
	case <-timer.C:
		// An answer taken as the wait ran out is the flow's answer, so the flow goes on with it rather than time out after a paste or the
		// browser's return was told it was taken.
		var ok bool
		if query, ok = c.settle(true); !ok {
			return "", Failed(provider, "callback_timeout", "Sign-in timed out waiting for the browser callback. Try again.", false, nil)
		}
	case query = <-c.answer:
	}
	if failure := query.Get("error"); failure != "" {
		return "", Failed(provider, "authorization_denied", "Provider denied sign-in: "+
			strings.TrimSuffix(strs.Filled(query.Get("error_description"), failure), ".")+".", false, nil)
	}
	if state != "" && subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(state)) != 1 {
		return "", Failed(provider, "state_mismatch", "Browser callback state did not match this sign-in session. Try signing in again.",
			false, nil)
	}
	code := strings.TrimSpace(query.Get("code"))
	if code == "" {
		return "", Failed(provider, "no_code", "Browser callback did not include an authorization code. Try signing in again.", false, nil)
	}
	return code, nil
}

// settle ends the wait for an answer: from now on neither the browser's return nor a pasted address is taken. Whoever takes an answer
// does so under mu while the wait goes on, and puts it on answer before letting go of mu, so once settle holds mu, an answer taken
// before, which the wait has not received, is waiting there. With use, as the wait runs out, settle hands that answer back for the flow
// to go on with. Without, as the flow is cancelled, the answer is dropped and the flow has none: a paste or the browser's return that
// comes afterwards is told the sign-in stopped waiting, never that it has its answer.
func (c *Callback) settle(use bool) (url.Values, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	select {
	case query := <-c.answer:
		if use {
			return query, true
		}
		c.taken = false
	default:
	}
	return nil, false
}

// take makes values the flow's answer while its wait goes on and nothing answered it yet, and reports whether it did. c.mu is held, so
// the answer is on answer before the lock is let go. Nothing is taken once the flow has an answer or its wait ended, so answer holds
// one answer at most and the send never blocks.
func (c *Callback) take(values url.Values) bool {
	if c.closed || c.taken {
		return false
	}
	c.taken, c.refused = true, values.Get("error") != ""
	c.answer <- values
	return true
}

// Close shuts down the callback server. The port is free once it returns: the listener is closed here, since the server closes only a
// listener it has begun serving, which it may not have yet.
func (c *Callback) Close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c.server.Shutdown(ctx)
}

// Tunnel prints SSH port-forwarding instructions for remote sessions before opening the sign-in URL.
func (p *Prompter) Tunnel(redirect string) {
	if !Remote() {
		return
	}
	parsed, err := url.Parse(redirect)
	if err != nil || parsed.Port() == "" {
		return
	}
	host, _ := os.Hostname()
	user := strs.Filled(os.Getenv("USER"), os.Getenv("LOGNAME"), "<user>")
	target := user + "@" + strs.Filled(host, "<this-host>")
	port := parsed.Port()
	p.Say("")
	p.Say("Your browser is on another computer, so forward the callback port over SSH before opening the URL.")
	p.Say("icebath is listening on %s. Run this in a new terminal on your local machine:", redirect)
	p.Say("")
	p.Say("  ssh -N -L %s:127.0.0.1:%s %s", port, port, target)
	p.Say("")
	p.Say("Through a jump host, run this instead:")
	p.Say("  ssh -N -L %s:127.0.0.1:%s -J <jump-user>@<jump-host> %s", port, port, target)
	p.Say("")
	p.Say("Then open the URL in your browser.")
}

// Poll configures an RFC 8628 device-code token polling loop.
type Poll struct {
	Provider string
	Post     func() (*Reply, error)
	Expires  time.Duration
	Interval time.Duration
	// Optional hook to validate the granted token response.
	Granted func(payload map[string]any) error
}

// Run polls the device-code token endpoint until granted, denied, expired, or canceled.
func (p Poll) Run(ctx context.Context) (map[string]any, error) {
	deadline := time.Now().Add(max(p.Expires, time.Second))
	interval := max(p.Interval, time.Second)
	backoff, unavailable := time.Duration(0), 0
	for time.Now().Before(deadline) {
		reply, err := p.Post()
		if err != nil {
			if ctx.Err() != nil {
				return nil, errors.Join(ErrCancelled, ctx.Err())
			}
			return nil, err
		}
		// Some servers return HTTP 200 with an error field in the JSON body while pending.
		if granted, _ := reply.JSON(); reply.Status == http.StatusOK && (Text(granted["error"]) == "" || Text(granted["access_token"]) != "") {
			payload, err := reply.JSON()
			if err != nil {
				return nil, err
			}
			if p.Granted != nil {
				if err := p.Granted(payload); err != nil {
					return nil, err
				}
			}
			return payload, nil
		}
		payload, err := reply.JSON()
		if err != nil {
			status := reply.Status
			if status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500 || status == http.StatusForbidden && reply.Header.Get("x-vercel-mitigated") != "" {
				unavailable = status
				if wait, ok := reply.RetryAfter(); ok {
					backoff = min(max(interval, wait), time.Minute)
				} else {
					backoff = min(max(backoff*2, interval*2, 5*time.Second), time.Minute)
				}
				if err := Sleep(ctx, min(backoff, time.Until(deadline))); err != nil {
					return nil, err
				}
				continue
			}
			return nil, Failed(p.Provider, "device_token_failed", fmt.Sprintf("While waiting for approval, the provider returned an unreadable "+
				"response (HTTP %d). Try again later.", status), false, nil)
		}
		backoff, unavailable = 0, 0
		switch code := Text(payload["error"]); code {
		case "authorization_pending":
			if err := Sleep(ctx, min(interval, time.Until(deadline))); err != nil {
				return nil, err
			}
			continue
		case "slow_down":
			interval = min(interval+5*time.Second, 30*time.Second)
			if asked, ok := config.Whole(payload["interval"]); ok && asked > 0 {
				interval = time.Duration(asked) * time.Second
			}
			if err := Sleep(ctx, interval); err != nil {
				return nil, err
			}
			continue
		case "expired_token":
			return nil, Failed(p.Provider, Expired, "The code expired before you approved the sign-in.", false, nil)
		case "access_denied":
			return nil, Failed(p.Provider, "access_denied", "Sign-in was denied by the provider; nothing was saved.", false, nil)
		default:
			return nil, Failed(p.Provider, "device_token_failed", "Provider rejected sign-in: "+
				strings.TrimSuffix(strs.Filled(Text(payload["error_description"]), code, reply.Text()), ".")+".", false, nil)
		}
	}
	message := "The sign-in was not approved in time."
	if unavailable != 0 {
		message += fmt.Sprintf(" The provider returned HTTP status %d.", unavailable)
	}
	return nil, Failed(p.Provider, Expired, message, false, nil)
}
