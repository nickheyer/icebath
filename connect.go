package icebath

import (
	"cmp"
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/kernel"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/remote"
	"github.com/lotekrelay/icebath/v2/internal/server"
	profilev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

const (
	// recheckEvery is how often a client on a fallback asks the saved server again when ConnectOptions.Recheck is zero.
	recheckEvery = 30 * time.Second
	// hostTries bounds how often Connect attaches to another process that holds the settings folder and then starts an embedded server
	// again because that process let the folder go meanwhile, before it starts a private one.
	hostTries = 3
)

// ConnectOptions say how Connect reaches a server for a settings folder.
type ConnectOptions struct {
	// Dir is the settings folder. Empty takes ICEBATH_HOME, or the icebath folder in the user config folder
	Dir string
	// Client is the window the client is. Its Profile, when empty, is the profile ICEBATH_HOME pins, ICEBATH_PROFILE names, or the
	// settings folder starts on
	Client ClientOptions
	// Server is how Connect starts an embedded server when nothing else serves the folder, and the private server that runs the folder's
	// chat apps and scheduled jobs beside a folder's server that serves sessions only (ServerOptions.Schedules). Its Dir is always the
	// folder, its Profile, when empty, the client's, and its Events hear both servers
	Server ServerOptions
	// StartService lets Connect ask the service manager to start the folder's installed server service when it is stopped, before it
	// starts an embedded server
	StartService bool
	// Recheck is how often a client on a fallback asks the saved server whether it answers again. Zero takes 30 seconds
	Recheck time.Duration
}

// Open is a session a program shows, which a move must not strand.
type Open struct {
	// Profile owns the session
	Profile string
	// ID is the session's ID
	ID string
}

// SwitchBlock is the work running on the server in this process that a move to another server would cut off.
type SwitchBlock struct {
	// WorkingSessions run a turn, WaitingSessions wait for the user and RunningSubagents run delegated work
	WorkingSessions, WaitingSessions, RunningSubagents int
	// ProfileBusy is why no profile folder may move or be deleted right now, empty when every folder is free
	ProfileBusy string
}

// Summary says in plain English which work runs and that it has to end before action, and is empty for a nil block. An empty action
// reads as continue.
func (b *SwitchBlock) Summary(action string) string {
	if b == nil {
		return ""
	}
	return server.Work{Working: b.WorkingSessions, Waiting: b.WaitingSessions, Subagents: b.RunningSubagents, Held: b.ProfileBusy}.
		Summary(true, action)
}

// blocked returns work as a SwitchBlock, nil while the server is idle.
func blocked(work server.Work) *SwitchBlock {
	if work.Idle() {
		return nil
	}
	return &SwitchBlock{WorkingSessions: work.Working, WaitingSessions: work.Waiting, RunningSubagents: work.Subagents,
		ProfileBusy: work.Held}
}

// BlockedError refuses a Switch or a Move that would cut off work running on the embedded server the client uses, which stops once the
// client leaves it. The client stays on the server and the profile it had. The program shows the sentence, or the work in Block, and
// asks again once that work ended.
type BlockedError struct {
	// Block is the work that held the move, as the server counted it when it refused. A session that turned busy at that very moment
	// leaves every count at zero, and the sentence still says the server is busy
	Block *SwitchBlock
	said  string
}

// Error says which work runs and that it has to end before the move, in sentences.
func (b *BlockedError) Error() string {
	return b.said
}

// errFixed refuses a move of a client that reaches one server for its life.
var errFixed = errors.New("This client reaches one server for its life. A client made with Connect moves between servers.")

// Connect returns a client for a profile of the settings folder that follows the icebath program's rule for which server to use. It uses
// the server the profile saved (Save, /server connect) when that server answers within ClientOptions.ConnectWait. Otherwise it attaches to
// the server of the folder on this computer, waiting for one that starts and asking the service manager to start a stopped one when
// StartService is set. Otherwise it starts an embedded server with opts.Server, and when another process holds the folder it attaches to
// that one instead. While it falls back from the saved server it asks that server again every Recheck and reports EventAnswers once it
// answers, and Move goes back to it. While it attaches to a folder's server that serves sessions only, which leaves the chat apps and
// scheduled jobs to its clients, it runs them in a private server of this process.
//
// The client moves on its own while the connection Conn returns stays the same: when the host of the folder it attached to stops, when
// a standalone server takes the folder over from the embedded server it runs, when that server stops itself, and when the profile's
// saved server changes. Each move ends the streams open on the server it leaves with Unavailable (ErrMoved), says hello on the next
// server and reports EventJoined. An embedded server Connect started stops once the client leaves it, and at Close.
//
// ctx bounds the first connect only: the client lives until Close.
func Connect(ctx context.Context, opts ConnectOptions) (*Client, error) {
	dir, picked, err := folder(opts.Dir, opts.Client.Profile)
	if err != nil {
		return nil, err
	}
	c := newClient(opts.Client, dir)
	j := &joiner{c: c, opts: opts, by: picked.by, name: cmp.Or(picked.name, startsOn(dir))}
	c.joiner = j
	ctx, stop := c.bound(ctx)
	defer stop()
	c.joins.Lock()
	err = j.join(ctx, j.profile(), false, "")
	c.joins.Unlock()
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// startsOn returns the profile the settings folder dir starts on.
func startsOn(dir string) string {
	return cmp.Or(profile.Opening(dir), profile.Default)
}

// bound returns ctx ended also by Close, and what releases it.
func (c *Client) bound(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.life, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// joiner is the rule a client made with Connect follows for which server to use, and the state of its last join. The fields it does
// not guard with mu are guarded by the client's joins.
type joiner struct {
	c    *Client
	opts ConnectOptions
	// by is what picked the profile of the first join, such as ICEBATH_PROFILE
	by string
	// following is set from the moment the host the client followed left until the next join settled what happens instead
	following bool
	// fell is the address of the server the client fell back from, with its password for a saved server (fellSaved), and unreached
	// why that saved server was not used, nil when the client fell back because work held the move
	fell      string
	fellSaved bool
	unreached error
	// followed stops following the saved server that the profile joined last names
	followed context.CancelFunc
	// pending is set while a change of the saved server waits for its join
	pending atomic.Bool

	mu sync.Mutex
	// name is the profile of the settings folder the client joined last
	name string
	// server is the embedded server Connect started and the client may use, nil while none runs
	server *kernel.Embedded
	// runner is the private server Connect runs the chat apps and scheduled jobs of the folder with, beside the folder's server that
	// serves sessions only, nil while none runs
	runner *kernel.Embedded
	// stopping are the servers Connect left, which stop in the background
	stopping []*kernel.Embedded
}

// profile returns the profile of the settings folder the client joined last.
func (j *joiner) profile() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.name
}

// remote reports whether the client reaches the server its profile saved, on another computer or on this one.
func (j *joiner) remote() bool {
	t := j.c.sw.current()
	return t != nil && t.kind == dialed
}

// env returns the proxy and certificate environment of a dial for the profile named.
func (j *joiner) env(name string) func(string) string {
	if j.c.opts.Env != nil {
		return j.c.opts.Env
	}
	return j.c.settings.env(name)
}

// running returns the embedded server Connect started that still runs, nil when none does.
func (j *joiner) running() *kernel.Embedded {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.server == nil {
		return nil
	}
	select {
	case <-j.server.Done():
		// The server ended itself, so the next join starts another one.
		j.stopping = append(j.stopping, j.server)
		j.server = nil
	default:
	}
	return j.server
}

// own returns the embedded server the client uses now, nil when it uses another server.
func (j *joiner) own() *kernel.Embedded {
	t, e := j.c.sw.current(), j.running()
	if t == nil || t.kind != inProcess || e == nil || t.embedded != e {
		return nil
	}
	return e
}

// join finds the server for the profile named and moves the client to it, by the rule Connect follows. again is set for every join
// after the first, which never fails for a refused hello. asked is the move a program asked for, switch or move, and empty for a join the
// client makes on its own. When leaving the embedded server the client uses would cut off work running there, a join a program asked
// for fails with *BlockedError and changes nothing, while a join the client makes on its own stays on that server and reports the move
// it holds back as a fallback. A join that fails leaves the window on the profile it had.
func (j *joiner) join(ctx context.Context, name string, again bool, asked string) error {
	c := j.c
	j.pending.Store(false)
	saved, err := remote.Read(c.dir, name)
	if err != nil {
		return err
	}
	previous, entered := c.id.Profile(), false
	defer func() {
		if !entered {
			c.id.Use(previous)
		}
	}()
	c.id.Use(name)
	env := j.env(name)
	reach := Reach{Profile: name}
	var t *target
	var unreached error
	said := ""
	if saved != "" {
		t, unreached = j.saved(ctx, name, saved, env, again)
		if t != nil {
			reach.Profile, reach.Server = c.id.Profile(), t.address
			said = "Connected to the server at " + t.address + " for profile " + name + "."
		}
	}
	if ctx.Err() != nil {
		if t != nil {
			t.depart(true)()
		}
		return context.Cause(ctx)
	}
	if t == nil && !j.publishing() {
		local, seen := c.attach(ctx, name, j.opts.StartService, j.following)
		switch {
		case local != nil:
			t = local
			reach.Server, reach.Local = t.address, true
			said = "Profile " + name + " uses the icebath server of this settings folder at " + t.address + "."
		case ctx.Err() != nil:
			return context.Cause(ctx)
		case seen.Identity.Embedded && seen.Reason == client.ReasonTicket && seen.Why != nil:
			said = "The program process " + strconv.Itoa(seen.Identity.PID) + " that hosts this settings folder could not be reached: " +
				seen.Why.Error() + " This client serves its own sessions with an embedded server, and the sessions running there are " +
				"read-only here."
		case seen.Said != "":
			said = seen.Said + " This client serves its sessions with an embedded server."
		}
	}
	if t != nil {
		held, work := j.holds(ctx, t, cmp.Or(asked, "move"))
		switch {
		case held != "" && asked != "":
			t.depart(true)()
			return &BlockedError{Block: cmp.Or(blocked(work), &SwitchBlock{}), said: held}
		case held != "":
			j.fell, j.fellSaved, j.unreached = cmp.Or(t.link, t.address), t.kind == dialed, nil
			reach = Reach{Profile: name, Fell: t.address, Why: held, Answers: true}
			said, unreached = held, nil
			t.depart(true)()
			t = nil
			if current := c.sw.current(); current != nil && current.kind == attached {
				// The work that held the move runs beside the folder's server the client attached to, which the client stays on.
				t = current
				reach.Server, reach.Local = current.address, true
			}
			c.id.Use(name)
		}
	}
	if t == nil {
		// The server that runs the chat apps beside a server that serves sessions only gives this process's one server to the next.
		j.unrun()
		if t, err = j.embedded(ctx, name); err != nil {
			return err
		}
		if t.kind == attached {
			reach.Server, reach.Local = t.address, true
			said = cmp.Or(said, "Profile "+name+" uses the program process "+strconv.Itoa(t.identity.PID)+" that hosts this settings "+
				"folder at "+t.address+".")
		}
		said = cmp.Or(said, "Profile "+name+" uses an icebath server inside this program.")
	}
	switch {
	case unreached != nil:
		j.fell, j.fellSaved, j.unreached = saved, true, unreached
		reach.Fell, reach.Why = remote.Address(saved), unreached.Error()
		said = unreached.Error() + " This client uses another server until the saved server answers again."
	case reach.Fell == "":
		j.fell, j.fellSaved, j.unreached = "", false, nil
	}
	if err := c.enter(ctx, t, reach, said, !again); err != nil {
		return err
	}
	entered = true
	j.mu.Lock()
	j.name = name
	j.mu.Unlock()
	j.following = false
	if unreached != nil {
		j.recheck(t, saved, env)
	}
	j.watch(name, saved)
	j.beside(ctx, t, name)
	return nil
}

// cuts returns the servers of this process that a move of the client to a server of kind stops: the embedded server the client uses,
// and the server that runs the chat apps beside a server that serves sessions only unless the client attaches to the folder's server
// again.
func (j *joiner) cuts(kind int) []*kernel.Embedded {
	var cut []*kernel.Embedded
	if own := j.own(); own != nil {
		cut = append(cut, own)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.runner != nil && kind != attached {
		cut = append(cut, j.runner)
	}
	return cut
}

// busy returns the work running on servers, added up.
func busy(ctx context.Context, servers []*kernel.Embedded) server.Work {
	var total server.Work
	for _, e := range servers {
		work := e.Busy(ctx)
		total.Working += work.Working
		total.Waiting += work.Waiting
		total.Subagents += work.Subagents
		total.Held = cmp.Or(total.Held, work.Held)
	}
	return total
}

// holds returns why moving the client to t would cut off work running on the servers of this process that the move stops, in a
// sentence that ends with action, with that work, or empty when nothing holds the move. It first shuts the idle sessions those servers
// keep open on behalf of the window, and only a session busy with a turn, or another client's, holds the move then.
func (j *joiner) holds(ctx context.Context, t *target, action string) (string, server.Work) {
	cut := j.cuts(t.kind)
	if len(cut) == 0 {
		return "", server.Work{}
	}
	work := busy(ctx, cut)
	if held := work.Summary(true, action); held != "" {
		return held, work
	}
	for _, e := range cut {
		if !e.LetGo(ctx, j.c.id) {
			work = busy(ctx, cut)
			return cmp.Or(work.Summary(true, action), "The local server is busy. Wait for it to finish, then "+action+"."), work
		}
	}
	return "", work
}

// beside runs, in this process, the chat apps and scheduled jobs of the settings folder while the client uses t, the folder's server on
// this computer, and that server serves sessions only and leaves them to its clients. It stops them once the client uses another server.
// A runner that cannot start is told as EventNotice, and the client goes on without it.
func (j *joiner) beside(ctx context.Context, t *target, name string) {
	c := j.c
	if t.kind != attached || !t.offers(gateway.SessionsOnlyFeature) {
		j.unrun()
		return
	}
	j.mu.Lock()
	running := j.runner != nil
	j.mu.Unlock()
	if running {
		return
	}
	if err := j.settled(ctx); err != nil {
		return
	}
	opts := j.opts.Server
	opts.Dir, opts.Profile = c.dir, cmp.Or(opts.Profile, name)
	opts.Private, opts.Dedicated, opts.Schedules, opts.Listen = true, false, true, ""
	e, err := kernel.Embed(c.life, embedding(opts, nil))
	if err != nil {
		if c.life.Err() == nil {
			c.out.post(Event{Kind: EventNotice, Err: err, Reach: c.Reach(), Text: "The server of this settings folder serves sessions only, " +
				"and this client could not run the folder's chat apps and scheduled jobs beside it: " + started(err).Error()})
		}
		return
	}
	j.mu.Lock()
	j.runner = e
	j.mu.Unlock()
}

// unrun stops the server that runs the chat apps and scheduled jobs beside a server that serves sessions only, when one runs. The next
// embedded start waits for it to stop (settled).
func (j *joiner) unrun() {
	j.mu.Lock()
	e := j.runner
	j.runner = nil
	if e != nil {
		j.stopping = append(j.stopping, e)
	}
	j.mu.Unlock()
	if e == nil {
		return
	}
	// A client that closed meanwhile stops it in close.
	j.c.spawn(func() {
		if err := e.Stop(); err != nil && j.c.life.Err() == nil {
			j.c.out.post(Event{Kind: EventNotice, Err: err, Reach: j.c.Reach(), Text: "The icebath server that ran this settings folder's " +
				"chat apps and scheduled jobs beside its server did not stop cleanly: " + err.Error()})
		}
	})
}

// saved returns the target of the profile's saved server at link when it answers and keeps the window's profile there, and otherwise
// why it is not used: an *UnreachedError, or what the server answered when it was asked for its profiles.
func (j *joiner) saved(ctx context.Context, name, link string, env func(string) string, again bool) (*target, error) {
	c := j.c
	if err := remote.Reach(ctx, link, env, connectWaited(c.opts.ConnectWait)); err != nil {
		return nil, reached(err)
	}
	t := c.dial(link, env)
	if carried := os.Getenv(config.ServerProfileVariable); carried != "" && !again && j.by == config.ProfileVariable {
		// A client started from the shell of a client on that server works in the profile that client used there.
		c.id.Use(carried)
	}
	if err := c.id.Settle(ctx, t.conn); err != nil {
		c.id.Use(name)
		t.depart(true)()
		return nil, reached(remote.Explain(err, link))
	}
	return t, nil
}

// publishing reports whether the embedded server Connect started publishes the settings folder, so the folder's control channel names
// this process and attaching would reach this process itself.
func (j *joiner) publishing() bool {
	e := j.running()
	return e != nil && e.Publishing()
}

// embedded returns the target of the embedded server Connect runs, starting one with ConnectOptions.Server when none runs. When another
// process holds the settings folder and takes clients, it attaches to that process instead, and after hostTries rounds in which the
// holder let the folder go between the start and the attach, it starts a private server.
func (j *joiner) embedded(ctx context.Context, name string) (*target, error) {
	c := j.c
	if e := j.running(); e != nil {
		if t := c.sw.current(); t != nil && t.kind == inProcess && t.embedded == e {
			return t, nil
		}
		return j.inside(e), nil
	}
	opts := j.opts.Server
	opts.Dir = c.dir
	opts.Profile = cmp.Or(opts.Profile, name)
	private := opts.Private
	for round := 1; ; round++ {
		if err := j.settled(ctx); err != nil {
			return nil, err
		}
		opts.Private = private || round > hostTries
		var this atomic.Pointer[kernel.Embedded]
		e, err := kernel.Embed(c.life, embedding(opts, func(event kernel.Event) { j.heard(&this, event) }))
		_, held := errors.AsType[*kernel.Held](err)
		switch {
		case err == nil:
			this.Store(e)
			j.mu.Lock()
			j.server = e
			j.mu.Unlock()
			return j.inside(e), nil
		case held && round <= hostTries:
			// Another process holds the folder and takes clients now or soon, so the client attaches to it.
			if t, _ := c.attach(ctx, name, false, false); t != nil {
				return t, nil
			}
			if ctx.Err() != nil {
				return nil, context.Cause(ctx)
			}
		default:
			return nil, started(err)
		}
	}
}

// inside returns a target of the embedded server e.
func (j *joiner) inside(e *kernel.Embedded) *target {
	t := newTarget(inProcess, client.InProcess(e.Services, j.c.id), nil)
	t.embedded = e
	return t
}

// settled waits until every embedded server Connect left has stopped, since one server runs in a process at a time.
func (j *joiner) settled(ctx context.Context) error {
	j.mu.Lock()
	stopping := j.stopping
	j.stopping = nil
	j.mu.Unlock()
	for i, e := range stopping {
		select {
		case <-e.Done():
		case <-ctx.Done():
			j.mu.Lock()
			j.stopping = append(j.stopping, stopping[i:]...)
			j.mu.Unlock()
			return context.Cause(ctx)
		}
	}
	return nil
}

// heard is told every event of the embedded server this holds. A standalone server that took the folder over moves the client to it, and
// a server that ended itself while the client used it moves the client to the next server.
func (j *joiner) heard(this *atomic.Pointer[kernel.Embedded], event kernel.Event) {
	switch event.Kind {
	case kernel.EventYielded, kernel.EventStopped:
		j.mu.Lock()
		current := j.server != nil && j.server == this.Load()
		j.mu.Unlock()
		if current {
			j.again(false)
		}
	}
}

// leaving forgets e, the embedded server of a target the client left, so no join uses it again, and keeps it among the servers that stop.
func (j *joiner) leaving(e *kernel.Embedded) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.server == e {
		j.server = nil
	}
	j.stopping = append(j.stopping, e)
}

// left stops the embedded server of a target the client left, once the client stopped using it.
func (j *joiner) left(t *target) {
	if t.kind != inProcess || t.embedded == nil {
		return
	}
	if err := t.embedded.Stop(); err != nil && j.c.life.Err() == nil {
		j.c.out.post(Event{Kind: EventNotice, Err: err, Reach: j.c.Reach(), Text: "The embedded icebath server this client left did not " +
			"stop cleanly: " + err.Error()})
	}
}

// again joins the profile the client joined last once more, in the background: leaving is set when the host the client followed left.
func (j *joiner) again(leaving bool) {
	c := j.c
	c.spawn(func() {
		c.joins.Lock()
		defer c.joins.Unlock()
		if c.life.Err() != nil {
			return
		}
		if leaving {
			j.following = true
		}
		if err := j.join(c.life, j.profile(), true, ""); err != nil && c.life.Err() == nil {
			c.out.post(Event{Kind: EventNotice, Err: err, Reach: c.Reach(), Text: "This client could not move to the server it should use: " +
				err.Error()})
		}
	})
}

// recheck asks the saved server at link whether it answers again, every Recheck while the client uses t, and reports EventAnswers once
// it does.
func (j *joiner) recheck(t *target, link string, env func(string) string) {
	c := j.c
	if !t.once(&t.rechecked) {
		return
	}
	every := cmp.Or(j.opts.Recheck, recheckEvery)
	t.run(func(ctx context.Context) {
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			if remote.Answers(ctx, link, env) != nil {
				continue
			}
			c.mu.Lock()
			if c.sw.current() != t || c.reach.Fell == "" {
				c.mu.Unlock()
				return
			}
			c.reach.Answers = true
			reach := c.reach
			c.mu.Unlock()
			c.out.post(Event{Kind: EventAnswers, Profile: reach.Profile, Reach: reach, Text: "The server at " + reach.Fell + " answers " +
				"again. Move back to it once the sessions this client shows allow."})
			return
		}
	})
}

// watch follows the saved server of the profile named, saved at link when the join read it, and joins again when it changes, so a
// change made by any client of the folder moves this one.
func (j *joiner) watch(name, link string) {
	c := j.c
	if j.followed != nil {
		j.followed()
	}
	ctx, cancel := context.WithCancel(c.life)
	j.followed = cancel
	c.spawn(func() {
		remote.Follow(ctx, c.dir, name, func(address string, err error) {
			if ctx.Err() != nil || err != nil || address == link {
				return
			}
			if j.pending.CompareAndSwap(false, true) {
				j.again(false)
			}
		})
	})
}

// reachFell returns a connection to the server the client fell back from, and what closes it.
func (j *joiner) reachFell(ctx context.Context) (*connect.Client, func(), error) {
	c := j.c
	if j.fellSaved {
		conn, free := client.Dial(j.fell, c.id, j.env(j.profile()))
		return conn, free, nil
	}
	conn, _, release, err := client.Local(ctx, c.dir, c.id)
	if err != nil {
		return nil, nil, err
	}
	return conn, release, nil
}

// close stops the embedded servers Connect runs, and the ones it left that still stop, and returns the stop errors of the ones it ran.
// A server it left whose stop never began, because the client closed first, stops here too.
func (j *joiner) close() error {
	j.mu.Lock()
	e, runner, stopping := j.server, j.runner, j.stopping
	j.server, j.runner, j.stopping = nil, nil, nil
	j.mu.Unlock()
	var errs []error
	for _, ran := range []*kernel.Embedded{e, runner} {
		if ran != nil {
			errs = append(errs, ran.Stop())
		}
	}
	for _, left := range stopping {
		left.Stop()
	}
	return errors.Join(errs...)
}

// Move goes back to the server a client made with Connect fell back from, once Reach.Answers says it answers or the work that held the
// move ended. It refuses with *BlockedError while work runs on a server in this process that the move stops (SwitchBlock), and refuses
// when the server it goes back to does not have every session in open, so no session the program shows is stranded. It returns nil once the client reaches
// that server, and also when the client uses the server it should already. When the server stops answering again before the client got
// there, the client stays where it was and Move returns why, an *UnreachedError for a saved server.
func (c *Client) Move(ctx context.Context, open []Open) error {
	j := c.joiner
	if j == nil {
		return errFixed
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	ctx, stop := c.bound(ctx)
	defer stop()
	c.joins.Lock()
	defer c.joins.Unlock()
	reach := c.Reach()
	if reach.Fell == "" {
		return nil
	}
	kind := attached
	if j.fellSaved {
		kind = dialed
	}
	if block := blocked(busy(ctx, j.cuts(kind))); block != nil {
		return &BlockedError{Block: block, said: block.Summary("move")}
	}
	conn, free, err := j.reachFell(ctx)
	if err != nil {
		return err
	}
	defer free()
	t := &target{kind: attached, address: reach.Fell}
	if j.fellSaved {
		t.kind, t.link = dialed, j.fell
	}
	byProfile := map[string][]string{}
	for _, session := range open {
		byProfile[session.Profile] = append(byProfile[session.Profile], session.ID)
	}
	if len(byProfile) == 0 {
		if err := client.Ping(ctx, conn); err != nil {
			return public(err, t)
		}
	}
	sessions := sessionsv1connect.NewSessionServiceClient(conn)
	for profile, ids := range byProfile {
		listed, err := sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Profile: profile, Ids: ids,
			IncludeArchived: true, IncludeHidden: true, IncludeChildren: true, IncludeEmpty: true, IncludeOwned: true, IncludePinned: true}})
		if connect.CodeOf(err) == connect.CodeNotFound || err == nil && len(listed.GetSessions()) < len(ids) {
			return errors.New("The server at " + reach.Fell + " does not have every session this client shows. Close the sessions it " +
				"lacks, then move.")
		}
		if err != nil {
			return public(err, t)
		}
	}
	if err := j.join(ctx, j.profile(), true, "move"); err != nil {
		return err
	}
	if after := c.Reach(); after.Fell != "" {
		// The server stopped answering again between the look above and the join, which fell back once more.
		if j.unreached != nil {
			return j.unreached
		}
		return errors.New(after.Why)
	}
	return nil
}

// Switch moves the window to profile, and fails without changing anything when it cannot. A client made with Connect runs its rule for
// which server to use again for that profile, so a profile that saved another server moves the client there: Switch refuses with
// *BlockedError when that would cut off work running on the embedded server the client uses (SwitchBlock says so beforehand), and
// returns nil once the client works in profile on the server the rule picks. That server is a fallback when the saved server does not
// answer, which EventFell and Reach.Fell report as they do after Connect. Any other client switches the profile on the server it reaches,
// and refuses a profile that needs another server (NeedsReconnect) or that the server does not have.
func (c *Client) Switch(ctx context.Context, profile string) error {
	if ctx.Err() != nil {
		// A switch the program stopped waiting for changes nothing, also where the server would answer an ended call.
		return context.Cause(ctx)
	}
	ctx, stop := c.bound(ctx)
	defer stop()
	if j := c.joiner; j != nil {
		if !c.settings.has(profile) {
			return errors.New("The settings folder " + c.dir + " has no profile named " + profile + ". Create it before switching to it.")
		}
		c.joins.Lock()
		defer c.joins.Unlock()
		return j.join(ctx, profile, true, "switch")
	}
	if c.NeedsReconnect(profile) {
		return errors.New("Profile " + profile + " uses another server than this client reaches. A client made with Connect follows it " +
			"there.")
	}
	c.joins.Lock()
	defer c.joins.Unlock()
	t := c.sw.current()
	if t == nil {
		return connect.NewError(connect.CodeUnavailable, ErrClosed.Error()).WithCause(ErrClosed)
	}
	if profile != "" {
		listed, err := profilev1connect.NewProfileServiceClient(t.conn).List(ctx, &profilev1.ListRequest{})
		if err != nil {
			return public(err, t)
		}
		if !slices.ContainsFunc(listed.GetProfiles(), func(row *profilev1.Profile) bool { return row.GetName() == profile }) {
			return errors.New("The icebath server at " + cmp.Or(t.address, "this process") + " has no profile named " + profile +
				". Create it there before switching to it.")
		}
	}
	c.id.Use(profile)
	if profile == "" {
		profile = active(ctx, t)
	}
	c.mu.Lock()
	c.reach.Profile = profile
	c.mu.Unlock()
	c.changedProfile()
	return nil
}

// NeedsReconnect reports whether switching the window to profile needs another server than the one the client reaches, from this
// computer's own files and without asking any server: the profile saved a server, a plugin runs it on another computer, or the client
// fell back and the profile may reach the server it should. A client on a profile's saved server switches profiles on that server, and
// a client made with Remote reaches one server only, so for both it is false.
func (c *Client) NeedsReconnect(profile string) bool {
	t := c.sw.current()
	if c.dir == "" || t == nil || t.kind == dialed {
		return false
	}
	saved, err := remote.Read(c.dir, profile)
	if err != nil {
		return false
	}
	if t.kind == attached {
		return saved != "" || c.settings.elsewhere(profile) != ""
	}
	return saved != "" || c.Reach().Fell != ""
}

// SwitchBlock returns the work a Switch of the window to profile would cut off, which Switch refuses with *BlockedError: the work running
// on the servers in this process that a client made with Connect stops when it moves, the embedded server it uses and the one that runs
// the chat apps beside a folder's server that serves sessions only. The switch moves to the server at address, or to the server profile
// saved when address is empty, once that server answers, and to another server of the settings folder on this computer when the
// profile saved none and the embedded server does not publish the folder. It is nil while nothing blocks the switch, and always nil for
// a client that never leaves its server.
func (c *Client) SwitchBlock(ctx context.Context, profile, address string) (*SwitchBlock, error) {
	j := c.joiner
	if j == nil {
		return nil, nil
	}
	if address == "" {
		saved, err := remote.Read(c.dir, profile)
		if err != nil {
			return nil, err
		}
		address = saved
	}
	if address == "" {
		// The switch stays on the embedded server unless another server of the folder takes the clients it would attach to, and it keeps
		// the server that runs the chat apps beside the folder's server it attaches to again.
		own := j.own()
		if own == nil || own.Publishing() {
			return nil, nil
		}
		seen := client.Observe(ctx, c.dir)
		if seen.State != client.StateReady && seen.State != client.StateHosted || seen.Identity.PID == os.Getpid() {
			return nil, nil
		}
		return blocked(own.Busy(ctx)), nil
	}
	block := blocked(busy(ctx, j.cuts(dialed)))
	if block == nil || remote.Reach(ctx, address, j.env(profile), connectWaited(c.opts.ConnectWait)) != nil {
		// Nothing runs, or the switch falls back to the server the client uses, which keeps its work.
		return nil, nil
	}
	return block, nil
}
