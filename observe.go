package icebath

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/remote"
	"github.com/lotekrelay/icebath/v2/internal/server"
)

// The states a client observes for a settings folder's server (Observation.State).
const (
	// StateAbsent says that no server serves the folder.
	StateAbsent = client.StateAbsent
	// StateStarting says a server holds the folder and is starting, or its control channel did not answer in time.
	StateStarting = client.StateStarting
	// StateReady says a standalone server serves the folder and takes clients.
	StateReady = client.StateReady
	// StateDraining says the folder's server is stopping.
	StateDraining = client.StateDraining
	// StateIncompatible says the folder's server speaks another control protocol than this build.
	StateIncompatible = client.StateIncompatible
	// StateInaccessible says a server serves the folder out of this process's reach: another account, an elevated server, an address
	// that is not on this computer, or a control channel others could tamper with.
	StateInaccessible = client.StateInaccessible
	// StateConflict says something that is not this folder's server answers its control channel.
	StateConflict = client.StateConflict
	// StateHosted says that a program hosts the folder's sessions with an embedded server. A client attaches to it as to a ready server.
	StateHosted = client.StateHosted
)

// The actions a client takes for an observation (Observation.Next, Verdict.Action).
const (
	// ActAttach connects to the ready server.
	ActAttach = client.ActAttach
	// ActWaitOwner waits for a starting or stopping server to settle.
	ActWaitOwner = client.ActWaitOwner
	// ActRejectVersion, ActRejectAccess and ActRejectConflict give up with the observation's reason.
	ActRejectVersion  = client.ActRejectVersion
	ActRejectAccess   = client.ActRejectAccess
	ActRejectConflict = client.ActRejectConflict
	// ActWaitUpdate waits for an update in progress to finish before anything starts.
	ActWaitUpdate = client.ActWaitUpdate
	// ActWaitService waits for the service manager, which is starting the folder's server already.
	ActWaitService = client.ActWaitService
	// ActStartService asks the service manager to start the folder's installed server service.
	ActStartService = client.ActStartService
	// ActServeHere serves the folder in this process: no service is installed, and icebath never starts its own program.
	ActServeHere = client.ActServeHere
)

// The reasons an observation gives for a state that is not ready (Observation.Reason). A service that cannot be used gives its own code.
const (
	// ReasonUnpublished says the server holds the folder but has not opened its control channel yet.
	ReasonUnpublished = client.ReasonUnpublished
	// ReasonControlTimeout says the control channel did not answer in time.
	ReasonControlTimeout = client.ReasonControlTimeout
	// ReasonProtocol says the server speaks another control protocol.
	ReasonProtocol = client.ReasonProtocol
	// ReasonFolder says another folder's server answers this folder's control channel.
	ReasonFolder = client.ReasonFolder
	// ReasonIdentity, ReasonState, ReasonSupervisor and ReasonAddress say the server left out its instance, or gave an unknown state, an
	// unknown supervisor or an address that is not on this computer.
	ReasonIdentity   = client.ReasonIdentity
	ReasonState      = client.ReasonState
	ReasonSupervisor = client.ReasonSupervisor
	ReasonAddress    = client.ReasonAddress
	// ReasonPeer says something that is not an icebath server answers the control channel.
	ReasonPeer = client.ReasonPeer
	// ReasonAuthorization says the server belongs to another account.
	ReasonAuthorization = client.ReasonAuthorization
	// ReasonServiceStopping says the installed service is stopping.
	ReasonServiceStopping = client.ReasonServiceStopping
	// ReasonDeadline says the server did not become ready before the wait ended.
	ReasonDeadline = client.ReasonDeadline
	// ReasonUpdate says an update to this installation was still in progress when the wait ended.
	ReasonUpdate = client.ReasonUpdate
	// ReasonTicket says the ready server did not give a ticket: it went away or refused the grant.
	ReasonTicket = client.ReasonTicket
	// ReasonElsewhere says a plugin runs the profile on another computer.
	ReasonElsewhere = client.ReasonElsewhere
)

// ServerIdentity is what a settings folder's server says about itself over the folder's private control channel.
type ServerIdentity struct {
	// Protocol is the control protocol the server speaks
	Protocol int
	// Instance is a random ID the server picked when it started
	Instance string
	// PID is the process that runs the server
	PID int
	// State is starting, ready or draining
	State string
	// Version and Commit are the icebath build the server runs
	Version, Commit string
	// Folder is the hash of the settings folder the server serves
	Folder string
	// Address is where the server listens for the clients on this computer
	Address string
	// Since is when the server started to listen
	Since time.Time
	// Supervisor is the kind of service manager that runs the server, empty when it runs under none
	Supervisor string
	// Profiles are the profiles the server serves
	Profiles []string
	// Embedded is set when a program hosts the folder with an embedded server
	Embedded bool
}

// Service is the operating system service installed to run a settings folder's server.
type Service struct {
	// Kind is the service manager: systemd, launchd, a Windows service, runit, s6 or a scheduled task. Empty when no service is installed
	Kind string
	// Name and Scope are what the service manager knows the service by, such as the unit and user or system for systemd
	Name, Scope string
	// File is the definition file, empty where the service manager keeps the definition itself
	File string
	// Program is the program the definition starts, and Folder the settings folder that program serves
	Program, Folder string
	// Account is the account the service runs as, empty when it runs as this process's account
	Account string
	// State is stopped, starting, running, stopping or failed
	State string
	// Enabled says the service manager starts the service at sign-in or boot, Lingers that it keeps running while nobody is signed in,
	// Manual that it starts only when asked, and Owned that icebath wrote the definition
	Enabled, Lingers, Manual, Owned bool
}

// Observation is what a client knows about a settings folder's server before it decides how to reach one.
type Observation struct {
	// State is one of the State constants
	State string
	// Reason is a short stable code for a state that is not ready, empty when there is nothing to name
	Reason string
	// Service is the folder's installed service, with an empty Kind when none is installed
	Service Service
	// ServiceMayStart says the service manager is starting the service right now
	ServiceMayStart bool
	// UpdatePaused says an update to this installation is in progress, which pauses starting anything
	UpdatePaused bool
	// Server is what the server said about itself, when it answered
	Server ServerIdentity
	// Why explains a reject or wait state, or says which program hosts the folder, in a sentence
	Why error
	// seen is the observation in the form the client mechanics take
	seen client.Observation
}

// Outdated reports whether the server that answered runs another build than this process, which a server that outlived an update does
// until it is restarted.
func (o Observation) Outdated() bool {
	return o.seen.Outdated()
}

// Older reports whether the server speaks an older control protocol than this process: a server an older icebath left running. Ensure
// with Retire set stops such a server so a current one can serve the folder. An older client never stops a newer server.
func (o Observation) Older() bool {
	return o.seen.Older()
}

// Next says how a client reaches the server the observation describes: one of the Act constants. It fails for a state it does not know.
func (o Observation) Next() (string, error) {
	return client.Next(o.seen)
}

// observed converts the client mechanics' observation to its public form.
func observed(seen client.Observation) Observation {
	unit := seen.Service
	id := seen.Identity
	return Observation{State: seen.State, Reason: seen.Reason, ServiceMayStart: seen.ServiceMayStart, UpdatePaused: seen.UpdatePaused,
		Why: seen.Why, seen: seen,
		Service: Service{Kind: unit.Kind, Name: unit.Name, Scope: unit.Scope, File: unit.File, Program: unit.Program, Folder: unit.Folder,
			Account: unit.Account, State: unit.State, Enabled: unit.Enabled, Lingers: unit.Lingers, Manual: unit.Manual, Owned: unit.Owned},
		Server: identified(id)}
}

// identified converts what a server answered over its control channel to its public form.
func identified(id server.Identity) ServerIdentity {
	return ServerIdentity{Protocol: id.Protocol, Instance: id.Instance, PID: id.PID, State: id.State, Version: id.Version,
		Commit: id.Commit, Folder: id.Folder, Address: id.Address, Since: id.Since, Supervisor: id.Supervisor, Profiles: id.Profiles,
		Embedded: id.Embedded}
}

// Observe looks at the server the settings folder dir has, a folder such as Home returns: over the folder's private control channel, in
// the icebath process registry, at the folder's installed service and at updates in progress. On Unix it also checks that only this
// account controls the channel. It starts and stops nothing.
func Observe(ctx context.Context, dir string) Observation {
	return observed(client.Observe(ctx, dir))
}

// Updating reports whether an update to this icebath installation is in progress on this computer, which pauses every start.
func Updating() bool {
	return client.Updating()
}

// LongestWait bounds how long Ensure waits for a starting server that keeps making progress.
const LongestWait = client.LongestWait

// Ensuring says how Ensure may bring about a server for a settings folder.
type Ensuring struct {
	// Wait is how long a server may take to become ready, never less than 5 seconds. A starting server that keeps using processor time
	// earns more, up to LongestWait. Zero takes the request wait this process's environment sets (RequestWaitVariable), or RequestWait,
	// and a request wait without a limit waits up to LongestWait
	Wait time.Duration
	// Profile is the profile the caller opens. A profile a plugin runs on another computer is neither started nor attached to on this
	// computer. Empty leaves the profiles unchecked
	Profile string
	// Start lets Ensure ask the service manager to start the folder's installed service when it is stopped. Without it a stopped service
	// stays stopped and the caller serves the folder itself
	Start bool
	// Retire stops, once, a server an older icebath left running, which speaks an older control protocol, so a current server can
	// serve the folder: through its service manager, or by asking it to finish. A server another icebath installation runs, and a
	// program that hosts the folder with an embedded server, are never stopped
	Retire bool
	// Leaving says the caller follows a host of the folder that stopped hosting it. Ensure then waits neither for a server that is
	// stopping nor for a host with a control channel that does not answer: the caller serves the folder itself at once. Ensure still
	// waits for a program that is closing its embedded server, which takes moments
	Leaving bool
	// Waiting is called once, as soon as Ensure waits, so the caller can tell the user or start work it needs only while it waits. A look
	// at the server that takes longer than a quarter of a second counts as a wait. Nil calls nothing
	Waiting func()
}

// Verdict is how Ensure ended.
type Verdict struct {
	// Observation is what Ensure saw last
	Observation
	// Action is ActAttach when a ready server serves the folder, ActServeHere when the caller serves the folder itself, a reject action
	// when a server holds the folder out of this process's reach, and empty when ctx ended first
	Action string
	// Said says why no server is attached, in sentences a client shows unchanged, and is empty when nothing needs saying
	Said string
}

// Message is what a client shows when it has no server to attach to: what happened and what to do when the verdict says that, and
// otherwise the server's state and its reason.
func (v Verdict) Message() string {
	return client.Verdict{Observation: v.seen, Action: v.Action, Said: v.Said}.Message()
}

// verdict converts the client mechanics' verdict to its public form.
func verdict(v client.Verdict) Verdict {
	return Verdict{Observation: observed(v.Observation), Action: v.Action, Said: v.Said}
}

// Ensure brings about a ready server for the settings folder dir, a folder such as Home returns, once, and says what the caller does
// next. It attaches to a ready server, waits for a server that is starting, stopping or being updated, has a server an older icebath
// left running stopped when opts.Retire is set, and asks the service manager to start this folder's service when it is stopped and
// opts.Start is set. It never installs anything and never starts the icebath program: with no service to start, the verdict says to
// serve the folder in the caller's own process (Start, or Connect).
func Ensure(ctx context.Context, dir string, opts Ensuring) Verdict {
	return verdict(client.Ensure(ctx, dir, ensuring(dir, opts)))
}

// ensuring converts opts to the form the client mechanics take, reading what it leaves to the settings folder dir.
func ensuring(dir string, opts Ensuring) client.Ensuring {
	settings := settingsOf(dir)
	defer settings.close()
	wait := opts.Wait
	if wait <= 0 {
		wait = requestWaited()
	}
	ensured := client.Ensuring{Wait: ensureWait(wait), Start: opts.Start, Leaving: opts.Leaving, Waiting: opts.Waiting}
	if opts.Profile != "" {
		ensured.Elsewhere = settings.elsewhere(opts.Profile)
	}
	if opts.Retire {
		ensured.Retire = install.NewDaemon(dir).Retire
	}
	return ensured
}

// ensureWait returns how long Ensure waits for a server that becomes ready, from a request wait: never less than 5 seconds, and
// LongestWait for a request wait of zero, which waits without a limit.
func ensureWait(wait time.Duration) time.Duration {
	if wait <= 0 {
		return client.LongestWait
	}
	return max(wait, client.Least)
}

// SameComputer reports whether the server a client reaches at address runs on this computer, so the files and folders it names belong
// to the client too: an empty address (a server in this process), a unix socket, localhost, and a loopback, unspecified or own interface
// address, with or without a scheme, a password and a port. Any other host is taken to be another computer.
func SameComputer(address string) bool {
	return client.SameComputer(address)
}

// Saved returns the address, with its password, of the server profile in the settings folder dir uses on this computer, or empty when
// the profile uses this computer's own server. A saved server that cannot be read is an error that says where it is kept.
func Saved(dir, profile string) (string, error) {
	return remote.Read(dir, profile)
}

// Save keeps address as the server profile in the settings folder dir uses on this computer, which every client in the folder follows.
// A bare host or host and port means http at port 7433. A password in the address is kept, and a password saved before is kept when
// only the port or the scheme changes. An empty address removes the saved server, so the profile uses this computer's own server again.
func Save(dir, profile, address string) error {
	if address == "" {
		return remote.Write(dir, profile, "")
	}
	normalized, err := remote.Normalize(address, "")
	if err != nil {
		return err
	}
	if saved, err := remote.Read(dir, profile); err == nil && saved != "" {
		normalized = remote.Keep(normalized, saved)
	}
	return remote.Write(dir, profile, normalized)
}

// Normalize turns an address and password a user typed into the address a client dials: a bare host or host and port means http at port
// 7433, a URL is taken as written, and the password goes into the address's user info, with the user icebath. An empty password keeps
// the password the address has.
func Normalize(address, password string) (string, error) {
	return remote.Normalize(address, password)
}

// Redacted returns address without its password, in the form a program shows.
func Redacted(address string) string {
	return remote.Address(address)
}
