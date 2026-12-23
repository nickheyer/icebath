package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Running under the same OS user account as icebath does not prove a process was launched by the
// user. Agent commands, background jobs, tool servers, extensions, hooks, and scheduled scripts
// all run under the same account and can reach the control channel or loopback port. Every verified
// peer is therefore classified using OS process evidence:
//
//   - An agent process (descended from this process or reported by Spawns) receives a read-only
//     grant limited strictly to procedures listed in Readable. It cannot answer pending prompts,
//     send input into sessions, or modify settings, locks, or protections.
//   - Any other process receives a normal grant. If nothing proves a human launched it (no live
//     controlling terminal, and no live window of a client that answers server requests, such as a
//     daemon or detached job), it cannot answer pending prompts and any protection-lowering RPC
//     waits for /confirm from a connected client.
//
// Process-tree evidence can be bypassed by hopping through another same-account service
// (such as a service manager or cron), which is why unproven processes must still have
// protection-lowering actions confirmed from a client.

// Readable is implemented by registrants that expose read-only procedures an agent process may call.
type Readable interface {
	// Reads lists Connect procedure paths that mutate nothing, launch nothing, spend nothing, and
	// expose only data already readable by the user's account.
	Reads() []string
}

// reads collects all procedure paths declared Readable across registrants.
func (s *Server) reads() map[string]bool {
	all := map[string]bool{}
	for _, registrant := range s.registrants {
		if readable, ok := registrant.(Readable); ok {
			for _, procedure := range readable.Reads() {
				all[procedure] = true
			}
		}
	}
	return all
}

// agentRefusal returns the PermissionDenied error sent when an agent process calls a non-Readable RPC.
func agentRefusal(procedure string) error {
	return connect.NewError(connect.CodePermissionDenied, "Processes started by the agent can only read sessions through this server, "+
		"so "+procedure+" was not run. Run this from a client that answers server requests, or from a terminal you opened yourself.")
}

// Spawns registers a callback that identifies agent-spawned processes outside this process's direct
// tree, such as background commands running in their own systemd scope or session.
func (s *Server) Spawns(spawned func(pid int) bool) {
	s.spawned.Store(&spawned)
}

// started reports whether pid was started for the agent, either below this process or via Spawns.
func (s *Server) started(pid int) bool {
	if proc.Started(pid) {
		return true
	}
	if spawned := s.spawned.Load(); spawned != nil {
		return (*spawned)(pid)
	}
	return false
}

// judged classifies a verified control-channel peer using OS process lineage and terminal status.
// When the OS did not record a peer PID or does not support lineage inspection, any peer other than
// this process fails closed as an agent process.
func (s *Server) judged(peer Peer) Peer {
	peer.Agent, peer.Seated = false, false
	switch {
	case peer.Subject == "":
	case peer.PID <= 0:
		peer.Agent = true
	case peer.PID == os.Getpid():
		// Requests from this process itself carry full interactive standing.
		peer.Seated = true
	case !proc.LineageKnown() || s.started(peer.PID):
		peer.Agent = true
	default:
		if anchor, ok := proc.Seated(peer.PID); ok {
			peer.Seated = !s.started(anchor)
		}
	}
	return peer
}

// agentHTTP is returned when an agent process calls the HTTP API with its ticket, or from this computer with a password or API key.
const agentHTTP = "Processes started by the agent cannot access this server's HTTP API, even with a valid key. " +
	"Call it from a terminal you opened outside icebath."

// agentConnection checks whether an HTTP/Connect request from this computer (a loopback address or an address of one of its own
// interfaces) comes from an agent process and caches the result per connection. It returns 0 for connections from other computers and
// verified non-agent local processes, the agent PID when an agent process owns the client socket, and -1 when the socket ownership of
// a connection from this computer cannot be determined (failing closed so half-closed sockets or unsupported OSes cannot bypass agent
// restrictions).
func (s *Server) agentConnection(r *http.Request) int {
	conn, _ := r.Context().Value(linkKey{}).(*link)
	if conn == nil {
		return 0
	}
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if conn.judged {
		return conn.agent
	}
	conn.judged = true
	remote, err := netip.ParseAddrPort(r.RemoteAddr)
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	// A process of this computer that dials one of the computer's own network addresses is as local as one that dials loopback.
	if err != nil || local == nil || !remote.Addr().Unmap().IsLoopback() && !proc.HasInterfaceAddress(remote.Addr().Unmap().String()) {
		return 0
	}
	here, err := netip.ParseAddrPort(local.String())
	if err != nil {
		return 0
	}
	pids, known := proc.SocketOwners(remote, here)
	if !known {
		// Fail closed when the ownership of a socket from this computer cannot be verified.
		conn.agent = -1
		return conn.agent
	}
	if len(pids) > 0 && !proc.LineageKnown() {
		conn.agent = pids[0]
		return conn.agent
	}
	for _, pid := range pids {
		if s.started(pid) {
			conn.agent = pid
			break
		}
	}
	return conn.agent
}

// agentGrant builds the read-only grant applied when an agent process on this computer authenticates with the server password.
func agentGrant(instance string, pid int) Grant {
	return Grant{Instance: instance, Subject: "password", Purpose: PurposeInteractive, Scope: ScopeHost, Capabilities: []string{CanRead},
		Agent: true, PID: max(pid, 0)}
}

// Enclose places this process in a Windows job object that every process it starts afterwards joins and cannot leave, so the control
// channel and the loopback listener tell those processes from the user's own programs even after the parents between them exit. The
// icebath program calls it before it starts any process. A program that runs an icebath server in its own process does not: the job
// object would hold every process that program starts, so its server tells agent processes by their parent processes instead, as it
// does on every other system, where Enclose does nothing.
func Enclose() {
	if how, err := proc.Enclose(); err != nil {
		log.Warn().Err(err).Msg("Failed to enclose process in a Windows Job Object, falling back to parent PID tracking for agent children")
	} else if how == proc.ByJob {
		log.Debug().Msg("Agent child processes are enclosed in this process's Job Object")
	}
}

// proven reports whether ctx comes from a seated terminal peer or from the live window of a client that answers server requests.
func (s *Server) proven(ctx context.Context, grant Grant) bool {
	if grant.Agent {
		return false
	}
	if grant.Seated {
		return true
	}
	window := WindowID(ctx)
	return window != "" && s.Windows.Live(window) && s.Windows.Answers(window)
}

// unprovenGuard explains why a client with no controlling terminal that answers no server requests cannot lower protections.
const unprovenGuard = "icebath cannot verify that you started this client because it has no controlling terminal and does not answer " +
	"server requests. Run this from a client that answers server requests, or from a terminal you opened yourself."

// Held returns a refusal reason if the caller in ctx cannot lower protections directly, or "" when allowed.
// Password-authenticated and in-process callers return "". Ticketed callers must satisfy proven.
func Held(ctx context.Context) string {
	grant, ticketed := Granted(ctx)
	if !ticketed {
		return ""
	}
	s, _ := ctx.Value(sharingKey{}).(*Server)
	if s != nil && s.proven(ctx, grant) {
		return ""
	}
	return unprovenGuard
}

// confirmWait is the timeout for a user to answer a /confirm prompt.
const confirmWait = 2 * time.Minute

// asking represents one pending confirmation prompt.
type asking struct {
	profile, procedure, who string
	answer                  chan bool
}

// confirms stores pending confirmation prompts keyed by their 6-character code.
type confirms struct {
	mu      sync.Mutex
	waiting map[string]*asking
}

// confirmCode generates a 6-character confirmation code avoiding ambiguous characters.
func confirmCode() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	raw := make([]byte, 6)
	rand.Read(raw)
	for i, b := range raw {
		raw[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(raw)
}

// confirm pauses a protection-lowering RPC from an unproven client until the user approves it with /confirm <code> from a connected
// client, or refuses it when no client is connected or it times out.
func (s *Server) confirm(ctx context.Context, grant Grant, procedure string) error {
	profile := cmp.Or(Window(ctx), grant.Profile)
	who := "A local program"
	if grant.PID > 0 {
		who = fmt.Sprintf("A local program (process %d)", grant.PID)
		if name := strings.TrimSpace(proc.Command(grant.PID)); name != "" {
			who = fmt.Sprintf("A local program (%s, process %d)", name, grant.PID)
		}
	}
	if !s.Windows.present() {
		return connect.NewError(connect.CodePermissionDenied, procedure+" lowers a protection, and icebath cannot verify that you "+
			"started the requesting client because it has no controlling terminal and does not answer server requests. No client "+
			"that answers server requests is connected to confirm this request. Connect one and try again, or run this from a "+
			"terminal you opened yourself.")
	}
	ask := &asking{profile: profile, procedure: procedure, who: who, answer: make(chan bool, 1)}
	code := ""
	s.confirms.mu.Lock()
	if s.confirms.waiting == nil {
		s.confirms.waiting = map[string]*asking{}
	}
	for code = confirmCode(); s.confirms.waiting[code] != nil; code = confirmCode() {
	}
	s.confirms.waiting[code] = ask
	s.confirms.mu.Unlock()
	defer func() {
		s.confirms.mu.Lock()
		delete(s.confirms.waiting, code)
		s.confirms.mu.Unlock()
	}()
	s.Notices.Tell(profile, fmt.Sprintf("%s wants to run %s, which lowers a protection, and icebath cannot verify that you "+
		"started it. Run /confirm %s to allow it once, or /refuse %s. It will expire after %s.", who, procedure, code,
		code, confirmWait))
	log.Info().Str("procedure", procedure).Str("profile", profile).Int("pid", grant.PID).Msg("Waiting for user confirmation before an " +
		"unproven client lowers a protection")
	wait := time.NewTimer(confirmWait)
	defer wait.Stop()
	select {
	case allowed := <-ask.answer:
		if allowed {
			return nil
		}
		return connect.NewError(connect.CodePermissionDenied, procedure+" was refused with /refuse.")
	case <-ctx.Done():
		return ctx.Err()
	case <-wait.C:
		return connect.NewError(connect.CodePermissionDenied, procedure+" lowers a protection, and icebath cannot verify that you "+
			"started the requesting client. The confirmation request timed out before anyone answered it. Run it again and send the "+
			"/confirm command your icebath client shows, or run this from a terminal you opened yourself.")
	}
}

// present reports whether a client is connected that can confirm a request: a window of another process that holds a stream to this
// server or may still reconnect within its grace, or a window of this process that holds a stream.
func (w *Windows) present() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.leaving) > 0 {
		return true
	}
	for _, streams := range w.open {
		if streams > 0 {
			return true
		}
	}
	return false
}

// Confirm resolves the pending confirmation for profile and code, returning a description of the request and true if found.
func (s *Server) Confirm(profile, code string, allow bool) (asked string, found bool) {
	code = strings.ToUpper(strings.TrimSpace(code))
	s.confirms.mu.Lock()
	ask := s.confirms.waiting[code]
	if ask != nil && ask.profile == profile {
		delete(s.confirms.waiting, code)
	} else {
		ask = nil
	}
	s.confirms.mu.Unlock()
	if ask == nil {
		return "", false
	}
	ask.answer <- allow
	return ask.who + ": " + ask.procedure, true
}

// Confirming returns sorted descriptions of all pending confirmation prompts for profile.
func (s *Server) Confirming(profile string) []string {
	s.confirms.mu.Lock()
	defer s.confirms.mu.Unlock()
	var out []string
	for code, ask := range s.confirms.waiting {
		if ask.profile == profile {
			out = append(out, code+"  "+ask.who+": "+ask.procedure)
		}
	}
	slices.Sort(out)
	return out
}

// confirmable lists capabilities that require explicit /confirm approval when requested by an unproven grant.
var confirmable = []string{CanLower, CanLock}
