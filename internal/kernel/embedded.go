package kernel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/diagnostics"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/languages"
	"github.com/lotekrelay/icebath/v2/internal/launch"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/update"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
)

// letGoWait bounds how long LetGo waits for the sessions another client still watches.
const letGoWait = 5 * time.Second

// ErrRestart is why an embedded server stopped when it was asked to restart, by /restart or by an update: the program that runs it
// starts it again.
var ErrRestart = errors.New("icebath stopped this server for a restart. Start it again to go on serving.")

// errStopped is the stop cause when the program that runs an embedded server stops it.
var errStopped = errors.New("The program that runs this icebath server stopped it.")

// errEnded is the stop cause when an embedded server ends itself: the memory watch, an uninstall, an update or another process asked
// it to.
var errEnded = errors.New("icebath stopped this server itself.")

// errListening is the stop cause when a dedicated server stops listening while nothing stopped it.
var errListening = errors.New("The icebath server stopped listening for its clients.")

// errChoice refuses an embedding that asks for a private and a dedicated server at once.
var errChoice = errors.New("A private icebath server opens no port, so it cannot also keep the settings folder as a dedicated server. " +
	"Ask for one of the two.")

// errBeside refuses an embedding that asks for a dedicated server that runs the schedules beside the folder's server.
var errBeside = errors.New("An icebath server that runs the chat apps and scheduled jobs beside the settings folder's server opens no " +
	"port, so it cannot also keep the folder as a dedicated server. Ask for one of the two.")

// Held refuses an embedded start because another process holds the settings folder and takes clients now or soon. The program attaches
// a client to that process instead of serving the folder a second time.
type Held struct {
	// Observation is what the start saw of the process that holds the folder.
	Observation client.Observation
}

func (h *Held) Error() string {
	holder := "Another icebath process"
	if pid := h.Observation.Identity.PID; pid > 0 {
		holder = "The icebath process " + strconv.Itoa(pid)
	}
	return holder + " holds this settings folder and takes its clients, so this program started no server of its own for it. " +
		"Attach a client to that process instead."
}

// Unwrap returns server.ErrControlConflict, the conflict the start met.
func (h *Held) Unwrap() error {
	return server.ErrControlConflict
}

// Embedding is how a program starts an icebath server inside its own process.
type Embedding struct {
	// Dir is the settings folder, empty for ICEBATH_HOME or the icebath folder in the user's config folder
	Dir string
	// Profile the server starts on, empty to let ICEBATH_PROFILE or the settings folder decide
	Profile string
	// Private opens no control channel and no port: only the clients of this program reach the server
	Private bool
	// Dedicated keeps the settings folder as a standalone server does: it listens at Listen, or at server.address, with the server
	// password, takes the folder over from a program that publishes it, and never hands it over to another server
	Dedicated bool
	// Schedules runs the chat apps and scheduled jobs of the settings folder beside the folder's server, which serves sessions only and
	// leaves them to its clients. The server is private and takes them whatever the folder's sessions-only setting says. A profile's
	// schedules run in one process at a time, so a server that runs its own keeps them
	Schedules bool
	// Listen is the address the server listens at for the other clients of this computer, empty for a free loopback port, or
	// server.address when Dedicated. A server that cannot listen at an address named here does not start. A private server listens
	// nowhere
	Listen string
	// Logs receives what a standalone server writes to standard error: its console log records, the line that says where it serves and
	// the lines of a refused start. Nil sends them nowhere. It is written from several goroutines
	Logs io.Writer
	// Locales holds the translation catalogs the program bundles for its own words: a filesystem with a locales folder at its root, laid
	// out like the host catalogs (locales/domains.yaml beside locales/<id>/<domain>.yaml)
	Locales fs.FS
	// Shed is asked to release the memory the program can when the process approaches its memory limit, all of it at the last
	// threshold. It runs on the memory watch and must not wait for the server to stop
	Shed func(all bool)
	// Events receives the events of the server in order, one at a time, from one goroutine, and must return quickly
	Events func(Event)
}

// Embedded is an icebath server that runs inside the process of the program that started it with Embed.
type Embedded struct {
	p   *Program
	dir string
	// private, dedicated, schedules and listen are what the program asked for (Embedding)
	private, dedicated, schedules bool
	listen                        string
	// logs receives the lines a standalone server prints, nil for nowhere
	logs io.Writer
	// sessionsOnly is set when the settings make this a sessions-only server, which claims no schedules
	sessionsOnly bool
	// parent is the context the program started the server with, life the server's own, and end ends life with a cause
	parent, life context.Context
	end          context.CancelCauseFunc
	out          *outbox
	// share is this server's place among the processes of its settings folder (host.go)
	share sharing
	here  *install.Presence
	// served is closed once Serve of a dedicated server returned, nil for any other server
	served chan struct{}
	// unnamed, quiet and aside undo what the start changed for the run: the presence entry following the active profile, the quiet
	// console of the logs, and the writer console records go to
	unnamed, quiet, aside func()
	// work counts the goroutines the start began beside the hosts, which end with life
	work sync.WaitGroup
	// finished runs the teardown once, and done is closed after it with err set
	finished sync.Once
	done     chan struct{}
	err      error
	// restart is set when the server stopped so that its program starts it again
	restart bool
}

// Embed starts an icebath server for a settings folder inside the calling program's process. It returns once the server answers the
// program's own clients and, unless Private, has settled its place in the folder: it publishes the folder to the other programs of this
// computer, keeps it as a dedicated server, or serves its own sessions unshared and says why with an EventUnshared. When another process
// holds the folder and takes clients now or soon, Embed stops what it started and returns *Held, and the program attaches a client to that
// process instead.
//
// The server leaves the process as it found it: it handles no signal, ends no process, sets no exit status, changes neither the
// environment nor the working folder, writes nothing to the standard streams, raises no resource limit, keeps the process title, tells
// no service manager anything and leaves the default HTTP transport and the name resolver alone. Two things are shared by design: the
// package-level logger every icebath package logs through, whose records go to the logs folder of the settings folder and to Logs, and
// the Go runtime's crash output, which is written to that logs folder too. That logger routes one settings folder, so one server runs in
// a process at a time, the standalone one included (ErrRunning).
//
// The server stops when ctx ends or Stop runs, and when it ends itself, which Done, Err and EventStopped report.
func Embed(ctx context.Context, opts Embedding) (*Embedded, error) {
	if opts.Private && opts.Dedicated {
		return nil, errChoice
	}
	if opts.Schedules && opts.Dedicated {
		return nil, errBeside
	}
	dir, picked, by, err := folder(opts)
	if err != nil {
		return nil, err
	}
	// The facts about the account the process runs as are read, and nothing about the account is prepared or switched.
	boot, err := profile.Booted(false)
	if err != nil {
		return nil, err
	}
	if !occupied.CompareAndSwap(false, true) {
		return nil, ErrRunning
	}
	// From here the guard is released once the server fully stopped (finish).
	life, end := context.WithCancelCause(ctx)
	e := &Embedded{dir: dir, private: opts.Private || opts.Schedules, dedicated: opts.Dedicated, schedules: opts.Schedules,
		listen: strings.TrimSpace(opts.Listen), logs: opts.Logs, parent: ctx, end: end, out: newOutbox(opts.Events), unnamed: func() {},
		done: make(chan struct{})}
	if e.private {
		e.listen = ""
	}
	// The server's context carries no startup watchdog, so nothing in it ends the process when a start stalls.
	e.life = launch.WithStartup(life, nil)
	e.compose(opts)
	if err := e.start(boot, picked, by); err != nil {
		e.end(err)
		e.finish(err)
		return nil, e.err
	}
	go func() {
		<-e.life.Done()
		e.finish(nil)
	}()
	return e, nil
}

// folder resolves the settings folder and the profile an embedded start opens. It reads the environment, as a standalone start does,
// only for what opts leaves empty.
func folder(opts Embedding) (dir, picked, by string, err error) {
	dir, picked = opts.Dir, strings.TrimSpace(opts.Profile)
	pinned := ""
	if dir == "" {
		if dir, pinned, err = profile.Home(); err != nil {
			return "", "", "", err
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", "", "", fmt.Errorf("icebath cannot tell where the settings folder %s is: %w.", dir, err)
	}
	dir = abs
	if picked == "" {
		picked, by = profile.Chosen(pinned)
	}
	if opts.Dir == "" {
		name := picked
		if name == "" {
			name = profile.Opening(dir)
		}
		if name != "" {
			if sudo := profile.SudoHome(dir, name); sudo != "" {
				dir, picked = sudo, name
			}
		}
	}
	return dir, picked, by, nil
}

// compose builds the server and hands it what the program brings before anything starts: where its console records go, its catalogs,
// its memory shedding and the events it hears.
func (e *Embedded) compose(opts Embedding) {
	// Console log records go where the program asked from the first record on, never to the program's standard error.
	console := opts.Logs
	if console == nil {
		console = io.Discard
	}
	e.aside = logx.Aside(console)
	p := Compose(e.life, func() { e.end(errEnded) }, config.New(e.dir))
	e.p = p
	p.events = e.out
	e.quiet = func() {}
	if opts.Logs == nil {
		// The console stays quiet: the standard error of the program that runs this server is that program's own.
		e.quiet = p.lg.Quiet()
	}
	// The warnings of the settings, the profiles and the logs reach the notices and this program from the start.
	p.hear()
	p.Server.Embed(e.listen)
	if opts.Locales != nil {
		// Carrying gives the languages registry the catalogs the program bundles for its own words.
		p.Registries.Languages.Register(languages.Carrying(opts.Locales))
	}
	// Memory pressure asks the program to release what it can as well, and tells it so.
	p.di.Shedding(func(all bool) {
		if opts.Shed != nil {
			opts.Shed(all)
		}
		text := "This process approaches its memory limit, so icebath cleared its caches and asks this program to release what it can."
		if all {
			text = "This process reached its memory limit, so icebath cleared every cache it holds and stops this server unless memory " +
				"comes back."
		}
		e.out.post(Event{Kind: EventShed, All: all, Text: text})
	})
}

// start takes the steps of a standalone start that an embedded server takes, in the same order, and settles the server's place in the
// settings folder. The steps that would change the process are left out: the readiness and start time of a service manager, the job
// object, the exit, shutdown, startup and liveness watchdogs, the account switch, the runtime folder, the resource limits, the process
// title, the subreaper, the stack dumps on a signal, the restart-loop backoff, the stop settled with a service manager and the exit
// status.
func (e *Embedded) start(boot profile.Boot, picked, by string) error {
	p, ctx := e.p, e.life
	// The gateway counts this server's stop in the notice loop chain, also when the start fails before the server registers.
	p.gw.Serves()
	p.lg.Embeds()
	// The profiles host keeps what the process found out about its account for the doctor and the status report.
	p.pr.Keep(boot)
	if boot.Marked {
		p.Config.Seed(boot.Defaults, profile.Default)
	}
	if err := p.record(e.dir, running.AsEmbedded, picked); err != nil {
		return err
	}
	// The IPv4 preference applies before this server makes its first outbound connection, which loading a profile from remote settings
	// can make.
	p.nw.Start()
	if err := e.load(ctx, picked, by); err != nil {
		return err
	}
	p.lg.Open()
	p.di.Start()
	p.mo.As(install.Embedded)
	// The presence entry names no supervisor: no update restarts the program through the service manager that may run it. A dedicated
	// server says so in it, which lets it take the folder over from a program that publishes it, as the icebath program does.
	e.here, e.unnamed = p.present(install.Announce{Purpose: install.Embedded, Settings: e.dir, Dedicated: e.dedicated})
	p.fr.Follow(ctx)
	p.pr.Activate(ctx)
	// The tasks an install leaves to the server run once the profile is loaded. A program with an embedded server owes none, which Start
	// knows itself (install.Standalone): it links nothing to the host program and edits no shell startup file for it.
	p.sh.Start()
	p.di.Activate()
	p.lg.Upkeep()
	// The terminal host prunes the scratch folder of every profile while the server runs.
	p.tm.Upkeep()
	p.nw.Follow()
	// Updates tell this program what they need of it, and none ends the process.
	p.up.Attend(e.here)
	e.work.Go(func() { e.updates(ctx) })
	p.fr.Unattended(ctx)
	return e.serve(ctx)
}

// load opens the settings folder on the profile picked. What the load writes where a standalone server writes standard error goes to the
// program's log writer, and a start the load refuses is said in the error it returns.
func (e *Embedded) load(ctx context.Context, picked, by string) error {
	var refused strings.Builder
	var warn io.Writer = &refused
	if e.logs != nil {
		warn = io.MultiWriter(&refused, e.logs)
	}
	err := e.p.pr.Load(ctx, picked, by, warn)
	if err == nil || err.Error() != "" {
		return err
	}
	text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(refused.String()), "✗"))
	if text == "" {
		text = "icebath could not open the settings folder " + e.dir + "."
	}
	return &refusal{text: text, err: err}
}

// refusal is a start the profile load refused, said in the words the load wrote out instead of returning them.
type refusal struct {
	text string
	err  error
}

func (r *refusal) Error() string {
	return r.text
}

// Unwrap returns the error the load returned.
func (r *refusal) Unwrap() error {
	return r.err
}

// serve starts every service of the embedded server and settles its place in the settings folder: a private server publishes nothing, a
// dedicated one keeps the folder as a standalone server does, and any other publishes it unless another process holds it.
func (e *Embedded) serve(ctx context.Context) error {
	p := e.p
	log.Info().Str("profile", p.Config.Profile()).Str("settings", p.Config.Dir()).Msg("Starting the embedded icebath server")
	p.sc.Serve(p.Server.Notices)
	// The server tells its own notices, so the offer to import another agent's setup appears there.
	p.mg.Start(ctx)
	if e.schedules {
		// The folder's sessions-only setting is for the server that serves the sessions, which leaves the chat apps to this one.
		p.gw.SessionsOnly(false)
	} else {
		e.sessionsOnly = p.sessionsOnly()
	}
	// No schedule is claimed before the server settled its place in the folder, since another process may run them.
	p.rn.Schedules(false)
	// Voice mode on this computer belongs to the server that serves the settings folder: a published or dedicated server runs it when
	// the settings ask, which opens this computer's microphone and speakers in the program's process, and a file lock keeps it to one
	// process of the computer. A private server, and one that runs the chat apps beside the folder's server, never opens them.
	p.open(ctx, !e.private)
	switch {
	case e.schedules:
		// Each profile's schedule lock decides which process runs its schedules, so a host that runs them itself keeps them.
		p.rn.Schedules(true)
		return nil
	case e.private:
		e.localSchedules(ctx)
		return nil
	case e.dedicated:
		return e.dedicate(ctx)
	}
	return e.settle(ctx)
}

// dedicate serves the settings folder as a standalone server does, on its control channel and its listener, taking it over from a
// program that publishes it and never handing it over. It returns once the server listens, or *Held when another process keeps the
// folder.
func (e *Embedded) dedicate(ctx context.Context) error {
	p := e.p
	e.served = make(chan struct{})
	returned := make(chan error, 1)
	go func() {
		defer close(e.served)
		returned <- p.Server.Serve(ctx)
	}()
	select {
	case <-p.Server.Listening():
	case err := <-returned:
		if errors.Is(err, server.ErrControlConflict) {
			return &Held{Observation: client.Observe(ctx, e.dir)}
		}
		if err == nil {
			err = context.Cause(ctx)
		}
		return err
	}
	// A listener that fails from here on, while nothing stopped the server, ends it with its error.
	e.work.Go(func() {
		select {
		case err := <-returned:
			if ctx.Err() == nil {
				if err == nil {
					err = errListening
				}
				e.end(err)
			}
		case <-ctx.Done():
		}
	})
	p.rn.Schedules(!e.sessionsOnly)
	address := e.Address()
	e.published(EventPublished, address, "This program serves the sessions of this settings folder at "+address+" for the other clients "+
		"of this computer, as the folder's dedicated icebath server.")
	return nil
}

// updates tells the program about the updates of icebath on this computer until ctx ends: a newer version found, an update another
// process runs, and an update that finished, or failed, here.
func (e *Embedded) updates(ctx context.Context) {
	for event := range e.p.up.Follow(ctx) {
		switch event.Kind {
		case update.Offered, update.Failed:
			e.out.post(Event{Kind: EventUpdate, Version: event.Version, Text: said(event.Text)})
		case update.Done:
			e.out.post(Event{Kind: EventUpdate, Version: event.Version, Text: said(event.Text), Restart: true})
		case update.Heard:
			// An update another process finished tells this program to restart onto the new version, and never stops it.
			told, _ := e.here.Heard()
			e.out.post(Event{Kind: EventUpdate, Version: event.Version, Text: said(event.Text),
				Restart: told.Reason == install.Updating && told.Done && !told.Off && told.Want == install.Notice})
		}
	}
}

// announce writes where the server serves to the program's log writer: the line a standalone server prints to standard error.
func (e *Embedded) announce(address string) {
	if e.logs != nil && address != "" {
		fmt.Fprintln(e.logs, "icebath serving at "+address+".")
	}
}

// finish tears the server down once and reports how it ended: failed is the error of a start that did not complete, nil for a server
// that ran.
func (e *Embedded) finish(failed error) {
	e.finished.Do(func() {
		left := e.teardown()
		if failed != nil {
			e.err = errors.Join(failed, left)
		} else {
			e.err = errors.Join(e.why(left), left)
		}
		event := Event{Kind: EventStopped, Err: e.err, Restart: e.restart, Text: "The icebath server stopped."}
		if e.err != nil {
			event.Text = said(e.err.Error())
		}
		e.out.last(event)
		occupied.Store(false)
		close(e.done)
	})
}

// why returns why a server that ran stopped when it ended itself, given what its teardown left, and nil when its program stopped it.
func (e *Embedded) why(left error) error {
	cause := context.Cause(e.life)
	switch {
	case e.p.exitCode.Load() == launch.RestartExit:
		// An update or /restart restarts this server through the program that runs it.
		e.restart = true
		return ErrRestart
	case errors.Is(cause, errEnded):
		if ended := e.here.Ended(); ended != "" {
			return errors.New(ended)
		}
		if _, memory := errors.AsType[*diagnostics.Ended](left); memory {
			return nil
		}
		return errEnded
	case errors.Is(cause, errStopped), e.parent.Err() != nil:
		return nil
	}
	return cause
}

// teardown releases the server in the shutdown order of a standalone server: the clients attached to its publication hear it leaves and
// are drained while the stores, settings and logs are open, then every host stops, then the process record closes, then the control
// channel, and the presence entry last. Nothing in it ends the process: a teardown that takes longer than the shutdown leash is logged.
func (e *Embedded) teardown() error {
	p := e.p
	if leash := p.di.Leash(); leash > 0 {
		stuck := time.AfterFunc(leash, func() {
			log.Warn().Str("leash", leash.String()).Msg("Stopping the embedded icebath server takes longer than its shutdown leash, and " +
				"nothing ends the program that runs it")
		})
		defer stuck.Stop()
	}
	e.leaveHost()
	release := e.unhost()
	if e.served != nil {
		<-e.served
	}
	e.work.Wait()
	e.unnamed()
	stopped, unrecorded := p.Stop(), p.self.Close()
	release()
	left := errors.Join(stopped, e.here.Close(), unrecorded)
	// A self-test of file notifications still running would leave its folder in the temporary folder if the program ended now, so it
	// ends with the server, and the next server runs it again.
	fsx.EndWatchProof()
	e.quiet()
	// The process logger is left as a program finds it before any server started: nothing it logs from here reaches a console.
	logx.Show(zerolog.Disabled)
	logx.SetLevel(zerolog.TraceLevel)
	e.aside()
	return left
}

// Services returns the Connect services of the server, which the program's own clients reach in process (client.InProcess).
func (e *Embedded) Services() *connect.Server {
	return e.p.Server.Services()
}

// Dir returns the settings folder the server serves.
func (e *Embedded) Dir() string {
	return e.dir
}

// Address returns where the server listens for the other clients of this computer: its publication's listener, the listener of a
// dedicated server, or the listener of a publication a standalone server took over while it still serves the clients attached to it.
// It is empty for a private server and while the server listens nowhere.
func (e *Embedded) Address() string {
	at, _ := e.p.Server.Serving()
	return at
}

// Publishing reports whether the settings folder's control channel names this server now, so the other clients of this computer attach
// to it: a dedicated server while it listens, and any other while it publishes the folder.
func (e *Embedded) Publishing() bool {
	if e.dedicated {
		return e.Address() != ""
	}
	return e.hosts()
}

// Busy returns the work in progress on the server: running and waiting sessions, subagents and what holds a profile.
func (e *Embedded) Busy(ctx context.Context) server.Work {
	return e.p.Server.Busy(ctx)
}

// LetGo shuts, on behalf of id, the idle sessions this server keeps open, before the program moves its client to another server. It
// waits up to five seconds for the sessions another client still watches, on the server's own reports of them, and reports false when one
// of them is busy, which a move would cut off.
func (e *Embedded) LetGo(ctx context.Context, id *client.Identity) bool {
	own := agentv1connect.NewAgentServiceClient(client.InProcess(e.p.Server.Services, id))
	watch, stop := context.WithTimeout(ctx, letGoWait)
	defer stop()
	ongoing, err := own.Ongoing(watch, &agentv1.OngoingRequest{})
	if err != nil {
		return true
	}
	defer ongoing.Close()
	for {
		// The server reports its sessions again whenever one of them changes, such as when its last watcher leaves.
		listed, err := ongoing.Receive()
		if err != nil {
			return true
		}
		watched := false
		for _, session := range listed.GetSessions() {
			_, err := own.Shut(ctx, &agentv1.ShutRequest{SessionId: session.GetSessionId(), Profile: session.GetProfile(), Idle: true})
			switch connect.CodeOf(err) {
			case connect.CodeFailedPrecondition:
				watched = true
			case connect.CodeAborted:
				return false
			}
		}
		if !watched {
			return true
		}
	}
}

// AwaitDoctor waits until the client window has an open doctor ask stream on this server, or ctx ends, so a window that just opened its
// stream in process has its own checks in the next doctor run.
func (e *Embedded) AwaitDoctor(ctx context.Context, window string) error {
	return e.p.awaitDoctor(ctx, window)
}

// AwaitStatus waits until the client window has an open status ask stream on this server, or ctx ends, so a window that just opened its
// stream in process has its own sections in the next status report.
func (e *Embedded) AwaitStatus(ctx context.Context, window string) error {
	return e.p.awaitStatus(ctx, window)
}

// Done is closed once the server stopped: after Stop, after the context Embed was given ended, or after the server ended itself.
func (e *Embedded) Done() <-chan struct{} {
	return e.done
}

// Err returns, once Done is closed, why the server stopped: nil after a stop the program asked for, and otherwise what ended it, such as a
// listener that failed, the memory watch, a request of another process or a restart (ErrRestart), joined with what failed in its
// teardown. It returns nil while the server runs.
func (e *Embedded) Err() error {
	select {
	case <-e.done:
		return e.err
	default:
		return nil
	}
}

// Stop stops the server, runs its teardown in shutdown order and returns Err. It is safe to call more than once, from any goroutine,
// from an Events receiver, and after the context Embed was given ended.
func (e *Embedded) Stop() error {
	e.end(errStopped)
	<-e.done
	return e.err
}
