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
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Prompter connects a sign-in flow with whoever drives it. The server runs the flow and hands each step to the client that asked: the
// client shows what the flow says, answers its questions, and opens the links it is sent in the user's browser.
type Prompter struct {
	Ctx context.Context
	// Output writer for status lines during sign-in.
	Out io.Writer
	// Prompts for a line of input (masked when secret is true); returns false if canceled.
	Ask func(label string, secret bool) (string, bool)
	// File asks for a file: the answer is the file's whole contents, or a path on the computer the flow runs on. Nil asks with Ask.
	File func(label string) (string, bool)
	// Displays the verification URL and optional device code.
	Show func(link, code string)
	// Open asks for link to be opened in the user's browser now. Nil when nobody can open one, such as for a person in a chat.
	Open func(link string) error
	// Listening is told the loopback address where the flow awaits the browser's return, and an empty address once it stops. A flow
	// calls it when its link may leave that address out. Nil when nobody asks.
	Listening func(redirect string)
	// Opened is told of each callback listener the flow opens through Listen or ListenOn, the listener an address the user pastes
	// goes to: the flow's own, found by what it is and never by the address it listens at, which another sign-in can hold too. Nil
	// when nobody asks.
	Opened func(back *Callback)
	// Remote is true when the user's browser is on another computer than the flow and its return to a loopback address of the flow's
	// computer reaches the flow only when the user pastes it, so the flow gives the steps for that.
	Remote bool
	// Relayed is true when the user's browser is on another computer than the flow and the client catches the browser's return there
	// and hands it to the flow, so a callback listener whose port another program holds on the flow's computer still waits for it.
	Relayed bool
	// Step timeout override; zero uses the flow default.
	Timeout time.Duration
	// Named flow options (such as browser, key, or provider-specific options declared in For).
	Options map[string]string
	// Provider settings the flow starts with.
	Settings map[string]string
	// Environment lookup for proxy, certificate and system variables: the target profile's environment on the server.
	Env httpx.Env
	// Target profile name.
	Profile string
	// Folder of the target profile. A file the user hands over, such as a key file, is kept in its keys folder (KeepFile).
	Folder string
}

// Option returns the trimmed sign-in option value for name.
func (p *Prompter) Option(name string) string {
	return strings.TrimSpace(p.Options[name])
}

// Browsing reports whether the flow can send the user's browser to a link and have it come back to a loopback listener of the flow:
// links reach the browser, and the browser either shares the flow's computer or its client relays the return.
func (p *Prompter) Browsing() bool {
	return p.Open != nil && !p.Remote
}

// Elsewhere reports whether the user is at another computer than the one the flow runs on, whether or not the client relays the
// browser's return. What the flow finds on its own computer, another program's sign-in or a credential file, is then not the user's.
func (p *Prompter) Elsewhere() bool {
	return p.Remote || p.Relayed
}

// AskFile asks for a file with File, or with Ask when nobody asks for files apart. The answer is the file's whole contents, or a path
// on the computer the flow runs on.
func (p *Prompter) AskFile(label string) (string, bool) {
	if p.File != nil {
		return p.File(label)
	}
	return p.Ask(label, false)
}

// Keys is the folder under a profile's folder that holds the files sign-ins keep for its accounts, such as key files the user handed
// over. Removing the account that names such a file deletes it.
const Keys = provider.Keys

// KeepFile keeps contents a user handed over as a file of the target profile's keys folder, readable by this user alone, and returns
// its path. spec names the provider kind the file is for and ext its file type, such as "json".
func (p *Prompter) KeepFile(spec, ext string, contents []byte) (string, error) {
	if strings.TrimSpace(p.Folder) == "" {
		return "", errors.New("This sign-in has no profile folder to keep the file in, so give a path to the file instead.")
	}
	path := filepath.Join(p.Folder, Keys, strings.ToLower(strings.TrimSpace(spec))+"-"+strs.Random(8)+"."+strings.TrimPrefix(ext, "."))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("Could not create the folder for the key file: %s.", strings.TrimSuffix(err.Error(), "."))
	}
	if err := fsx.Write(path, contents, 0o600); err != nil {
		return "", fmt.Errorf("Could not save the key file: %s.", strings.TrimSuffix(err.Error(), "."))
	}
	return path, nil
}

// Kept reports whether path is a file that a sign-in kept in the keys folder of the profile folder dir.
func Kept(dir, path string) bool {
	return provider.KeptKey(dir, path)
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

// SignIn defines an interactive sign-in flow.
type SignIn struct {
	// Provider spec name.
	Spec string
	// Name shown for the method, such as "Subscription account".
	Title string
	// Short description shown with Title.
	About string
	// Flow type the method is chosen by, such as oauth or api-key.
	Type string
	// Name the flow is started by where several flows of one kind share a type. Empty starts it by its type, or its title without one.
	Name string
	Run  func(p *Prompter) (Signed, error)
	// Additional provider specs that authenticate via this OAuth flow with preset options.
	For map[string]map[string]string
	// What the flow's browser variant does, for a flow that signs in with a device code unless its "browser" option is "true".
	Browser string
	// True when the flow needs a person to answer it.
	Attended bool
	// True if signing in with an identity invalidates existing sessions for that identity.
	Exclusive bool
	// Instructions shown when a provider signs in externally rather than via OAuth.
	Elsewhere string
	// Env vars shared with other programs, each with what to say about it.
	Shared map[string]string
	// Local is true when the flow signs in with what the computer it runs on has: another program's sign-in, a program it runs there,
	// or credential files it finds there.
	Local bool
	// Loopback is true when the flow may end with the browser coming back to a loopback listener of the flow.
	Loopback bool
	// File is true when the flow asks for a file, such as a key file, with AskFile.
	File bool
	// Key is true when the flow asks for a key the user types rather than signing in. The server checks such a key with the provider
	// before it keeps it, and lists the flow among the ways that connect an account with a key.
	Key bool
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

// Standard sign-in type names: a browser sign-in, an API key the user pastes, and an environment variable that holds the key.
const (
	OAuth  = "oauth"
	APIKey = "api-key"
	KeyEnv = "key-env"
)

// remote lists environment variables indicating an SSH or remote workspace without a local browser.
var remote = []string{"SSH_CLIENT", "SSH_TTY", "CLOUD_SHELL", "CODESPACES", "CODESPACE_NAME", "GITPOD_WORKSPACE_ID", "REPL_ID", "STACKBLITZ"}

// Remote reports whether this process runs in a remote session with no browser of its own, such as one reached over SSH. A program
// decides with it whether the user's browser is on its own computer.
func Remote() bool {
	for _, name := range remote {
		if os.Getenv(name) != "" {
			return true
		}
	}
	return false
}

// Instructions shows the verification URL and optional code, then asks for the link to be opened in the user's browser.
func (p *Prompter) Instructions(link, code string) {
	if p.Show != nil {
		p.Show(link, code)
	}
	p.OpenBrowser(link)
}

// OpenBrowser asks for link to be opened in the user's browser when someone can open it there, and says so.
func (p *Prompter) OpenBrowser(link string) {
	if p.Open == nil {
		return
	}
	if err := p.Open(link); err != nil {
		p.Say("Open the link in your browser.")
		return
	}
	p.Say("Sent the link to open in your browser.")
}

// Callback runs a temporary local HTTP server to receive OAuth redirect responses. The callback of a flow whose client relays the
// browser's return has no listener of its own, and takes that return only through Returned.
type Callback struct {
	// Redirect URI registered with the OAuth provider.
	Redirect string
	// name is who the sign-in is for, as the pages the browser is answered with say it, and path the path the browser comes back to.
	name, path string
	listener   net.Listener
	server     *http.Server
	answer     chan url.Values
	// mu guards the fields below. An answer is taken under mu (take), and put on answer before mu is let go.
	mu sync.Mutex
	// closed is set by the end of the wait (settle) and by Close, so that neither a pasted address nor the browser's return that comes
	// afterwards is taken for nobody.
	closed bool
	// taken is set once the browser's return or a pasted address answered the flow, so a later paste is told the flow has its answer,
	// and cleared when a cancelled flow drops the answer it had not received (settle). refused says that answer carries the provider's
	// error, so a browser that comes back afterwards is shown the sign-in failed, whatever it carries itself.
	taken, refused bool
	// state is the state the browser's return carries when it belongs to this flow, as the link that sends the browser here gives it
	// (Expect), and empty while nothing gave one. A return or a pasted address that carries another state, or none, is never taken.
	state string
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
// reaches this listener. A flow whose browser may come back to a listener opens it here. While the client relays the browser's return,
// the browser runs on another computer and comes back through the client, so the callback holds no port of this computer, where the
// browser can never reach it, and waits only for the relayed return: at the port the flow asks for, or at a port free on this computer
// now for a flow that asks for any port. A client that relays from this very computer can then listen at that port itself.
func (p *Prompter) Listen(host string, port int, path, name, busy string) (*Callback, error) {
	if !p.Relayed {
		back, err := Listen(host, port, path, name, busy)
		return p.opened(back, err)
	}
	if port == 0 {
		free, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			return p.opened(nil, &AuthError{Code: busy, Message: fmt.Sprintf("Cannot find a free port on %s for the sign-in callback. "+
				"Try again.", host), Err: err})
		}
		port = free.Addr().(*net.TCPAddr).Port
		free.Close()
	}
	return p.opened(detached(fmt.Sprintf("http://localhost:%d%s", port, path), path, name), nil)
}

// ListenOn starts the flow's callback listener at redirect as the package's ListenOn does, and tells Opened of it, so that an address
// the user pastes reaches this listener. While the client relays the browser's return, the callback holds no port of this computer and
// waits at redirect only for the relayed return, as for Listen.
func (p *Prompter) ListenOn(redirect, name, busy, certs string) (*Callback, error) {
	if !p.Relayed {
		back, err := ListenOn(redirect, name, busy, certs)
		return p.opened(back, err)
	}
	_, _, _, path, err := aimed(redirect)
	if err != nil {
		return p.opened(nil, err)
	}
	return p.opened(detached(strings.TrimSpace(redirect), path, name), nil)
}

// opened tells Opened of back, a listener the flow just opened, and hands back what opening it returned.
func (p *Prompter) opened(back *Callback, err error) (*Callback, error) {
	if err == nil && p.Opened != nil {
		p.Opened(back)
	}
	return back, err
}

// detached returns a callback with no listener of its own, for a flow whose client relays the browser's return to redirect.
func detached(redirect, path, name string) *Callback {
	return &Callback{Redirect: redirect, name: name, path: path, answer: make(chan url.Values, 1)}
}

// listen starts the local callback server, optionally over TLS.
func listen(host string, port int, path, name, busy string, secure *tls.Config) (*Callback, error) {
	listener, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, &AuthError{Code: busy, Message: fmt.Sprintf("Cannot listen for sign-in callback on %s:%d because another program "+
			"is using that port. Close it and try again.", host, port), Err: err}
	}
	c := &Callback{name: name, path: path, listener: listener, answer: make(chan url.Values, 1)}
	c.server = &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != path {
			http.Error(w, "Not found.", http.StatusNotFound)
			return
		}
		page, _ := c.Returned(r.URL.Query())
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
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

// Returned takes query as the browser's return to the callback, whether it reached the listener or a client relayed it, and gives the
// page the browser is answered with and whether this return became the flow's answer. The return answers the flow only while its wait
// goes on, as a pasted address does (Deliver): one that comes as the wait ends, the request already on its way, is not taken, so taken
// never says the flow has an answer it did not use. The page says what the flow goes on with, this answer or one taken before: the
// provider's error, or a code. Once the wait ended with none, or the flow was cancelled (settle), it says the sign-in stopped waiting.
// A return that carries another state than the one the flow's link gave (Expect), or none, belongs to another sign-in: it is answered
// with the page that says so (Stray) before anything else and never taken, and the flow goes on waiting for its own.
func (c *Callback) Returned(query url.Values) (string, bool) {
	c.mu.Lock()
	if c.stray(query) {
		c.mu.Unlock()
		return Stray(c.name), false
	}
	took := c.take(query)
	answered, refused := c.taken, c.refused
	c.mu.Unlock()
	return Page(c.name, answered, refused), took
}

// Path returns the path the browser comes back to at the end of the sign-in.
func (c *Callback) Path() string {
	return c.path
}

// Page returns the page a browser coming back from a sign-in to name is answered with: signed in once the flow has its answer, failed
// when that answer carries the provider's error, and no longer waiting when the flow has none. An empty name stands for a sign-in that
// is gone.
func Page(name string, answered, refused bool) string {
	name = html.EscapeString(strings.TrimSpace(name))
	page := "<h1>You are signed in to " + name + ".</h1>You can close this tab and return to icebath."
	switch {
	case name == "":
		page = "<h1>This sign-in is no longer waiting for the browser.</h1>Close this tab and return to icebath for details."
	case !answered:
		page = "<h1>The sign-in to " + name + " is no longer waiting for the browser.</h1>Close this tab and return to icebath for details."
	case refused:
		page = "<h1>Sign-in to " + name + " failed.</h1>Close this tab and return to icebath for details."
	}
	return "<html><body>" + page + "</body></html>"
}

// Stray returns the page a browser coming back from a sign-in to name is answered with when it carries the state of another sign-in, or
// none.
func Stray(name string) string {
	name = html.EscapeString(strings.TrimSpace(name))
	return "<html><body><h1>This browser return belongs to another sign-in to " + name + ", so it was not used.</h1>Close this tab " +
		"and return to icebath for details.</body></html>"
}

// Expect makes state the state the browser's return must carry to answer the flow, as the link that sends the browser here gives it.
// A return or a pasted address that carries another state, or none, belongs to another sign-in: it is answered as such and not taken,
// so the return of this sign-in still answers it. An empty state leaves the expectation as it is.
func (c *Callback) Expect(state string) {
	state = strings.TrimSpace(state)
	if state == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state = state
}

// stray reports whether values, a return of the browser or a pasted address, carries another state than the one the flow expects, or
// none. c.mu is held.
func (c *Callback) stray(values url.Values) bool {
	return c.state != "" && !SameState(values.Get("state"), c.state)
}

// SameState reports whether got, the state a browser's return or a pasted address carries, is want, the state of the sign-in's own link,
// compared in constant time. An empty want matches nothing, so a flow that checks the state always has one. A flow that reads a return
// itself checks it with SameState before it uses anything else the return carries.
func SameState(got, want string) bool {
	want = strings.TrimSpace(want)
	return want != "" && subtle.ConstantTimeCompare([]byte(strings.TrimSpace(got)), []byte(want)) == 1
}

// Wait blocks until the browser redirects back, timeout elapses, or ctx is canceled, and validates state and code. A return or a pasted
// address that carries another state than state, or none, is refused as another sign-in's from now on (Expect) and leaves the wait
// going for this sign-in's own.
func (c *Callback) Wait(ctx context.Context, timeout time.Duration, state, provider string) (string, error) {
	defer c.Close()
	c.Expect(state)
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
	if c.closed || c.taken || c.stray(values) {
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
	if c.listener == nil {
		return
	}
	c.listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c.server.Shutdown(ctx)
}

// Tunnel says how the browser's return to redirect reaches the flow when the user's browser is on another computer and nothing relays
// that return: paste the address the browser ends on, or forward the port over SSH before opening the link.
func (p *Prompter) Tunnel(redirect string) {
	if !p.Remote {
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
	p.Say("Your browser is on another computer, so its return to %s does not reach icebath by itself.", redirect)
	p.Say("Paste the address the browser ends on, even if that page does not load. Or forward the port over SSH from your computer " +
		"before you open the link:")
	p.Say("  ssh -N -L %s:127.0.0.1:%s %s", port, port, target)
	p.Say("Through a jump host:")
	p.Say("  ssh -N -L %s:127.0.0.1:%s -J <jump-user>@<jump-host> %s", port, port, target)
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
