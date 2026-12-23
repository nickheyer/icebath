package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Runtime states a client observes for a settings folder's server.
const (
	// StateAbsent means that no server serves the folder.
	StateAbsent = "absent"
	// StateStarting and StateReady and StateDraining are the server's own lifecycle.
	StateStarting = server.StateStarting
	StateReady    = server.StateReady
	StateDraining = server.StateDraining
	// StateIncompatible means the server speaks another control protocol.
	StateIncompatible = "incompatible"
	// StateInaccessible means a server listens beyond this process's reach, such as another account or an elevated server.
	StateInaccessible = "inaccessible"
	// StateConflict means something that is not this folder's server answers its control channel.
	StateConflict = "conflict"
	// StateHosted means that no standalone server runs, and a program hosts the folder's sessions in its own process with an embedded
	// server. A client attaches to it as to a ready server, and the observation's Why says which program it is.
	StateHosted = "hosted"
)

// Start actions a client takes for an observation.
const (
	// ActAttach connects to the ready server.
	ActAttach = "attach"
	// ActWaitOwner waits for a starting or stopping server to settle.
	ActWaitOwner = "wait-owner"
	// ActRejectVersion, ActRejectAccess and ActRejectConflict stop with the observation's reason.
	ActRejectVersion  = "reject-version"
	ActRejectAccess   = "reject-access"
	ActRejectConflict = "reject-conflict"
	// ActWaitUpdate waits for an update in progress to finish before anything starts.
	ActWaitUpdate = "wait-update"
	// ActWaitService waits for the service manager, which is already starting the server.
	ActWaitService = "wait-service"
	// ActStartService asks the OS service manager to start the installed server service.
	ActStartService = "start-service"
	// ActServeHere serves in this process, because icebath never starts its own binary and no service is installed.
	ActServeHere = "serve-here"
)

// Reasons an observation gives for a state that is not ready. A service that cannot be used gives its install.Refusal code instead.
const (
	// The server holds the folder but has not opened its control channel yet.
	ReasonUnpublished = "starting_unpublished"
	// The control channel did not answer in time.
	ReasonControlTimeout = "control_timeout"
	// The server speaks another control protocol.
	ReasonProtocol = "runtime_protocol"
	// The folder's control channel is answered by another folder's server.
	ReasonFolder = "folder_mismatch"
	// The server left out its instance, or gave an unknown state, an unknown supervisor or an address that is not on this computer.
	ReasonIdentity   = "invalid_runtime_identity"
	ReasonState      = "invalid_runtime_state"
	ReasonSupervisor = "invalid_supervisor"
	ReasonAddress    = "invalid_address"
	// Something that is not an icebath server answers the control channel.
	ReasonPeer = "invalid_control_peer"
	// The server belongs to another account.
	ReasonAuthorization = "authorization"
	// The installed service is stopping, or its last run failed.
	ReasonServiceStopping = "service_draining"
	// The server did not become ready before the wait ended.
	ReasonDeadline = "deadline"
	// An update to this installation was still in progress when the wait ended.
	ReasonUpdate = "update_paused"
	// The ready server did not give a ticket: it went away or refused the grant.
	ReasonTicket = "ticket_unavailable"
	// A plugin runs the profile on another computer.
	ReasonElsewhere = "profile_runs_elsewhere"
)

// Observation is what a client knows about a settings folder's server before it decides how to reach one.
type Observation struct {
	State string
	// Reason is a short stable code for a state that is not ready, empty when there is nothing to name.
	Reason string
	// Service is the installed OS service that runs the server for this folder, with a zero Kind when none is installed.
	Service install.Unit
	// The service manager is starting the service right now.
	ServiceMayStart bool
	// An update to this installation is in progress, which pauses starting anything.
	UpdatePaused bool
	// Identity the server answered, when it answered.
	Identity server.Identity
	// Why explains a reject or wait state, or says which program hosts the folder, in a sentence.
	Why error
}

// Outdated reports whether the server that answered runs another build than this process, which a server that outlived an update
// does until it is restarted.
func (o Observation) Outdated() bool {
	here := install.Running()
	return o.Identity.Instance != "" && (o.Identity.Version != here.Version || o.Identity.Commit != here.Commit)
}

// Older reports whether the server speaks an older control protocol than this process, which a server left running by an older
// icebath does. Such a server is stopped so the current one can start. A newer one is never stopped by an older client.
func (o Observation) Older() bool {
	return o.State == StateIncompatible && o.Identity.Protocol < server.ControlProtocol
}

// Unsafe says why a settings folder's control channel cannot be trusted: a stable reason, what is wrong, and the command or step
// that repairs it.
type Unsafe struct {
	Reason, Detail, Fix string
}

func (u *Unsafe) Error() string {
	if u.Fix == "" {
		return u.Detail
	}
	return u.Detail + " " + u.Fix
}

// ErrUnknownState refuses an observation in a state Next does not know.
var ErrUnknownState = errors.New("The observed server state is unknown.")

// Next decides how a client reaches the server an observation describes.
func Next(o Observation) (string, error) {
	if o.UpdatePaused {
		return ActWaitUpdate, nil
	}
	switch o.State {
	case StateReady, StateHosted:
		return ActAttach, nil
	case StateStarting, StateDraining:
		return ActWaitOwner, nil
	case StateIncompatible:
		return ActRejectVersion, nil
	case StateInaccessible:
		return ActRejectAccess, nil
	case StateConflict:
		return ActRejectConflict, nil
	case StateAbsent:
	default:
		return "", fmt.Errorf("%w %q", ErrUnknownState, o.State)
	}
	switch {
	case o.ServiceMayStart:
		return ActWaitService, nil
	case o.Service.Kind != "":
		return ActStartService, nil
	}
	return ActServeHere, nil
}

// supervisors are the supervisor kinds a server may name.
var supervisors = []string{"", install.Systemd, install.Launchd, install.Service, install.Runit, install.S6, install.Task}

// Observe probes the settings folder dir: its server over the private control channel, the process registry, the installed OS service
// of this folder and updates in progress.
func Observe(ctx context.Context, dir string) Observation {
	o := Observation{UpdatePaused: Updating()}
	err := server.Query(ctx, dir, server.VerbIdentify, nil, &o.Identity)
	refused, isRefused := errors.AsType[*server.RefusedOwner](err)
	switch {
	case errors.Is(err, server.ErrControlAbsent):
		o.absent(ctx, dir)
	case errors.Is(err, server.ErrControlInaccessible):
		o.State, o.Reason, o.Why = StateInaccessible, ReasonAuthorization, err
		if named, ok := refusedOwner(dir); ok {
			o.Reason, o.Why = named.Reason, named
		}
	case isRefused:
		o.State, o.Reason, o.Why = StateInaccessible, refused.Reason, refused
	case noAnswer(err):
		o.State, o.Reason = StateStarting, ReasonControlTimeout
		o.Why = errors.New("The icebath server for this settings folder did not answer in time.")
	case err != nil && ctx.Err() != nil:
		// The caller stopped looking before the channel answered, which says nothing about what answers it.
		o.State, o.Reason = StateStarting, ReasonControlTimeout
		o.Why = errors.New("The look at the icebath server for this settings folder ended before it answered.")
	case err != nil:
		o.State, o.Reason = StateConflict, ReasonPeer
		o.Why = fmt.Errorf("Something other than an icebath server answers this settings folder's control channel: %w", err)
	case o.Identity.Protocol != server.ControlProtocol:
		o.State, o.Reason = StateIncompatible, ReasonProtocol
		o.Why = fmt.Errorf("The icebath server for this settings folder speaks control protocol %d, and this icebath speaks %d. Update "+
			"both to the same version.", o.Identity.Protocol, server.ControlProtocol)
	case o.Identity.Folder != server.Folder(dir):
		o.State, o.Reason = StateConflict, ReasonFolder
		o.Why = errors.New("This settings folder's control channel is answered by another folder's server.")
	case o.Identity.Instance == "" || o.Identity.PID <= 0:
		o.State, o.Reason = StateInaccessible, ReasonIdentity
		o.Why = errors.New("The icebath server for this settings folder did not say which server run it is, so it cannot be trusted.")
	case !slices.Contains(supervisors, o.Identity.Supervisor):
		o.State, o.Reason = StateInaccessible, ReasonSupervisor
		o.Why = fmt.Errorf("The icebath server for this settings folder reports the supervisor %q, which this icebath does not know.",
			o.Identity.Supervisor)
	case o.Identity.State != StateStarting && o.Identity.State != StateReady && o.Identity.State != StateDraining:
		o.State, o.Reason = StateInaccessible, ReasonState
		o.Why = fmt.Errorf("The icebath server for this settings folder reports the state %q, which this icebath does not know.",
			o.Identity.State)
	case o.Identity.State == StateReady && !local(o.Identity.Address):
		// A ticket is a credential, so it is only ever sent to an address on this computer. An embedded server listens where its
		// program asked, so it is held to the same rule as a standalone one.
		o.State, o.Reason = StateInaccessible, ReasonAddress
		o.Why = fmt.Errorf("The icebath server for this settings folder listens at %q, which is not an address on this computer.",
			o.Identity.Address)
	case o.Identity.State == StateReady && o.Identity.Embedded:
		o.State = StateHosted
		o.Why = fmt.Errorf("No icebath server runs. The program process %d hosts this settings folder's sessions at %s with an "+
			"embedded icebath server, and the other clients on this computer attach to it.", o.Identity.PID, o.Identity.Address)
	default:
		o.State = o.Identity.State
	}
	// A channel that answers, or refuses, is only trusted when this account alone controls it. The server does not mint a ticket
	// otherwise, so the repair is said here instead of a ticket failing later without a reason.
	if !errors.Is(err, server.ErrControlAbsent) {
		if unsafe := inspect(dir); unsafe != nil {
			o.State, o.Reason, o.Why = StateInaccessible, unsafe.Reason, unsafe
		}
	}
	return o
}

// noAnswer reports whether a look at the control channel failed because nothing answered in time. A dial that runs out of time fails
// with the context's error, and a read or write on the open channel with the deadline the channel set from it.
func noAnswer(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded)
}

// absent fills in an observation when nobody answers the control channel: a server that holds the folder without having opened the
// channel yet is starting, the icebath program or a dedicated embedded server alike, and otherwise the folder's installed service
// decides.
func (o *Observation) absent(ctx context.Context, dir string) {
	o.State = StateAbsent
	for _, process := range install.OfSettings(install.Processes(), dir) {
		if process.Keeps() && process.PID != os.Getpid() {
			o.State, o.Reason, o.Identity.PID = StateStarting, ReasonUnpublished, process.PID
			return
		}
	}
	unit, has, err := install.UnitOf(ctx, dir)
	if has {
		o.Service = unit
	}
	if refusal, ok := errors.AsType[*install.Refusal](err); ok {
		o.State, o.Reason, o.Why = StateInaccessible, refusal.Code, refusal
		if refusal.Conflict {
			o.State = StateConflict
		}
		return
	}
	if err != nil || !has {
		return
	}
	switch unit.State {
	case install.UnitStarting:
		o.ServiceMayStart = true
	case install.UnitRunning:
		// The service manager runs the server, which has not opened its control channel yet.
		o.State, o.Reason = StateStarting, ReasonUnpublished
	case install.UnitStopping:
		o.State, o.Reason = StateDraining, ReasonServiceStopping
	case install.UnitFailed:
		o.State, o.Reason = StateInaccessible, install.ServiceFailed
		// The last lines the failed run printed explain the failure best, so the sentence quotes them instead of pointing at a log.
		why := "The icebath server for this settings folder runs as " + unit.Said() + ", and its last run failed, so its service " +
			"manager holds it in that state."
		if tail := unit.Tail(ctx); tail != "" {
			why += " It printed:\n" + tail + "\nOnce the cause is fixed, start the service again."
		} else {
			why += " Look in its log for the cause, then start the service again."
		}
		o.Why = errors.New(why)
	}
}

// local reports whether a listening address is one a client on this computer can dial without leaving it: a port on an unspecified,
// loopback or own interface address.
func local(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if number, bad := strconv.Atoi(port); err != nil || bad != nil || number <= 0 || number > 65535 {
		return false
	}
	ip := net.ParseIP(host)
	return host == "" || ip != nil && (ip.IsUnspecified() || ip.IsLoopback() || proc.HasInterfaceAddress(host))
}

// SameComputer reports whether the server a client reaches at address runs on this computer, so the files and folders it names are
// the client's own: an empty address (a server in the client's own process), a unix socket, localhost, and a loopback, unspecified or
// own interface address, with or without a scheme, a password and a port. Any other host is taken to be another computer.
func SameComputer(address string) bool {
	address = strings.TrimSpace(address)
	if address == "" {
		return true
	}
	// A URL keeps its host apart from its scheme and password. A bare host and port reads as a scheme to url.Parse, so it is kept.
	if parsed, err := url.Parse(address); err == nil && parsed.Scheme != "" {
		switch {
		case parsed.Scheme == "unix":
			return true
		case parsed.Host != "":
			address = parsed.Host
		}
	}
	host := address
	if named, _, err := net.SplitHostPort(address); err == nil {
		host = named
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.WithZone("").Unmap()
	return ip.IsLoopback() || ip.IsUnspecified() || proc.HasInterfaceAddress(host)
}

// refusedOwner says which boundary keeps this process from the folder's running server, such as an elevated server or one in
// another Windows logon session, from the server's live registry record. It returns false when no boundary explains the refusal.
func refusedOwner(dir string) (*server.RefusedOwner, bool) {
	for _, process := range install.OfSettings(install.Processes(), dir) {
		if process.Keeps() && process.PID != os.Getpid() {
			return server.ProbeRefusedOwner(process.PID)
		}
	}
	return nil, false
}

// Updating reports whether a live process holds the update lock for this installation (fsx.Holding). A holder this process can judge
// by its PID and start time is judged without touching the lock, so one that ended without releasing the lock does not count, even
// after another program starts under its PID. A holder in another PID namespace, such as a container that shares this cache folder,
// is settled by the kernel. This process counts too, since it holds the lock only for update work that is really there, and a recovery
// from an interrupted update may still replace the binary, so a start waits for it before it picks a server.
func Updating() bool {
	_, held := fsx.Holding(filepath.Join(install.Cache(), "installs", install.ID(), "update.lock"))
	return held
}
