package icebath

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/remote"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	profilev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Label is what a client program calls itself to a server, which shows its windows, their presence and the sessions they made under it.
// A label grants nothing. A client declares a label the server would refuse in the nearest form the server takes.
type Label struct {
	// Name is the program's own name: 1 to 64 characters among a-z, 0-9, ".", "_" and "-", starting with a letter or a digit. Empty
	// declares icebath, and any other name is lowercased with every run of other characters turned into "-"
	Name string
	// Kind is one of Kinds. Empty, or another kind, declares the window without a kind
	Kind string
	// Version is the program's own version: 1 to 64 printable characters without spaces. Empty declares the version of the icebath
	// build the program carries
	Version string
}

// ClientOptions are the identity and the abilities a window in a client program has, and how the client tells the program what
// happens.
type ClientOptions struct {
	// Profile is the profile the window starts on. Empty works in the server's active profile, or, for Connect, in the profile the
	// settings folder starts on
	Profile string
	// Language is the language ID the window speaks, which it keeps on every server. Empty resolves it on every server the client
	// reaches: the profile's language setting, then this computer's language, then English
	Language string
	// Label is what the program calls itself to the server
	Label Label
	// Answers says the window answers server requests: approvals, questions, secrets and the other Request kinds
	Answers bool
	// Handles lists the exact request kinds the window answers. Empty with Answers set answers every kind. An entry the server cannot
	// take is left out alone, so one malformed entry never costs the window its approvals
	Handles []string
	// Features lists what the client does itself: FeatureOpen for the links it opens, FeatureWidgets for the widgets it shows, and
	// action.<name> for any other client action it performs. The server offers the slash commands whose answers ask for those actions
	Features []string
	// DesktopLocal declares the desktop app on the server's computer. It counts only on a connection Local or Connect attached through
	// the settings folder's control channel, and the server then offers first-run setup to this window
	DesktopLocal bool
	// Yolo starts the sessions the window creates with approvals off
	Yolo bool
	// Wait returns how long a prompt call waits for its answer, and how long a stream stays quiet before the client asks the server
	// whether it still answers. 0 waits without a limit, and a wait below 5 seconds waits 5 seconds. Nil takes the wait this process's
	// environment sets (RequestWaitVariable), or RequestWait
	Wait func() time.Duration
	// QuietWait returns how long a stream stays quiet before the client asks the server whether it still answers, any positive wait, and
	// a wait that is not positive asks nothing. Nil takes the request wait (Wait), at least 5 seconds, and asks nothing while the request
	// wait has no limit
	QuietWait func() time.Duration
	// PingWait returns how long the client waits for the answer to that question before it ends the quiet stream with Silent, any
	// positive wait. Nil, or a wait that is not positive, takes PingWait
	PingWait func() time.Duration
	// ConnectWait is how long Remote and Connect wait for a saved server to answer before they give up on it. Zero takes the wait this
	// process's environment sets (ConnectWaitVariable), or ConnectWait
	ConnectWait time.Duration
	// TimedOut is asked whether to send again a prompt call that went unanswered within its wait, once the request went out.
	// TimedOut.Changes is set for a call that would repeat a change. Nil sends nothing again
	TimedOut func(*TimedOut) bool
	// Restarting is called once per wait while a session open waits for the settings folder's server to come back from a restart
	Restarting func()
	// RestartLook is the longest pause between two looks that such a session open takes at the settings folder's server, any positive
	// wait. Zero takes RestartLook
	RestartLook time.Duration
	// Events receives the client's events in order, one at a time, from one goroutine, and must return quickly
	Events func(Event)
	// Own are this client's own doctor checks and status report sections, which every doctor run and status report the server makes for
	// the window merges
	Own Own
	// Device offers this computer to a server on another computer, nil to offer nothing
	Device *DeviceOptions
	// Env supplies the proxy and certificate environment of a connection to a remote server. Nil reads this process's environment, or,
	// for Connect, the profile's environment
	Env func(string) string
}

// TimedOut is a prompt call that went unanswered within its wait. A call that failed this way ends with the code DeadlineExceeded and
// has it as its cause.
type TimedOut struct {
	// Procedure is the call's Connect procedure, such as /icebath.sessions.v1.SessionService/List
	Procedure string
	// Wait is how long the call waited
	Wait time.Duration
	// Changes is set when sending the call again could repeat a change the first one made
	Changes bool
}

// Error returns what happened and what to check, in sentences.
func (t *TimedOut) Error() string {
	return (&client.TimedOut{Procedure: t.Procedure, Wait: t.Wait, Changes: t.Changes}).Error()
}

// Said returns the sentence that says the call timed out, with a warning to check the change first when Changes is set.
func (t *TimedOut) Said() string {
	return (&client.TimedOut{Procedure: t.Procedure, Wait: t.Wait, Changes: t.Changes}).Said()
}

// Silent is a stream that stayed quiet for its wait while the server did not answer the ping that followed. The stream ends with the
// code Unavailable and has it as its cause, and the program opens it again.
type Silent struct {
	// Procedure is the stream's Connect procedure
	Procedure string
	// Wait is how long the stream stayed quiet
	Wait time.Duration
}

// Error returns what happened in sentences.
func (s *Silent) Error() string {
	return (&client.Silent{Procedure: s.Procedure, Wait: s.Wait}).Error()
}

// Title turns a Connect procedure into the words a user reads, such as "Session list".
func Title(procedure string) string {
	return client.Title(procedure)
}

// UnreachedError says a client could not reach the server at Address: it did not answer, or it refused the password.
type UnreachedError struct {
	// Address is the server's address without its password
	Address string
	// Rejected is set when the server answered and refused the password
	Rejected bool
	// Fix says what the user does about it
	Fix   string
	cause error
}

// Error returns what happened and what to do, in sentences.
func (u *UnreachedError) Error() string {
	return (&remote.Unreached{Address: u.Address, Rejected: u.Rejected}).Error() + " " + u.Fix
}

// Unwrap returns what failed underneath, such as the network error.
func (u *UnreachedError) Unwrap() error {
	return u.cause
}

// unreachedOf converts an unreached server to its public form.
func unreachedOf(unreached *remote.Unreached) *UnreachedError {
	return &UnreachedError{Address: unreached.Address, Rejected: unreached.Rejected, Fix: unreached.Fix(), cause: unreached.Cause}
}

// reached returns the public form of the error a remote reach returned.
func reached(err error) error {
	if unreached, ok := errors.AsType[*remote.Unreached](err); ok {
		return unreachedOf(unreached)
	}
	return err
}

// AttachError says Local found the settings folder without a server it could attach to.
type AttachError struct {
	// Verdict is what Ensure found and decided
	Verdict Verdict
}

// Error returns what happened and what to do, in sentences.
func (a *AttachError) Error() string {
	return a.Verdict.Message()
}

// Cursors say how far a program got in the sessions it shows, so the hello that follows a reconnect sends only what changed.
type Cursors struct {
	// Watermarks maps a session ID to the last event sequence the program observed. At most 256 entries
	Watermarks map[string]int64
	// Epochs maps a session ID to that session's own epoch when the program has one. At most 256 entries
	Epochs map[string]string
	// Profiles maps a session ID to the profile that owns it when the session belongs to another profile than the window uses. At most
	// 256 entries
	Profiles map[string]string
}

// request returns the hello request that carries c.
func (c *Cursors) request() *serverv1.HelloRequest {
	if c == nil {
		return nil
	}
	return &serverv1.HelloRequest{Watermarks: maps.Clone(c.Watermarks), Epochs: maps.Clone(c.Epochs), Profiles: maps.Clone(c.Profiles)}
}

// Hello is the server's answer to a window's hello.
type Hello struct {
	// Features are what the server offers and enforces, such as DeviceBridge
	Features []string
	// Requests are the request kinds the server sends this window: the kinds both sides named
	Requests []string
	// Answer is the server's whole answer: the declaration it recorded, its capabilities and health, and the state each of its
	// services contributed
	Answer *serverv1.HelloResponse
}

// Reach is where a client reaches a server now.
type Reach struct {
	// Profile is the profile the window uses
	Profile string
	// Server is where the server the client reaches listens, without its password. It is empty when that server runs in this process
	Server string
	// Local is set when Server is the settings folder's server on this computer, attached through the folder's control channel
	Local bool
	// Fell is where the server the client should use listens, while the client does not use it, and empty while it does
	Fell string
	// Why says why the client does not use the server at Fell: that server did not answer, or work running here held the move
	Why string
	// Answers is set once the server at Fell answers, so Move can go back to it
	Answers bool
}

// Client is one window in a client program and its connection to an icebath server. The connection Conn returns stays the same while
// the client lives, also while a client made with Connect moves between servers. A Client is safe for use by several goroutines.
type Client struct {
	opts ClientOptions
	id   *client.Identity
	sw   *switching
	conn *connect.Client
	out  *outbox
	// dir is the settings folder the client belongs to on this computer, empty when it reaches a remote server only
	dir      string
	settings *settings
	// wait returns the request wait the window's calls use
	wait func() time.Duration
	// computer offers this computer to remote servers, nil when the program offers nothing
	computer *client.Computer
	// joiner follows the profile's saved server, the folder's server and an embedded one for a client made with Connect, nil otherwise
	joiner *joiner
	// life lasts until Close, and work counts the goroutines that run until then
	life context.Context
	stop context.CancelFunc
	work sync.WaitGroup
	// joins is held while the client says hello or moves, so one of them runs at a time
	joins sync.Mutex

	mu    sync.Mutex
	reach Reach
	// switched is closed and replaced each time the window's profile changes, which moves the hold on its profile to the new one
	switched chan struct{}
	// entered is closed and replaced each time the client reaches another server, where the window's activity is sent again (Presence)
	entered chan struct{}
	// spoken is set once the program chose the language, which no later server resolves again
	spoken bool
	// owns are the checks and sections Contribute added beside opts.Own, by the number Contribute gave them
	owns  map[int]Own
	owned int
	// left is closed once the server the client reaches stopped serving it
	left     chan struct{}
	leftOnce sync.Once
	closed   bool
}

// newClient returns a client for opts that belongs to the settings folder dir, empty for none, with no server yet.
func newClient(opts ClientOptions, dir string) *Client {
	c := &Client{opts: opts, dir: dir, id: client.NewIdentity(opts.Profile), sw: &switching{}, out: newOutbox(opts.Events),
		settings: settingsOf(dir), owns: map[int]Own{}, left: make(chan struct{}), switched: make(chan struct{}),
		entered: make(chan struct{})}
	c.conn = connect.NewClient(c.sw)
	c.life, c.stop = context.WithCancel(context.Background())
	c.wait = opts.Wait
	if c.wait == nil {
		c.wait = requestWaited
	}
	var ask func(*client.TimedOut) bool
	if opts.TimedOut != nil {
		ask = func(timed *client.TimedOut) bool {
			return opts.TimedOut(&TimedOut{Procedure: timed.Procedure, Wait: timed.Wait, Changes: timed.Changes})
		}
	}
	c.id.Waits(c.wait, ask)
	c.id.Pings(client.Ping)
	c.id.Liveness(opts.QuietWait, opts.PingWait)
	c.id.Looks(opts.RestartLook)
	c.id.Yolo(opts.Yolo)
	c.id.Restarting(func() {
		if opts.Restarting != nil {
			opts.Restarting()
		}
		c.out.post(Event{Kind: EventRestarting, Reach: c.Reach(), Text: "A session open waits for the icebath server of this settings " +
			"folder to come back from its restart."})
	})
	if opts.Language != "" {
		c.id.Speak(opts.Language)
		c.spoken = true
	}
	if opts.Device != nil {
		c.computer = c.device(opts.Device)
	}
	return c
}

// Remote returns a client of the icebath server at address, which may be on another computer. The address is a URL, or a bare host or
// host and port, which means http at port 7433. A password in it, such as http://icebath:PASSWORD@host:7433, becomes HTTP Basic
// authentication on every request, and redirects are never followed, so the password never reaches another server. Remote waits for
// the server to answer within ClientOptions.ConnectWait, keeps the window's profile when the server has it and takes the server's active
// profile otherwise, says hello and returns. It fails with *UnreachedError when the server does not answer or refuses the password.
//
// ctx bounds the connect only, as it does for net.Dialer.DialContext: the client lives until Close.
func Remote(ctx context.Context, address string, opts ClientOptions) (*Client, error) {
	link, err := remote.Normalize(address, "")
	if err != nil {
		return nil, err
	}
	c := newClient(opts, "")
	env := opts.Env
	if env == nil {
		env = os.Getenv
	}
	if err := remote.Reach(ctx, link, env, connectWaited(opts.ConnectWait)); err != nil {
		c.Close()
		return nil, reached(err)
	}
	t := c.dial(link, env)
	if err := c.id.Settle(ctx, t.conn); err != nil {
		t.depart(true)()
		c.Close()
		return nil, public(err, t)
	}
	reach := Reach{Profile: c.id.Profile(), Server: t.address}
	if err := c.enter(ctx, t, reach, "Connected to the server at "+t.address+" for profile "+reach.Profile+".", true); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Local returns a client for the server that serves the settings folder dir on this computer, which an empty dir takes from
// ICEBATH_HOME or the icebath folder in the user config folder. It reaches the server through the folder's private control channel with single-use
// tickets in place of the server password, so the connection proves it is this account on this computer: it may declare the desktop
// app (DesktopLocal) and lower protections without being asked to confirm. It waits for a server that is starting, stopping or being
// updated, and has a server an older icebath left running stopped, but starts no service and no server: it fails with *AttachError when
// no server serves the folder, and Ensure or Connect bring one about. Left is closed once that server stops hosting the folder.
//
// ctx bounds the connect only: the client lives until Close.
func Local(ctx context.Context, dir string, opts ClientOptions) (*Client, error) {
	dir, _, err := folder(dir, "")
	if err != nil {
		return nil, err
	}
	c := newClient(opts, dir)
	t, seen := c.attach(ctx, opts.Profile, false, false)
	if t == nil {
		c.Close()
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, &AttachError{Verdict: verdict(seen)}
	}
	reach := Reach{Profile: c.id.Profile(), Server: t.address, Local: true}
	if err := c.enter(ctx, t, reach, "Attached to the icebath server of this settings folder at "+t.address+".", true); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// dial returns the target of the server at link, reached with env's proxy and certificate settings.
func (c *Client) dial(link string, env func(string) string) *target {
	conn, free := client.Dial(link, c.id, env)
	t := newTarget(dialed, conn, free)
	t.link, t.address = link, remote.Address(link)
	return t
}

// attach returns the target that reaches the server of the client's settings folder on this computer, for the profile named, with
// Ensure's verdict.
// start lets it ask the service manager to start the folder's stopped service, and leaving says the host the client followed left. It
// returns a nil target when no server serves the folder or the one that does refused the client.
func (c *Client) attach(ctx context.Context, name string, start, leaving bool) (*target, client.Verdict) {
	ensured := client.Ensuring{Wait: ensureWait(c.wait()), Start: start && !leaving,
		Elsewhere: c.settings.elsewhere(name), Retire: install.NewDaemon(c.dir).Retire, Leaving: leaving}
	conn, seen, release := client.Attach(ctx, c.dir, c.id, ensured)
	if conn == nil {
		return nil, seen
	}
	t := newTarget(attached, conn, release)
	t.identity, t.address = seen.Identity, client.LocalAddress(seen.Identity.Address)
	return t, seen
}

// enter makes t the server the client reaches: it says hello on t, resolves the language, sends every new call to t, leaves the target t
// replaces and starts the work the client runs on t, and reports the join with EventJoined, and with EventFell when reach fell back.
// first is set for a constructor, which fails when the server refuses the hello. A later move reports the refusal with EventRefused.
func (c *Client) enter(ctx context.Context, t *target, reach Reach, said string, first bool) error {
	hello, err := c.greet(ctx, t, nil)
	if err != nil {
		if first {
			if t != c.sw.current() {
				t.depart(true)()
			}
			return err
		}
		c.out.post(Event{Kind: EventRefused, Err: err, Reach: reach, Text: "The icebath server at " + cmp.Or(t.address, "this process") +
			" refused this client's hello, so approvals and questions do not reach it until it says hello again: " + err.Error()})
	}
	c.mu.Lock()
	spoken := c.spoken
	c.mu.Unlock()
	if !spoken {
		// A server that answers none of the questions keeps the language the client spoke before.
		c.id.Resolve(ctx, t.conn)
	}
	if reach.Profile == "" {
		reach.Profile = active(ctx, t)
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		t.depart(true)()
		return connect.NewError(connect.CodeUnavailable, ErrClosed.Error()).WithCause(ErrClosed)
	}
	before := c.sw.swap(t)
	c.reach = reach
	c.mu.Unlock()
	if before != nil && before != t {
		settle := before.depart(false)
		if c.joiner != nil && before.kind == inProcess {
			// No later join uses the embedded server the client left, which stops once the client stopped using it.
			c.joiner.leaving(before.embedded)
		}
		c.spawn(func() {
			settle()
			if c.joiner != nil {
				c.joiner.left(before)
			}
		})
	}
	if before != t {
		c.begin(t)
	} else {
		// The client stays on the server and may work in another profile there, which the hold on its profile follows.
		c.changedProfile()
	}
	if before != nil && before != t {
		c.enteredAnother()
	}
	c.out.post(Event{Kind: EventJoined, Profile: reach.Profile, Reach: reach, Hello: hello, Text: said})
	if reach.Fell != "" {
		c.out.post(Event{Kind: EventFell, Profile: reach.Profile, Reach: reach, Text: reach.Why})
	}
	return nil
}

// active returns the server's active profile as t's server reports it, empty when it does not say.
func active(ctx context.Context, t *target) string {
	listed, err := profilev1connect.NewProfileServiceClient(t.conn).List(ctx, &profilev1.ListRequest{})
	if err != nil {
		return ""
	}
	return listed.GetActive()
}

// begin starts the work the client runs on the target it just entered: holding the window on its profile, following the host of an
// attached server, and noticing the stop of a server in this process.
func (c *Client) begin(t *target) {
	t.run(func(ctx context.Context) { c.attend(ctx, t) })
	switch t.kind {
	case attached:
		t.run(func(ctx context.Context) {
			// The watch keeps the host that left waiting while the client moves on, so the calls the client still has there can end, and
			// ends with the target once the client moved. A client that does not move lets the host go at once, and so does one whose move
			// waits for an update in progress, which holds every start back: holding the host would only hold the next server back.
			followed, unfollow := context.WithCancel(ctx)
			defer unfollow()
			left := client.Follow(followed, t.conn, c.dir, t.identity, c.wait)
			gone, ok := <-left
			if !ok {
				return
			}
			// The window's hold on its profile ends at once, so the host that closes waits for this client no longer than it must.
			t.hostLeft()
			c.out.post(Event{Kind: EventHostLeft, Reach: c.Reach(), Embedded: gone.Embedded, Replaced: gone.Replaced,
				Text: hostLeft(gone, c.joiner != nil)})
			if c.joiner == nil {
				c.leave()
				return
			}
			if !gone.Replaced && client.Updating() {
				unfollow()
			}
			c.joiner.again(true)
			<-ctx.Done()
		})
	case inProcess:
		t.run(func(ctx context.Context) {
			select {
			case <-t.embedded.Done():
				if c.joiner == nil {
					c.leave()
				}
			case <-ctx.Done():
			}
		})
	}
}

// hostLeft says what a client learned when the host it followed stopped hosting the settings folder.
func hostLeft(gone client.Left, joins bool) string {
	cause := "The icebath server of this settings folder stopped"
	switch {
	case gone.Replaced:
		cause = "An icebath server took this settings folder over from the program that hosted it"
	case gone.Embedded:
		cause = "The program that hosted this settings folder with an embedded icebath server stopped hosting it"
	}
	if joins {
		return cause + ", so this client joins the server that serves the folder now."
	}
	return cause + ", so this client reaches no server until the program connects again."
}

// leave closes Left once.
func (c *Client) leave() {
	c.leftOnce.Do(func() { close(c.left) })
}

// greet says hello on t with cursors, and starts answering the server's doctor and status asks with the client's own checks and
// sections for the kinds the hello negotiated, and offers this computer to a server on another computer that takes it.
func (c *Client) greet(ctx context.Context, t *target, cursors *Cursors) (*Hello, error) {
	answers := c.answers(t)
	kinds := answers.Kinds()
	said, err := client.Hello(ctx, t.conn, c.info(kinds), cursors.request())
	if err != nil {
		return nil, public(err, t)
	}
	declared := said.GetDeclared()
	hello := &Hello{Features: declared.GetFeatures(), Requests: declared.GetNegotiatedRequests(), Answer: said}
	t.greeted(hello.Features)
	if len(kinds) > 0 {
		t.answering(client.Answer(t.life, t.conn, c.id, hello.Requests, answers))
	} else {
		t.answering(nil)
	}
	if t.kind == dialed && c.computer != nil && client.Bridged(hello.Features) && t.once(&t.offered) {
		t.run(func(ctx context.Context) { c.computer.Serve(ctx, t.conn) })
	}
	return hello, nil
}

// info returns what the window declares in its hello, with kinds, the request kinds its own checks and sections answer, first.
func (c *Client) info(kinds []string) client.Info {
	o := c.opts
	info := client.Info{Name: o.Label.Name, Kind: o.Label.Kind, Version: o.Label.Version, DesktopLocal: o.DesktopLocal,
		HandledRequests: slices.Clone(o.Handles), ClientFeatures: slices.Clone(o.Features), Answers: o.Answers}
	switch {
	case len(kinds) == 0:
	case !o.Answers:
		// A window that answers no server request still answers the asks for its own checks and sections, and those alone.
		info.Answers, info.HandledRequests = true, kinds
	case len(o.Handles) > 0:
		info.HandledRequests = slices.Concat(kinds, o.Handles)
	}
	return info
}

// spawn runs work until it returns, unless the client closed. Close waits for it.
func (c *Client) spawn(work func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.work.Go(work)
}

// Conn returns the connection a program makes its calls through, with the generated Connect clients of pkg/gen, such as
// sessionsv1connect.NewSessionServiceClient(c.Conn()). It stays the same for the life of the client: while a client made with Connect
// moves, open streams end with Unavailable (ErrMoved) and the next call reaches the server the client moved to.
func (c *Client) Conn() *connect.Client {
	return c.conn
}

// Window returns the window ID every request carries (HeaderWindow).
func (c *Client) Window() string {
	return c.id.ID()
}

// Profile returns the profile the window uses, empty while the server's active profile serves it.
func (c *Client) Profile() string {
	return c.id.Profile()
}

// Use switches the window to profile from its next request on, on the same server. A profile that lives on another server needs a move
// (NeedsReconnect, Switch).
func (c *Client) Use(profile string) {
	c.id.Use(profile)
	c.mu.Lock()
	c.reach.Profile = profile
	c.mu.Unlock()
	c.changedProfile()
}

// Language returns the language ID the window speaks, empty while none is resolved.
func (c *Client) Language() string {
	return c.id.Language()
}

// Speak switches the window to the language id from its next request on, and keeps it across moves.
func (c *Client) Speak(id string) {
	c.id.Speak(id)
	c.mu.Lock()
	c.spoken = true
	c.mu.Unlock()
}

// SetYolo switches whether the sessions the window creates from now on start with approvals off.
func (c *Client) SetYolo(on bool) {
	c.id.Yolo(on)
}

// Hello says hello again on the server the client reaches, with what the program already holds of the sessions it shows, and returns
// the server's answer. A program calls it after it opened its streams again, such as after EventJoined. It declares the window again
// and starts answering the server's doctor and status asks again.
func (c *Client) Hello(ctx context.Context, cursors Cursors) (*Hello, error) {
	c.joins.Lock()
	defer c.joins.Unlock()
	t := c.sw.current()
	if t == nil {
		return nil, connect.NewError(connect.CodeUnavailable, ErrClosed.Error()).WithCause(ErrClosed)
	}
	return c.greet(ctx, t, &cursors)
}

// Reach returns where the client reaches a server now.
func (c *Client) Reach() Reach {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reach
}

// Left is closed once the server the client reaches stopped serving it: for a client made with Local, the host of the settings folder
// stopped hosting it, and for a client of a Server, that server stopped. A client made with Connect joins the next server instead and
// keeps Left open, and so does a client made with Remote.
func (c *Client) Left() <-chan struct{} {
	return c.left
}

// ShellEnv returns the variables a program gives a shell it opens for its user, as NAME=value, so the icebath clients started from that
// shell reach the same settings folder and profile: ICEBATH_HOME, ICEBATH_PROFILE and ICEBATH_ENVIRON_PROFILE, and for a client on a
// remote server ICEBATH_SERVER_PROFILE, the profile the window uses on that server, which Connect in that shell takes. An empty profile
// takes the window's. A client made with Remote belongs to no settings folder on this computer, so it carries nothing.
func (c *Client) ShellEnv(profile string) []string {
	window := cmp.Or(profile, c.id.Profile(), c.Reach().Profile)
	if c.dir == "" {
		return nil
	}
	if c.joiner != nil && c.joiner.remote() {
		carried := c.settings.carried(c.joiner.profile())
		if window != "" {
			carried[config.ServerProfileVariable] = window
		}
		return proc.Environ(carried)
	}
	return proc.Environ(c.settings.carried(window))
}

// Close ends the client: every call through Conn fails with Unavailable (ErrClosed) from now on, the calls still running end, the work
// the client ran stops, the connections close, and an embedded server Connect started stops. It returns that server's stop error and is
// safe to call more than once.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	c.stop()
	c.joins.Lock()
	last := c.sw.shut()
	c.joins.Unlock()
	if last != nil {
		last.depart(true)()
	}
	c.work.Wait()
	var err error
	if c.joiner != nil {
		err = c.joiner.close()
	}
	c.settings.close()
	// The client followed files of its settings folder, so a self-test of file notifications still running ends with it and leaves no
	// folder in the temporary folder when the program ends. The next watch runs it again.
	fsx.EndWatchProof()
	c.out.end()
	return err
}
