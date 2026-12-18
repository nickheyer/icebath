package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Runtime states a client observes for the server of a settings folder.
const (
	// StateAbsent means no server serves the folder.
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
	// StateHosted means no server runs, and a terminal window hosts the folder's sessions in its own process. A client attaches to it as
	// to a ready server, and the observation's Why names the window.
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
	// The control channel of the folder is answered by a server of another folder.
	ReasonFolder = "folder_mismatch"
	// The server named no instance, an unknown state, an unknown supervisor or an address that is not on this computer.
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
	// An update of this installation was still in progress when the wait ended.
	ReasonUpdate = "update_paused"
	// The ready server gave no ticket: it went away or refused the grant.
	ReasonTicket = "ticket_unavailable"
	// A plugin runs the profile on another computer.
	ReasonElsewhere = "profile_runs_elsewhere"
)

// Observation is what a client knows about the server of a settings folder before it decides how to reach one.
type Observation struct {
	State string
	// Reason is a short stable code for a state that is not ready, empty when there is nothing to name.
	Reason string
	// Service is the installed OS service that runs the server for this folder, with a zero Kind when none is installed.
	Service install.Unit
	// The service manager is starting the service right now.
	ServiceMayStart bool
	// An update of this installation is in progress, which pauses starting anything.
	UpdatePaused bool
	// Identity the server answered, when it answered.
	Identity server.Identity
	// Why explains a reject or wait state, or names the window that hosts the folder, in a sentence.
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

// Unsafe says why the control channel of a settings folder cannot be trusted: a stable reason, what is wrong, and the command or
// step that repairs it.
type Unsafe struct {
	Reason, Detail, Fix string
}

func (u *Unsafe) Error() string {
	if u.Fix == "" {
		return u.Detail
	}
	return u.Detail + " " + u.Fix
}

// ErrUnknownState refuses an observation whose state Next does not know.
var ErrUnknownState = errors.New("The observed server state is unknown.")

// Next decides how a client reaches the server of an observation.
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
	o := Observation{UpdatePaused: updating()}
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
	case errors.Is(err, context.DeadlineExceeded):
		o.State, o.Reason = StateStarting, ReasonControlTimeout
		o.Why = errors.New("The icebath server for this settings folder did not answer in time.")
	case err != nil:
		o.State, o.Reason = StateConflict, ReasonPeer
		o.Why = fmt.Errorf("Something other than an icebath server answers this settings folder's control channel: %w", err)
	case o.Identity.Protocol != server.ControlProtocol:
		o.State, o.Reason = StateIncompatible, ReasonProtocol
		o.Why = fmt.Errorf("The icebath server for this settings folder speaks control protocol %d, and this icebath speaks %d. Update "+
			"both to the same version.", o.Identity.Protocol, server.ControlProtocol)
	case o.Identity.Folder != server.Folder(dir):
		o.State, o.Reason = StateConflict, ReasonFolder
		o.Why = errors.New("The control channel of this settings folder is answered by a server of another folder.")
	case o.Identity.Instance == "" || o.Identity.PID <= 0:
		o.State, o.Reason = StateInaccessible, ReasonIdentity
		o.Why = errors.New("The icebath server for this settings folder did not say which server run it is, so it cannot be trusted.")
	case !slices.Contains(supervisors, o.Identity.Supervisor):
		o.State, o.Reason = StateInaccessible, ReasonSupervisor
		o.Why = fmt.Errorf("The icebath server for this settings folder names the supervisor %q, which this icebath does not know.",
			o.Identity.Supervisor)
	case o.Identity.State != StateStarting && o.Identity.State != StateReady && o.Identity.State != StateDraining:
		o.State, o.Reason = StateInaccessible, ReasonState
		o.Why = fmt.Errorf("The icebath server for this settings folder reports the state %q, which this icebath does not know.",
			o.Identity.State)
	case o.Identity.State == StateReady && !local(o.Identity.Address):
		// A ticket is a credential, so it is only ever sent to an address of this computer.
		o.State, o.Reason = StateInaccessible, ReasonAddress
		o.Why = fmt.Errorf("The icebath server for this settings folder listens at %q, which is not an address of this computer.",
			o.Identity.Address)
	case o.Identity.State == StateReady && o.Identity.Window && !loopbackPort(o.Identity.Address):
		// A window only ever listens on a loopback port, so a window that names any other address is not trusted with a ticket.
		o.State, o.Reason = StateInaccessible, ReasonAddress
		o.Why = fmt.Errorf("The icebath window that hosts this settings folder names the address %q, which is not a loopback port of "+
			"this computer.", o.Identity.Address)
	case o.Identity.State == StateReady && o.Identity.Window:
		o.State = StateHosted
		o.Why = fmt.Errorf("No icebath server runs. The icebath window process %d hosts the sessions of this settings folder at %s, and "+
			"the other terminals of this computer attach to it.", o.Identity.PID, o.Identity.Address)
	default:
		o.State = o.Identity.State
	}
	// A channel that answers, or refuses, is only trusted when this account alone controls it. The server mints no ticket otherwise,
	// so the repair is said here instead of a ticket failing later without a reason.
	if !errors.Is(err, server.ErrControlAbsent) {
		if unsafe := inspect(dir); unsafe != nil {
			o.State, o.Reason, o.Why = StateInaccessible, unsafe.Reason, unsafe
		}
	}
	return o
}

// absent fills in an observation whose control channel nobody answers: a server that holds the folder without having opened the
// channel yet is starting, and otherwise the installed service of the folder decides.
func (o *Observation) absent(ctx context.Context, dir string) {
	o.State = StateAbsent
	for _, process := range install.OfSettings(install.Processes(), dir) {
		if process.Purpose == install.Server && process.PID != os.Getpid() {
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
		// What the failed run printed is the answer the person needs, so it is said here instead of pointing at a log.
		why := "The last run of " + unit.Said() + ", which runs the icebath server for this settings folder, failed, and its service " +
			"manager holds it in that state."
		if tail := unit.Tail(ctx); tail != "" {
			why += " It printed:\n" + tail + "\nStart the service again once the cause is fixed."
		} else {
			why += " Find the cause in its log, then start the service again."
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

// loopbackPort reports whether address is an explicit port on a loopback address.
func loopbackPort(address string) bool {
	host, port, err := net.SplitHostPort(address)
	number, bad := strconv.Atoi(port)
	ip := net.ParseIP(host)
	return err == nil && bad == nil && number > 0 && number <= 65535 && ip != nil && ip.IsLoopback()
}

// refusedOwner names the boundary that keeps this process from the folder's running server, such as an elevated server or one in
// another Windows logon session, from the server's live registry record. It returns false when no boundary explains the refusal.
func refusedOwner(dir string) (*server.RefusedOwner, bool) {
	for _, process := range install.OfSettings(install.Processes(), dir) {
		if process.Purpose == install.Server && process.PID != os.Getpid() {
			return server.ProbeRefusedOwner(process.PID)
		}
	}
	return nil, false
}

// updating reports whether a live process holds the update lock for this installation (fsx.Holding). A holder this process can judge
// by its PID and start time is judged without touching the lock, so one that ended without releasing the lock does not count, even
// after another program starts under its PID. A holder in another PID namespace, such as a container that shares this cache folder,
// is settled by the kernel. This process counts too, since it holds the lock only for update work that is really there, and a recovery
// from an interrupted update may still replace the binary, so a start waits for it before it picks a server.
func updating() bool {
	_, held := fsx.Holding(filepath.Join(install.Cache(), "installs", install.ID(), "update.lock"))
	return held
}
