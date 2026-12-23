package icebath

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/pkg/browser"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
)

// The client action that opens a link, and the client feature a window declares to be asked for it (ClientOptions.Features). A slash
// command that runs on the server asks for the action in its answer (OpenAction).
const (
	// ActionOpen is the client action that opens the link in its argument in a browser on the client's computer, such as the page that
	// signs the user in to a service.
	ActionOpen = "open"
	// FeatureOpen is the client feature that says a window performs ActionOpen. A window that does not declare it gets the link only in
	// the command's text.
	FeatureOpen = "action.open"
)

// The bounds of what a sign-in does on this computer, which SignInOptions sets otherwise.
const (
	// SignInListenWait is the longest this client listens at a loopback address for the browser's return. It is longer than every wait a
	// sign-in sets itself, so the sign-in ends first.
	SignInListenWait = 15 * time.Minute
	// SignInCancelWait is how long a sign-in whose context ended waits for the server to say it cancelled the sign-in.
	SignInCancelWait = 10 * time.Second
	// SignInFileMost is the largest file, in bytes, a sign-in reads for a question that asks for a file.
	SignInFileMost = 1 << 20
)

const (
	// signInHeaderWait bounds how long the listener of a sign-in waits for the headers of a request, as the listener of a sign-in on the
	// server does.
	signInHeaderWait = 10 * time.Second
	// signInCloseWait bounds how long a listener that stops waits for the requests it is answering.
	signInCloseWait = time.Second
)

var (
	// ErrUnsafeLink is why a link a server sent was not opened: it is not an absolute http or https address.
	ErrUnsafeLink = errors.New("The link is not an http or https address, so it was not opened.")
	// ErrSignInCut is why a sign-in ended when the server closed it before its last step. The sign-in may have saved its account all the
	// same, which the provider's accounts show.
	ErrSignInCut = errors.New("The server closed the sign-in before it said how the sign-in ended. Look at the provider's accounts, " +
		"and sign in again if the account is missing.")
	// errUnasked is why a sign-in ended that asked a question this program gives the user no way to answer.
	errUnasked = errors.New("The sign-in asks a question, and this program gives you no way to answer it.")
)

// SignInBrowser says where the user's web browser runs during a sign-in, which decides what this client does on its own computer.
type SignInBrowser int

const (
	// BrowserFound is found from this process and the server the client reaches: BrowserAway while this process runs in a remote session
	// with no browser of its own, such as one reached over SSH, BrowserOnClient while the server runs on another computer, and
	// BrowserOnServer otherwise.
	BrowserFound SignInBrowser = iota
	// BrowserOnServer is a browser on the server's computer, where this client runs too: links open here, and the browser comes back to
	// the server directly.
	BrowserOnServer
	// BrowserOnClient is a browser on this client's computer, which is another computer than the server's: links open here, and this
	// client catches the browser's return and passes it to the server.
	BrowserOnClient
	// BrowserAway is a browser on another computer than this client's and the server's: links are shown for the user to open there, and
	// the user pastes the address the browser ended on, or answers with the code the sign-in asks for.
	BrowserAway
)

// SignInOptions say what a sign-in signs in to, where the user's browser runs, and how the program takes part. Every callback is for
// something the user sees or decides. Say, Show and Progress are called one at a time, in the order things happen, and return quickly.
// Ask, File, Paste and Catch wait for the user or the program, may be called while another of them waits, and must return once their
// ctx ends, which happens when the sign-in no longer needs what they wait for.
type SignInOptions struct {
	// Profile is the profile that keeps the account, the window's profile when empty
	Profile string
	// Provider is the configured provider that gets the account. Empty signs in to Spec, and the server adds a provider of that kind
	Provider string
	// Spec is the provider kind, empty for the kind of Provider. It differs from that kind only for a way that saves its account to a
	// provider of another kind (SignInMethod.through)
	Spec string
	// Method is the way to sign in, by the name, type or title ProviderService.SignInMethods lists it with. Empty takes the kind's
	// browser sign-in, or its first way
	Method string
	// Account is an account of Provider to sign in again. Empty saves a new account, or signs in again the one the signed-in identity
	// has
	Account string
	// Title is the title of a new account, empty for the identity it signs in as. SignInMethod.needs_name says when one is needed
	Title string
	// Settings are provider settings and options of the way by name, such as base_url for a provider the sign-in adds
	Settings map[string]string
	// Browser says where the user's web browser runs
	Browser SignInBrowser
	// Wait is how long each wait of the sign-in on the server lasts, such as its wait for the browser or for a code. Zero keeps the waits
	// the sign-in sets itself
	Wait time.Duration
	// ListenWait is the longest this client listens at a loopback address for the browser's return. Zero takes SignInListenWait, or
	// Wait when that is longer
	ListenWait time.Duration
	// CancelWait is how long a sign-in whose ctx ended waits for the server to say it cancelled the sign-in. Zero takes SignInCancelWait
	CancelWait time.Duration
	// Certificates is a folder that keeps the certificate this client answers a browser with over https, so a browser told to trust it
	// once trusts it again. Empty makes a new certificate for each sign-in and keeps it in memory
	Certificates string
	// Say shows a line the sign-in says. Nil shows none
	Say func(line string)
	// Show shows a link for the user to open and the code to enter there, either of which may be empty. It is called again whenever
	// either changes. Nil shows none
	Show func(link, code string)
	// Open opens link in the user's browser in place of this computer's browser, such as to show the link instead, or to open it in a
	// view of the program's own. It is called once for each link the sign-in asks to open, and only with an http or https link as the
	// server sent it. An error says the link did not open, and it stays shown. Nil opens it in this computer's browser (pkg/browser)
	Open func(ctx context.Context, link string) error
	// Ask asks the user a question and returns the answer. A question that asks for a file comes here when File is nil or picks no
	// file, and its answer is the file's contents or a path on the server's computer. An error ends the sign-in: it is cancelled on the
	// server, and SignIn returns that error
	Ask func(ctx context.Context, question SignInQuestion) (string, error)
	// File lets the user pick a file on this computer for a question that asks for one and returns its path. The sign-in reads it, up
	// to SignInFileMost bytes, and sends its contents, which are never shown. An empty path leaves the question to Ask. An error ends
	// the sign-in, as for Ask
	File func(ctx context.Context, question SignInQuestion) (string, error)
	// Paste asks the user for the address the browser ended on after a browser sign-in whose return this client does not catch, even
	// when that address did not load, and returns it. It is asked again, with the reason, while the sign-in refuses what was pasted, and
	// an empty answer stops it. An error ends the sign-in, as for Ask. Nil offers no paste
	Paste func(ctx context.Context, paste SignInPaste) (string, error)
	// Catch catches the browser's return at redirect itself, in place of the listener this client opens there, such as in a browser view
	// of the program's own that sees the browser go to that address. It passes each return to relay, which says what to answer the
	// browser with, and returns once ctx ends. An error says it cannot catch the return, and the user pastes the address instead. Nil
	// listens at redirect on this computer
	Catch func(ctx context.Context, redirect string, relay func(ctx context.Context, returned string) (SignInReturn, error)) error
	// Progress tells what this client does on its own computer for the sign-in. Nil tells nothing
	Progress func(progress SignInProgress)
}

// SignInQuestion is a question a sign-in asks the user.
type SignInQuestion struct {
	// Text is the question, a line to show
	Text string
	// Secret says the answer is secret, such as a key or a password, so it is masked and never shown
	Secret bool
	// File says the question asks for a file: a file the user picks, or the contents of one, or a path on the server's computer
	File bool
}

// SignInPaste asks for the address the user's browser ended on, which a sign-in takes when the browser's return does not reach it.
type SignInPaste struct {
	// Redirect is the loopback address the browser comes back to at the end of the sign-in
	Redirect string
	// Needed says the browser's return cannot reach the sign-in directly, so pasting the address is how it finishes. When it is not set,
	// the user's browser shares the server's computer, and the paste is offered in case that address does not load all the same
	Needed bool
	// Refused says why the sign-in did not take the address pasted last, and is empty the first time
	Refused string
}

// SignInReturn is how a sign-in took one return of the browser, for the program that caught it itself (SignInOptions.Catch).
type SignInReturn struct {
	// Page is the HTML page to answer the browser with
	Page string
	// Accepted says the sign-in took this return as its answer
	Accepted bool
}

// SignInStage says what a SignInProgress reports.
type SignInStage string

// What this client does on its own computer for a sign-in.
const (
	// SignInStarted says the server started the sign-in. Flow is its ID, which AnswerSignIn and CancelSignIn take.
	SignInStarted SignInStage = "started"
	// SignInOpened says Link opened in the user's browser.
	SignInOpened SignInStage = "opened"
	// SignInOpenFailed says Link did not open, and Err says why. The link stays shown for the user to open.
	SignInOpenFailed SignInStage = "open_failed"
	// SignInListening says this client listens at Redirect for the browser's return.
	SignInListening SignInStage = "listening"
	// SignInListenFailed says this client cannot catch the browser's return at Redirect, and Err says why. The user pastes the address the
	// browser ended on instead.
	SignInListenFailed SignInStage = "listen_failed"
	// SignInListenEnded says this client stopped listening at Redirect once it listened ListenWait. The user pastes the address the
	// browser ended on instead.
	SignInListenEnded SignInStage = "listen_ended"
	// SignInReturned says the browser came back to Redirect and this client passed its return to the sign-in. Accepted says whether the
	// sign-in took it, and Err says why it could not be passed on.
	SignInReturned SignInStage = "returned"
	// SignInPasted says the sign-in took the address the user pasted.
	SignInPasted SignInStage = "pasted"
)

// SignInProgress is one thing this client does on its own computer for a sign-in.
type SignInProgress struct {
	// Stage says what it is
	Stage SignInStage
	// Flow is the ID of the sign-in on the server, on SignInStarted
	Flow string
	// Link is the link the sign-in asked to open, on SignInOpened and SignInOpenFailed
	Link string
	// Redirect is the loopback address the browser comes back to, on the stages of listening, returning and pasting
	Redirect string
	// Accepted says the sign-in took the browser's return, on SignInReturned
	Accepted bool
	// Err says why something failed
	Err error
}

// SignedIn is the account a sign-in saved.
type SignedIn struct {
	// Provider is the provider the account was saved to, with the account in it
	Provider *providerv1.Provider
	// Account is the account the sign-in saved
	Account *providerv1.Account
	// Identity is the identity the sign-in signed in as, such as an email address, and empty when it learned none
	Identity string
	// Added says the sign-in added Provider, which was not configured before
	Added bool
	// Again says Account existed before and was signed in again
	Again bool
}

// SignInError is a sign-in that ended without saving an account, as the server tells it.
type SignInError struct {
	// Failure says why the sign-in saved no account
	Failure providerv1.SignInFailure
	// Reason is the reason in one sentence
	Reason string
	// Advice is what to tell the user about it and what to do next, one line each
	Advice []string
	// cause is why this client stopped the sign-in, nil when the sign-in ended on its own
	cause error
}

// Error returns what to tell the user: the advice the server gave, or its reason when it gave no advice.
func (e *SignInError) Error() string {
	switch {
	case len(e.Advice) > 0:
		return strings.Join(e.Advice, " ")
	case e.Reason != "":
		return e.Reason
	}
	return "The sign-in ended without saving an account."
}

// Unwrap returns why this client stopped the sign-in, such as the cause of its context, and nil when the sign-in ended on its own.
func (e *SignInError) Unwrap() error {
	return e.cause
}

// SignIn signs the user in to a provider and returns the account the sign-in saved. The sign-in runs on the server
// (ProviderService.StartSignIn), which says what to show and what to ask, and SignIn does the steps that need the user's own computer
// when the server asks for them, with the callbacks of opts for whatever the user sees or decides: it opens the links the server asks
// to open, catches the browser's return at a loopback address of this computer and passes it to the server, reads the file the user
// picks for a question that asks for one, and offers the paste of the address the browser ended on when its return reaches nothing.
// It does nothing on this computer the server does not ask for, and nothing the server does itself.
//
// A sign-in that ended without an account returns *SignInError, with the server's reason and what to tell the user. When ctx ends,
// SignIn cancels the sign-in on the server, waits up to CancelWait for the server to say so, and returns ctx's cause, inside a
// *SignInError once the server said it. A sign-in that had its credential already saves its account all the same, and SignIn then
// returns that account. A sign-in lives on one server: when a client made with Connect moves to another server, it ends with the
// stream's error (ErrMoved), and the program starts it again. When SignIn returns, nothing it started runs or listens any more.
func (c *Client) SignIn(ctx context.Context, opts SignInOptions) (*SignedIn, error) {
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	where := opts.Browser
	if where == BrowserFound {
		where = c.browserOf(ctx)
	}
	s := &signing{service: providerv1connect.NewProviderServiceClient(c.conn), opts: opts, browser: where,
		profile: cmp.Or(opts.Profile, c.Profile(), c.Reach().Profile), failed: make(chan error, 1)}
	s.life, s.stop = context.WithCancel(context.WithoutCancel(ctx))
	request := &providerv1.StartSignInRequest{Profile: s.profile, Provider: opts.Provider, Spec: opts.Spec, Method: opts.Method,
		Settings: maps.Clone(opts.Settings), Account: opts.Account, Title: opts.Title, TimeoutSeconds: max(opts.Wait, 0).Seconds()}
	switch where {
	case BrowserOnServer:
		request.Here, request.Relay = true, true
	case BrowserOnClient:
		request.Remote, request.Relay = true, true
	default:
		// A browser this client cannot place gets what a browser away gets, which does nothing on this computer.
		s.browser, request.Remote = BrowserAway, true
	}
	return s.run(ctx, request)
}

// browserOf finds where the user's browser runs for a sign-in that leaves it to the client (BrowserFound).
func (c *Client) browserOf(ctx context.Context) SignInBrowser {
	switch {
	case credentials.Remote():
		return BrowserAway
	case c.BrowserElsewhere(ctx):
		return BrowserOnClient
	}
	return BrowserOnServer
}

// OpenAction does what the answer of a slash command that ran on the server asks of this client, when its action is ActionOpen
// (AgentService.CommandResponse.ui_action, SendResponse.ui_action): it opens the link in the action, as the server sent it, with open,
// or in this computer's browser (pkg/browser) when open is nil. It reports whether the action was ActionOpen, and opens only an
// absolute http or https link: it refuses any other with ErrUnsafeLink. A server asks ActionOpen only of a window that declared
// FeatureOpen, and the command's text has the link either way.
func OpenAction(ctx context.Context, action *slashv1.UiAction, open func(ctx context.Context, link string) error) (bool, error) {
	if action.GetKind() != slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION || action.GetTarget() != ActionOpen {
		return false, nil
	}
	return true, openLink(ctx, action.GetArgument(), open)
}

// openLink opens link, an absolute http or https link as the server sent it, with open, or in this computer's browser when open is nil.
// It refuses any other link with ErrUnsafeLink.
func openLink(ctx context.Context, link string, open func(ctx context.Context, link string) error) error {
	if !browser.Openable(link) {
		return ErrUnsafeLink
	}
	if open == nil {
		open = browser.Open
	}
	return open(ctx, link)
}

// signing is one sign-in a client drives: the flow on the server, and what the client runs for it on its own computer.
type signing struct {
	service providerv1connect.ProviderServiceClient
	opts    SignInOptions
	browser SignInBrowser
	profile string
	// life lasts until SignIn returns. The stream, the answers, the callbacks and the listener run under it, so a sign-in whose ctx ended
	// is still cancelled on the server
	life context.Context
	stop context.CancelFunc
	work sync.WaitGroup
	// failed takes the first error of an answer, a paste or a callback, which ends the sign-in
	failed chan error

	// told is locked while Say, Show or Progress runs, so they run one at a time, and over is set once the sign-in ends, after which
	// none runs. link and code are what Show showed last
	told       sync.Mutex
	over       bool
	link, code string

	// mu guards the fields below
	mu sync.Mutex
	// ending is set once the sign-in ends, after which no work starts
	ending bool
	// flow is the ID the first step carries
	flow string
	// redirect is the loopback address the sign-in waits at for the browser now, and leaving stops what this client runs for it: the
	// listener, the program's catch and the paste offered
	redirect string
	leaving  []func()
	// question withdraws the question that is open, nil while none is
	question context.CancelFunc
}

// signInRead is one read of a sign-in's stream: a step, or the error that ended the stream.
type signInRead struct {
	step *providerv1.SignInStep
	err  error
}

// run starts the sign-in with request and drives it to its last step, until ctx ends, or until something this client does for it fails.
func (s *signing) run(ctx context.Context, request *providerv1.StartSignInRequest) (*SignedIn, error) {
	defer s.end()
	stream, err := s.service.StartSignIn(s.life, request)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	// The stream is read apart from the questions the sign-in asks, so a sign-in that ends while a question is open, such as one a newer
	// sign-in replaced, ends here at once with what its last step says.
	reads := make(chan signInRead)
	s.spawn(func() {
		for {
			step, err := stream.Receive()
			select {
			case reads <- signInRead{step: step, err: err}:
			case <-s.life.Done():
				return
			}
			if err != nil {
				return
			}
		}
	})
	for {
		var read signInRead
		select {
		case read = <-reads:
		case err := <-s.failed:
			s.quiet()
			bounded, done := context.WithTimeout(s.life, s.cancelWait())
			s.cancel(bounded)
			done()
			return nil, err
		case <-ctx.Done():
			return s.cancelled(ctx, reads)
		}
		switch {
		case errors.Is(read.err, io.EOF):
			return nil, ErrSignInCut
		case read.err != nil:
			return nil, read.err
		}
		s.take(read.step)
		if read.step.GetDone() {
			return s.ended(read.step, nil)
		}
	}
}

// take does what step asks of this client: it shows what the sign-in says and its link, catches the browser's return at the address it
// names or offers the paste of the address the browser ended on, opens the link it asks to open, and asks its question.
func (s *signing) take(step *providerv1.SignInStep) {
	if id := step.GetId(); id != "" {
		s.started(id)
	}
	for _, line := range step.GetSay() {
		s.say(line)
	}
	if step.GetDone() {
		return
	}
	// The browser's return is caught before the link that sends the browser away opens, so the return finds the listener open.
	if redirect := strings.TrimSpace(step.GetRedirect()); redirect != "" {
		s.redirected(redirect, step.GetRelay(), step.GetCode() != "")
	}
	if link, code := step.GetLink(), step.GetCode(); link != "" || code != "" {
		s.show(link, code)
		if step.GetOpen() && link != "" {
			s.open(link)
		}
	}
	if step.GetAsk() != "" {
		s.ask(step)
	}
}

// started keeps id as the sign-in's ID the first time a step carries one, and tells the program.
func (s *signing) started(id string) {
	s.mu.Lock()
	first := s.flow == ""
	if first {
		s.flow = id
	}
	s.mu.Unlock()
	if first {
		s.progress(SignInProgress{Stage: SignInStarted, Flow: id})
	}
}

// id returns the sign-in's ID, empty before its first step.
func (s *signing) id() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flow
}

// tell runs told, a call of Say, Show or Progress, one at a time and only while the sign-in runs.
func (s *signing) tell(told func()) {
	s.told.Lock()
	defer s.told.Unlock()
	if !s.over {
		told()
	}
}

// say shows a line the sign-in says, without the escape sequences and hidden characters a line from the server could carry, and with
// the indent it has.
func (s *signing) say(line string) {
	line = strings.TrimRight(safetext.StripTags(safetext.SanitizeDisplay(line)), " \t\r\n")
	if strings.TrimSpace(line) == "" || s.opts.Say == nil {
		return
	}
	s.tell(func() { s.opts.Say(line) })
}

// show shows link and code, keeping the link shown before when a step brings a code alone, and calls Show when what it shows changed.
func (s *signing) show(link, code string) {
	link, code = plain(link), plain(code)
	s.told.Lock()
	defer s.told.Unlock()
	if link == "" {
		link = s.link
	}
	if s.over || s.opts.Show == nil || link == s.link && code == s.code {
		return
	}
	s.link, s.code = link, code
	s.opts.Show(link, code)
}

// progress tells the program what this client does for the sign-in.
func (s *signing) progress(progress SignInProgress) {
	if s.opts.Progress == nil {
		return
	}
	progress.Link, progress.Redirect = plain(progress.Link), plain(progress.Redirect)
	s.tell(func() { s.opts.Progress(progress) })
}

// open opens link in the user's browser when that browser runs on this computer, apart from the sign-in, which takes its next steps
// while the browser starts. A browser away from this computer gets the link shown and nothing more.
func (s *signing) open(link string) {
	if s.browser == BrowserAway {
		return
	}
	s.spawn(func() {
		if err := openLink(s.life, link, s.opts.Open); err != nil {
			s.progress(SignInProgress{Stage: SignInOpenFailed, Link: link, Err: err})
			return
		}
		s.progress(SignInProgress{Stage: SignInOpened, Link: link})
	})
}

// redirected takes redirect as the loopback address the sign-in waits at for the browser, and stops what this client ran for the one
// before. With relay, this client catches the browser's return there and passes it to the sign-in, unless the browser runs away from
// this computer. Otherwise it offers the paste of the address the browser ended on, which a sign-in with a code does without.
func (s *signing) redirected(redirect string, relay, coded bool) {
	s.mu.Lock()
	if redirect == s.redirect || s.ending {
		s.mu.Unlock()
		return
	}
	left := s.leaving
	s.redirect, s.leaving = redirect, nil
	s.mu.Unlock()
	for _, leave := range left {
		leave()
	}
	switch {
	case relay && s.browser != BrowserAway:
		if err := s.catch(redirect); err != nil {
			s.progress(SignInProgress{Stage: SignInListenFailed, Redirect: redirect, Err: err})
			s.offer(redirect, true)
		}
	case !coded:
		s.offer(redirect, s.browser != BrowserOnServer)
	}
}

// keep keeps leave as what stops the work this client runs for redirect, and reports whether the sign-in still waits at redirect. When
// it does not, leave runs at once.
func (s *signing) keep(redirect string, leave func()) bool {
	s.mu.Lock()
	if s.ending || s.redirect != redirect {
		s.mu.Unlock()
		leave()
		return false
	}
	s.leaving = append(s.leaving, leave)
	s.mu.Unlock()
	return true
}

// catch catches the browser's return at redirect, with the program's Catch or with a listener of this computer, and passes every return
// to the sign-in.
func (s *signing) catch(redirect string) error {
	back := &signInReturns{s: s, redirect: redirect}
	if s.opts.Catch == nil {
		listening, err := s.listen(redirect, back)
		if err != nil {
			return err
		}
		if s.keep(redirect, listening.close) {
			s.progress(SignInProgress{Stage: SignInListening, Redirect: redirect})
		}
		return nil
	}
	ctx, stop := context.WithCancel(s.life)
	if !s.keep(redirect, stop) {
		return nil
	}
	s.spawn(func() {
		defer stop()
		if err := s.opts.Catch(ctx, redirect, back.relay); err != nil && ctx.Err() == nil {
			s.progress(SignInProgress{Stage: SignInListenFailed, Redirect: redirect, Err: err})
			s.offer(redirect, true)
		}
	})
	return nil
}

// signInReturns passes the browser's returns to one address to the sign-in, one at a time, until the sign-in took one. A return that
// comes after that gets the page the taken one got, and goes no further.
type signInReturns struct {
	s        *signing
	redirect string
	mu       sync.Mutex
	taken    bool
	page     string
}

// relay passes returned, the address the browser asked for, whole or as its path and query, to the sign-in (AnswerSignIn.relayed), and
// says what to answer the browser with and whether the sign-in took the return.
func (r *signInReturns) relay(ctx context.Context, returned string) (SignInReturn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.taken {
		return SignInReturn{Page: r.page}, nil
	}
	answered, err := r.s.service.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: r.s.profile, Id: r.s.id(), Relayed: returned})
	if err != nil {
		r.s.progress(SignInProgress{Stage: SignInReturned, Redirect: r.redirect, Err: err})
		return SignInReturn{}, err
	}
	r.taken, r.page = answered.GetAccepted(), answered.GetPage()
	r.s.progress(SignInProgress{Stage: SignInReturned, Redirect: r.redirect, Accepted: r.taken})
	return SignInReturn{Page: r.page, Accepted: r.taken}, nil
}

// handler answers the browser's requests for path, which go to the sign-in, with the page the sign-in gives, and every other request
// with Not Found.
func (r *signInReturns) handler(path string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != path {
			http.Error(w, "Not found.", http.StatusNotFound)
			return
		}
		took, err := r.relay(r.s.life, request.URL.RequestURI())
		if err != nil {
			http.Error(w, "This address could not reach the sign-in. Return to your icebath client for details.", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, took.Page)
	})
}

// signInListener listens at a loopback address of this computer for the browser's return to a sign-in.
type signInListener struct {
	s       *signing
	bound   []net.Listener
	servers []*http.Server
	// done is closed once the listener stops
	done chan struct{}
	once sync.Once
}

// listen listens at redirect on this computer for the browser's return, which back passes to the sign-in, over TLS when redirect uses
// https. It listens only at a loopback address, at the port redirect names: for a name of this computer, such as localhost, at both
// loopback addresses, of which the IPv4 one must be free. It stops listening once it listened ListenWait.
func (s *signing) listen(redirect string, back *signInReturns) (*signInListener, error) {
	at, err := url.Parse(redirect)
	if err != nil {
		return nil, fmt.Errorf("The address %s the browser comes back to cannot be read.", redirect)
	}
	scheme, host := strings.ToLower(at.Scheme), at.Hostname()
	port, err := strconv.Atoi(at.Port())
	switch {
	case scheme != "http" && scheme != "https":
		return nil, fmt.Errorf("The address %s the browser comes back to is not an http or https address.", redirect)
	case !httpx.Loopback(host):
		return nil, fmt.Errorf("The address %s the browser comes back to is not a loopback address, so this client does not listen there.",
			redirect)
	case err != nil || port <= 0 || port > 65535:
		return nil, fmt.Errorf("The address %s the browser comes back to has no port.", redirect)
	}
	hosts := []string{host}
	if _, err := netip.ParseAddr(host); err != nil {
		// A name of this computer reaches both loopback addresses, and the browser may try either one first.
		hosts = []string{"127.0.0.1", "::1"}
	}
	var secure *tls.Config
	if scheme == "https" {
		certificate, err := s.certificate()
		if err != nil {
			return nil, fmt.Errorf("This client cannot make the certificate the browser's return over https needs: %s.",
				strings.TrimSuffix(err.Error(), "."))
		}
		secure = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	}
	l := &signInListener{s: s, done: make(chan struct{})}
	handler := back.handler(cmp.Or(at.Path, "/"))
	for i, address := range hosts {
		bound, err := net.Listen("tcp", net.JoinHostPort(address, strconv.Itoa(port)))
		if err != nil {
			if i > 0 {
				// The second address of a name helps a browser that tries it first, and the first address is enough.
				continue
			}
			l.close()
			return nil, fmt.Errorf("This client cannot listen at port %d of this computer, which another program may use: %s.", port,
				strings.TrimSuffix(err.Error(), "."))
		}
		served := bound
		if secure != nil {
			served = tls.NewListener(bound, secure)
		}
		// A browser that refuses the certificate at first leaves failed handshakes, which are nothing to tell the program's logs.
		server := &http.Server{Handler: handler, ReadHeaderTimeout: signInHeaderWait, ErrorLog: log.New(io.Discard, "", 0)}
		l.bound, l.servers = append(l.bound, bound), append(l.servers, server)
		if !s.spawn(func() { server.Serve(served) }) {
			l.close()
			return nil, context.Canceled
		}
	}
	limit := cmp.Or(max(s.opts.ListenWait, 0), max(SignInListenWait, s.opts.Wait))
	s.spawn(func() {
		timer := time.NewTimer(limit)
		defer timer.Stop()
		select {
		case <-timer.C:
			s.expired(redirect, l)
		case <-l.done:
		}
	})
	return l, nil
}

// close stops the listener: nothing listens from then on, and the requests it is answering end within signInCloseWait.
func (l *signInListener) close() {
	l.once.Do(func() {
		close(l.done)
		for _, bound := range l.bound {
			bound.Close()
		}
		shutdown := func() {
			for _, server := range l.servers {
				ctx, cancel := context.WithTimeout(context.Background(), signInCloseWait)
				server.Shutdown(ctx)
				cancel()
				server.Close()
			}
		}
		if !l.s.spawn(shutdown) {
			shutdown()
		}
	})
}

// expired stops the listener l at redirect once it listened ListenWait, and offers the paste when the sign-in still waits there.
func (s *signing) expired(redirect string, l *signInListener) {
	l.close()
	s.mu.Lock()
	waits := s.redirect == redirect && !s.ending
	s.mu.Unlock()
	if !waits {
		return
	}
	s.progress(SignInProgress{Stage: SignInListenEnded, Redirect: redirect})
	s.offer(redirect, true)
}

// certificate returns the certificate this client answers a browser with over https: the one kept in SignInOptions.Certificates, or a
// new one kept in memory.
func (s *signing) certificate() (tls.Certificate, error) {
	if s.opts.Certificates != "" {
		return credentials.Certificate(s.opts.Certificates)
	}
	certificate, key, err := credentials.Loopback()
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(certificate, key)
}

// offer asks the user for the address the browser ended on after it came back to redirect, apart from the sign-in, until the sign-in
// took a pasted address, the user stops pasting, or the sign-in no longer waits at redirect. needed says pasting is how the sign-in
// finishes.
func (s *signing) offer(redirect string, needed bool) {
	if s.opts.Paste == nil {
		return
	}
	ctx, withdraw := context.WithCancel(s.life)
	if !s.keep(redirect, withdraw) {
		return
	}
	s.spawn(func() {
		defer withdraw()
		refused := ""
		for {
			text, err := s.opts.Paste(ctx, SignInPaste{Redirect: plain(redirect), Needed: needed, Refused: refused})
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				s.fail(err)
				return
			}
			if text = strings.TrimSpace(text); text == "" {
				return
			}
			_, err = s.service.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: s.profile, Id: s.id(), Pasted: text})
			switch code := connect.CodeOf(err); {
			case err == nil:
				s.progress(SignInProgress{Stage: SignInPasted, Redirect: redirect})
				return
			case ctx.Err() != nil, code == connect.CodeNotFound:
				// The sign-in went on or ended meanwhile, and its stream says how.
				return
			case code == connect.CodeInvalidArgument, code == connect.CodeFailedPrecondition:
				refused = plain(signInReason(err))
			default:
				s.fail(err)
				return
			}
		}
	})
}

// ask asks the user the question step opens, apart from the sign-in, which takes its next steps while the user answers. The question
// open before closes, since a question closes when the next one opens.
func (s *signing) ask(step *providerv1.SignInStep) {
	question := SignInQuestion{Text: plain(step.GetAsk()), Secret: step.GetSecret(), File: step.GetFile()}
	number := step.GetQuestion()
	ctx, withdraw := context.WithCancel(s.life)
	s.mu.Lock()
	before := s.question
	s.question = withdraw
	s.mu.Unlock()
	if before != nil {
		before()
	}
	s.spawn(func() {
		defer withdraw()
		text, err := s.reply(ctx, question)
		switch {
		case ctx.Err() != nil:
			// The question closed meanwhile, and the sign-in went on without its answer.
			return
		case err != nil:
			s.fail(err)
			return
		}
		_, err = s.service.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: s.profile, Id: s.id(), Text: text, Question: number})
		// NotFound says the sign-in ended as it was answered, and the last step on its stream says how.
		if err != nil && ctx.Err() == nil && connect.CodeOf(err) != connect.CodeNotFound {
			s.fail(err)
		}
	})
}

// reply returns the user's answer to question: the contents of the file the user picked for a question that asks for one, or what the
// user answers.
func (s *signing) reply(ctx context.Context, question SignInQuestion) (string, error) {
	if question.File && s.opts.File != nil {
		path, err := s.opts.File(ctx, question)
		switch {
		case err != nil:
			return "", err
		case path != "":
			return pickedFile(path, SignInFileMost)
		}
	}
	if s.opts.Ask == nil {
		return "", errUnasked
	}
	return s.opts.Ask(ctx, question)
}

// pickedFile reads the file at path the user picked for a question that asks for one, up to most bytes, and returns what the sign-in is
// sent: the contents as they are when they are text, and in standard base64 otherwise, since the answer to a question is text.
func pickedFile(path string, most int64) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", unpicked(path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	switch {
	case err != nil:
		return "", unpicked(path, err)
	case !info.Mode().IsRegular():
		return "", fmt.Errorf("%s is not a file. Pick the file the question asks for.", path)
	case info.Size() > most:
		return "", fmt.Errorf("The file %s is %d bytes long, more than the %d a sign-in takes.", path, info.Size(), most)
	}
	contents, err := io.ReadAll(io.LimitReader(file, most+1))
	switch {
	case err != nil:
		return "", unpicked(path, err)
	case int64(len(contents)) > most:
		return "", fmt.Errorf("The file %s is longer than the %d bytes a sign-in takes.", path, most)
	case utf8.Valid(contents):
		return string(contents), nil
	}
	return base64.StdEncoding.EncodeToString(contents), nil
}

// unpicked says why the file at path the user picked cannot be read.
func unpicked(path string, err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("The file %s does not exist. Pick the file the question asks for.", path)
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("This program may not read the file %s.", path)
	}
	if failed, ok := errors.AsType[*fs.PathError](err); ok {
		err = failed.Err
	}
	return fmt.Errorf("The file %s cannot be read: %s.", path, strings.TrimSuffix(err.Error(), "."))
}

// signInReason returns the message of a Connect error without its code, or the text of any other error.
func signInReason(err error) string {
	if failed, ok := errors.AsType[*connect.Error](err); ok {
		return failed.Message()
	}
	return err.Error()
}

// fail ends the sign-in with err, the error of an answer, a paste or a callback, unless another error ended it first.
func (s *signing) fail(err error) {
	select {
	case s.failed <- err:
	default:
	}
}

// cancelWait returns how long a sign-in this client stops waits for the server to say it cancelled the sign-in.
func (s *signing) cancelWait() time.Duration {
	return cmp.Or(max(s.opts.CancelWait, 0), SignInCancelWait)
}

// cancel cancels the sign-in on the server (CancelSignIn) within ctx. A sign-in that sent no step yet ends as its stream closes.
func (s *signing) cancel(ctx context.Context) {
	if id := s.id(); id != "" {
		_, _ = s.service.CancelSignIn(ctx, &providerv1.CancelSignInRequest{Profile: s.profile, Id: id})
	}
}

// cancelled ends a sign-in whose ctx ended: it stops what this client runs for it, cancels it on the server and reads its stream on to
// its last step, within CancelWait. It returns ctx's cause, inside a *SignInError when the server said it cancelled the sign-in, and the
// account when the sign-in had its credential already and saved its account.
func (s *signing) cancelled(ctx context.Context, reads <-chan signInRead) (*SignedIn, error) {
	cause := context.Cause(ctx)
	s.quiet()
	if s.id() == "" {
		return nil, cause
	}
	bounded, done := context.WithTimeout(s.life, s.cancelWait())
	defer done()
	s.cancel(bounded)
	for {
		select {
		case read := <-reads:
			switch {
			case read.err != nil:
				return nil, cause
			case read.step.GetDone():
				return s.ended(read.step, cause)
			}
		case <-bounded.Done():
			return nil, cause
		}
	}
}

// ended returns what the last step of the sign-in says: the account it saved, or a *SignInError that says why it saved none, with
// cause, why this client stopped the sign-in, underneath.
func (s *signing) ended(step *providerv1.SignInStep, cause error) (*SignedIn, error) {
	if account := step.GetAccount(); account != nil {
		return &SignedIn{Provider: step.GetProvider(), Account: account, Identity: plain(step.GetIdentity()), Added: step.GetAdded(),
			Again: step.GetAgain()}, nil
	}
	failed := &SignInError{Failure: step.GetFailure(), Reason: plain(step.GetError()), cause: cause}
	for _, line := range step.GetAdvice() {
		if line = plain(line); line != "" {
			failed.Advice = append(failed.Advice, line)
		}
	}
	return nil, failed
}

// quiet stops everything this client runs on its own computer for the sign-in: the open question, the listener, the program's catch and
// the paste offered. Nothing starts again for the address the sign-in waited at, since the sign-in is over for this client.
func (s *signing) quiet() {
	s.mu.Lock()
	left, question := s.leaving, s.question
	s.leaving, s.question, s.redirect = nil, nil, ""
	s.mu.Unlock()
	if question != nil {
		question()
	}
	for _, leave := range left {
		leave()
	}
}

// spawn runs work apart until it returns, unless the sign-in ended, and reports whether it runs. end waits for it.
func (s *signing) spawn(work func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ending {
		return false
	}
	s.work.Go(work)
	return true
}

// end stops the sign-in on this computer: no callback runs from then on, the question and the paste close, nothing listens, and every
// goroutine the sign-in started is gone once it returns.
func (s *signing) end() {
	s.mu.Lock()
	s.ending = true
	s.mu.Unlock()
	s.told.Lock()
	s.over = true
	s.told.Unlock()
	s.stop()
	s.quiet()
	s.work.Wait()
}
