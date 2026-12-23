package icebath

import (
	"context"
	"errors"
	"io"
	"io/fs"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/kernel"
)

// ErrRunning refuses a second icebath server in a process that runs one already, embedded or standalone. Stop that server first.
var ErrRunning = kernel.ErrRunning

// ErrRestart is why an embedded server stopped when it was asked to restart, by /restart or by an update: the program that runs it
// starts it again, and EventStopped carries Restart.
var ErrRestart = kernel.ErrRestart

// ServerOptions say how a program runs an icebath server inside its own process.
type ServerOptions struct {
	// Dir is the settings folder. Empty takes ICEBATH_HOME, or the icebath folder in the user config folder
	Dir string
	// Profile is the profile the server starts on. Empty lets ICEBATH_PROFILE or the settings folder decide
	Profile string
	// Private keeps the server to the clients in this program: it opens neither a control channel nor a port, and never runs voice mode
	// on this computer's microphone and speakers, which a server that serves the folder runs when the voice.here settings turn it on
	Private bool
	// Dedicated keeps the settings folder like a standalone server: it listens at Listen, or at the server.address setting, with the
	// server password, takes the folder over from a program that publishes it, and gives it to no other server. ICEBATH_SERVER_TOKEN in
	// the program's environment gives every server it starts, dedicated or publishing, the password in place of the saved one, and the
	// server leaves the variable where it is
	Dedicated bool
	// Schedules runs the chat apps and scheduled jobs of the settings folder beside the folder's server, which serves sessions only (the
	// lifecycle setting Sessions only) and leaves them to its clients. Such a server is private and takes them whatever the folder's
	// sessions-only setting says, while the program works with the folder's server through Local. Each profile's schedules run in one
	// process at a time, so beside a server that runs its own it runs none. Connect starts one on its own while it attaches to a server
	// that serves sessions only
	Schedules bool
	// Listen is the address the server listens at for the other clients on this computer. Empty takes a free loopback port, or the
	// server.address setting when Dedicated. A server that cannot listen at an address given here does not start. A private server
	// listens nowhere
	Listen string
	// Logs receives what a standalone server writes to standard error: its console log records, the line that says where it serves and
	// the lines a refused start writes. Nil sends them nowhere, never to the program's standard error. It is written from several
	// goroutines
	Logs io.Writer
	// Locales are the translation catalogs the program bundles for its own words, which the server's languages serve beside their own: a
	// filesystem with a locales folder at its root, laid out like the host catalogs (locales/domains.yaml beside
	// locales/<id>/<domain>.yaml)
	Locales fs.FS
	// Shed is asked to release the memory the program can when the process approaches its memory limit, and all it can at the last
	// threshold. It runs on the memory watch and must not wait for the server to stop
	Shed func(all bool)
	// Events receives the server's events in order, one at a time, from one goroutine, and must return quickly
	Events func(Event)
}

// embedding returns opts in the form the kernel takes, with heard told every event before the program hears it.
func embedding(opts ServerOptions, heard func(kernel.Event)) kernel.Embedding {
	embedded := kernel.Embedding{Dir: opts.Dir, Profile: opts.Profile, Private: opts.Private, Dedicated: opts.Dedicated,
		Schedules: opts.Schedules, Listen: opts.Listen, Logs: opts.Logs, Locales: opts.Locales, Shed: opts.Shed}
	if heard != nil || opts.Events != nil {
		embedded.Events = func(event kernel.Event) {
			if heard != nil {
				heard(event)
			}
			if opts.Events != nil {
				opts.Events(served(event))
			}
		}
	}
	return embedded
}

// HeldError refuses a start because another process holds the settings folder and takes clients now or soon. The program attaches to
// it with Local or Connect instead of serving the folder a second time.
type HeldError struct {
	// Observation is what the start saw when it looked at the process that holds the folder
	Observation Observation
	said        string
}

// Error says which process holds the folder and what to do, in sentences.
func (h *HeldError) Error() string {
	return h.said
}

// started returns the public form of the error a refused start returned.
func started(err error) error {
	if held, ok := errors.AsType[*kernel.Held](err); ok {
		return &HeldError{Observation: observed(held.Observation), said: held.Error()}
	}
	return err
}

// Server is an icebath server that runs inside the process that started it.
type Server struct {
	e *kernel.Embedded
}

// Start starts an icebath server for a settings folder inside this process. It returns once the server answers the program's own clients
// and, unless Private, has settled its place in the folder: it publishes the folder to the other clients on this computer, keeps it as a
// dedicated server, or serves its own sessions unshared and says why with EventUnshared. When another process holds the folder and
// takes clients now or soon, Start fails with *HeldError, and the program attaches to that process instead. It fails with ErrRunning
// while another icebath server runs in this process.
//
// The server stops when ctx ends or Stop runs, and when it ends itself, which Done, Err and EventStopped report. It leaves the process
// unchanged (see the package comment).
func Start(ctx context.Context, opts ServerOptions) (*Server, error) {
	e, err := kernel.Embed(ctx, embedding(opts, nil))
	if err != nil {
		return nil, started(err)
	}
	return &Server{e: e}, nil
}

// Client returns a client for the server through this process, with the standing the program has itself: every guard on the server lets
// it act as the user at this computer. It says hello, resolves the language and starts answering the server's asks for the client's own
// checks and sections before it returns, so the program's first doctor run and status report include them. Left is closed once the
// server stopped.
//
// ctx bounds the hello only: the client lives until Close.
func (s *Server) Client(ctx context.Context, opts ClientOptions) (*Client, error) {
	c := newClient(opts, s.e.Dir())
	t := newTarget(inProcess, client.InProcess(s.e.Services, c.id), nil)
	t.embedded = s.e
	if err := c.enter(ctx, t, Reach{Profile: c.id.Profile()}, "This client uses the icebath server inside this program.", true); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Dir returns the settings folder the server serves.
func (s *Server) Dir() string {
	return s.e.Dir()
}

// Address returns where the server listens for the other clients on this computer: its publication, a dedicated server's listener, or
// the listener a standalone server took over while this server still serves the clients attached to it. A private server has none, and
// it is empty while the server listens nowhere.
func (s *Server) Address() string {
	return s.e.Address()
}

// Publishing reports whether the settings folder's control channel points at this server now, so the other clients on this computer
// attach to it.
func (s *Server) Publishing() bool {
	return s.e.Publishing()
}

// Busy returns the work in progress on the server that a stop or a move would cut off, nil while the server is idle.
func (s *Server) Busy(ctx context.Context) *SwitchBlock {
	return blocked(s.e.Busy(ctx))
}

// Done is closed once the server stopped: after Stop, after the context Start was given ended, or after the server ended itself.
func (s *Server) Done() <-chan struct{} {
	return s.e.Done()
}

// Err returns, once Done is closed, why the server stopped: nil after a stop the program asked for, and otherwise what ended it, such as
// a listener that failed, the memory watch, another process's request or a restart (ErrRestart), joined with the errors its teardown
// met. It returns nil while the server runs.
func (s *Server) Err() error {
	return s.e.Err()
}

// Stop stops the server, runs its teardown in shutdown order and returns Err. It is safe to call more than once, from any goroutine,
// from an Events receiver, and after the context Start was given ended.
func (s *Server) Stop() error {
	return s.e.Stop()
}
