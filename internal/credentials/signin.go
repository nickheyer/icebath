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

// Talks to the user for a sign-in that runs in the front end: on the app's sign-in page, or at a command's terminal
type Prompter struct {
	Ctx context.Context
	// Takes each line the sign-in prints while it runs
	Out io.Writer
	// Asks for a line of text, masked when secret. false once the user gave up
	Ask func(label string, secret bool) (string, bool)
	// Shows the address to open and the code to type there, the code empty when there is none
	Show func(link, code string)
	// Opens an address in this computer's browser
	Open func(link string) error
	// Whether the sign-in may open the browser without being asked
	Browser bool
	// How long one step may wait. Zero leaves each step to the flow's own limit
	Timeout time.Duration
	// Named options for the sign-in: browser to pick its browser flow, key for a key or key file given with the command, and those For
	// declares for the kind it signs in
	Options map[string]string
	// The sign-in runs at a command's terminal rather than on the app's sign-in page, so it may say what only a terminal does, such as
	// how ctrl+c stops it
	Terminal bool
	// Settings below the account's provider, by their names there. The front end reads them before the sign-in starts
	Settings map[string]string
	// Looks up variables on the computer where the sign-in runs, in the environment the front end gives it: its requests' proxy and
	// authorities come from them, and anything else the sign-in reads on that computer. The profile's own values come in Settings
	Env httpx.Env
	// The account's profile, by the front end's name for it. Empty means the window's own profile
	Profile string
}

// Option returns the sign-in option with the name, trimmed.
func (p *Prompter) Option(name string) string {
	return strings.TrimSpace(p.Options[name])
}

// Wait returns the timeout the sign-in was given, otherwise the fallback the flow passes.
func (p *Prompter) Wait(fallback time.Duration) time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return fallback
}

// Says one line
func (p *Prompter) Say(format string, args ...any) {
	fmt.Fprintf(p.Out, format+"\n", args...)
}

// Result of a sign-in: the fields to keep in the account, by their names below it, and the identity it signed in as
type Signed struct {
	Fields map[string]any
	// An email or a user name, which gives a new account its name when the user gave it none
	Identity string
}

// Way to sign in an account at a kind, run in the front end: the terminal app's connectors and the auth add command offer it. A plugin
// describes its sign-in through these fields, and the core commands read only the fields
type SignIn struct {
	// Kind of provider it signs in, by the name of its spec
	Spec string
	// Shown as the way to connect, such as "Subscription account"
	Title string
	// Name auth add --type takes it by: oauth for a sign-in, api-key for a key given some other way
	Type string
	Run  func(p *Prompter) (Signed, error)
	// Other kinds that sign in their accounts through this OAuth sign-in, each with the options it runs with for that kind. auth add asked
	// to sign in at one of them runs this sign-in and keeps the account at a provider with Spec as its kind
	For map[string]map[string]string
	// Help for the browser flow this sign-in offers beside its device code, which auth add --browser picks. Empty when it offers one flow
	// alone
	Browser string
	// auth add with no --type picks this sign-in only at a terminal someone types in, and takes an API key from a script
	Attended bool
	// A new sign-in to an identity ends the older session at the vendor, so auth add warns when another account at the provider signs in
	// as that identity
	Exclusive bool
	// Tells how an account at the kind signs in outside icebath, which auth add says when asked for an OAuth sign-in the kind lacks
	Elsewhere string
	// Variables a credential may come from that other programs also read, each with the words auth list adds to that credential's state
	Shared map[string]string
}

// Names auth add --type takes the two common ways to sign in by
const (
	OAuth  = "oauth"
	APIKey = "api-key"
)

// Variables that mark a session where the browser runs on another machine, so a sign-in can't open one nor be reached by its redirect
var remote = []string{"SSH_CLIENT", "SSH_TTY", "CLOUD_SHELL", "CODESPACES", "CODESPACE_NAME", "GITPOD_WORKSPACE_ID", "REPL_ID", "STACKBLITZ"}

// Whether this runs where the user's browser is not
func Remote() bool {
	for _, name := range remote {
		if os.Getenv(name) != "" {
			return true
		}
	}
	return false
}

// Says what the sign in waits for, and at a terminal how to stop it
func (p *Prompter) Pending(text string) {
	if p.Terminal {
		text += " Press ctrl+c to stop."
	}
	p.Say("%s", text)
}

// Tells the user where to go and what code to type there: through Show on a page that shows them itself, otherwise in lines. Then opens the
// address when the sign-in is allowed to
func (p *Prompter) Instructions(link, code string) {
	if p.Show != nil {
		p.Show(link, code)
	} else {
		p.Say("")
		p.Say("To continue:")
		p.Say("  1. Open this address in your browser: %s", link)
		if code != "" {
			p.Say("  2. When the page asks for a code, type: %s", code)
		}
	}
	p.OpenBrowser(link, "  The address is open in your browser.", "  Your browser could not be opened, so open the address yourself.")
}

// Opens the address in this computer's browser when the sign in may and one is here, saying how that went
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

// Local server that takes the answer a browser sign-in sends back
type Callback struct {
	// Address where the provider sends the browser back
	Redirect string
	listener net.Listener
	server   *http.Server
	once     sync.Once
	answer   chan url.Values
}

// Listens on the loopback port for the redirect to the path, refusing when the port is taken with the code given. Port 0 takes any
func Listen(host string, port int, path, name, busy string) (*Callback, error) {
	c, err := listen(host, port, path, name, busy, nil)
	if err != nil {
		return nil, err
	}
	c.Redirect = fmt.Sprintf("http://localhost:%d%s", c.listener.Addr().(*net.TCPAddr).Port, path)
	return c, nil
}

// Local server on the loopback port that takes the redirect to the path, over TLS when secure is set, refusing when the port is taken with
// the code given
func listen(host string, port int, path, name, busy string, secure *tls.Config) (*Callback, error) {
	listener, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, &AuthError{Code: busy, Message: fmt.Sprintf("icebath could not wait for the sign-in's answer on %s:%d, because another program "+
			"may be using that port. Close it, then try again.", host, port), Err: err}
	}
	c := &Callback{listener: listener, answer: make(chan url.Values, 1)}
	c.server = &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != path {
			http.Error(w, "Not found.", http.StatusNotFound)
			return
		}
		query := r.URL.Query()
		page := "<h1>You are signed in to %s.</h1>You can close this tab and go back to icebath."
		if query.Get("error") != "" {
			page = "<h1>The sign-in to %s did not finish.</h1>Close this tab and go back to icebath to see why."
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, "<html><body>"+page+"</body></html>", html.EscapeString(name))
		c.once.Do(func() { c.answer <- query })
	})}
	served := listener
	if secure != nil {
		served = tls.NewListener(listener, secure)
		// A browser that at first refuses this computer's certificate ends its handshake, and that failure is not worth a log line
		c.server.ErrorLog = log.New(io.Discard, "", 0)
	}
	go c.server.Serve(served)
	return c, nil
}

// Waits for the browser to come back, at most the timeout, and stops listening. The answer's code once its state is the one sent, for a
// sign-in that sent one
func (c *Callback) Wait(ctx context.Context, timeout time.Duration, state, provider string) (string, error) {
	defer c.Close()
	timer := time.NewTimer(max(timeout, 5*time.Second))
	defer timer.Stop()
	var query url.Values
	select {
	case <-ctx.Done():
		return "", errors.Join(ErrCancelled, ctx.Err())
	case <-timer.C:
		return "", Failed(provider, "callback_timeout", "The browser did not come back in time, so the sign-in stopped. Start it again.", false, nil)
	case query = <-c.answer:
	}
	if failure := query.Get("error"); failure != "" {
		return "", Failed(provider, "authorization_denied", "The provider refused the sign-in. It said: "+
			strings.TrimSuffix(strs.Filled(query.Get("error_description"), failure), ".")+".", false, nil)
	}
	if state != "" && subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(state)) != 1 {
		return "", Failed(provider, "state_mismatch", "The browser's answer did not come from this sign-in, so it was refused. Start the sign-in again.",
			false, nil)
	}
	code := strings.TrimSpace(query.Get("code"))
	if code == "" {
		return "", Failed(provider, "no_code", "The browser's response did not include a code. Start the sign-in again.", false, nil)
	}
	return code, nil
}

// Stops listening
func (c *Callback) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c.server.Shutdown(ctx)
}

// Tells a person on a remote session how to tunnel the redirect to this machine before opening the address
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
	p.Say("Your browser is on another computer, so it needs a tunnel to send the sign-in's answer back to this one.")
	p.Say("icebath waits for the answer at %s. Before you open the address, run this in a new terminal on the computer your browser is on:", redirect)
	p.Say("")
	p.Say("  ssh -N -L %s:127.0.0.1:%s %s", port, port, target)
	p.Say("")
	p.Say("Through a jump host, run this instead:")
	p.Say("  ssh -N -L %s:127.0.0.1:%s -J <jump-user>@<jump-host> %s", port, port, target)
	p.Say("")
	p.Say("Then open the address in that browser.")
}

// One RFC 8628 token poll: what to post, how long the code lives and how often to ask
type Poll struct {
	Provider string
	Post     func() (*Reply, error)
	Expires  time.Duration
	Interval time.Duration
	// Checks the answer that granted the sign in
	Granted func(payload map[string]any) error
}

// Run polls for a device code's token: pending and slow_down set its pace, a throttling edge is waited out, and any other error ends it.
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
		// Some servers answer a pending code with 200 and the error in the body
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
			return nil, Failed(p.Provider, "device_token_failed", fmt.Sprintf("While waiting for your approval, the provider gave an answer icebath "+
				"could not read, with HTTP status %d. Try again later.", status), false, nil)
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
			return nil, Failed(p.Provider, "access_denied", "The sign-in was turned down at the provider, so nothing was saved.", false, nil)
		default:
			return nil, Failed(p.Provider, "device_token_failed", "The provider ended the sign-in. It said: "+
				strings.TrimSuffix(strs.Filled(Text(payload["error_description"]), code, reply.Text()), ".")+".", false, nil)
		}
	}
	message := "The sign-in was not approved in time."
	if unavailable != 0 {
		message += fmt.Sprintf(" The provider was answering with HTTP status %d.", unavailable)
	}
	return nil, Failed(p.Provider, Expired, message, false, nil)
}
