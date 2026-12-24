package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// TicketHeader carries a single-use ticket minted over the local control channel. Redeeming it
// authenticates the client connection for its lifetime.
const TicketHeader = "Icebath-Ticket"

type (
	grantKey struct{}
	linkKey  struct{}
)

// link tracks per-connection ticket state so redeeming a ticket authenticates later requests on
// the same connection.
type link struct {
	mu    sync.Mutex
	grant *Grant
	// judged tracks whether socket ownership was checked, and agent holds the matched agent PID or 0.
	judged bool
	agent  int
}

// linked attaches a fresh link to a connection's base context.
func linked(ctx context.Context) context.Context {
	return context.WithValue(ctx, linkKey{}, &link{})
}

// Granted returns the ticket grant that authenticated the connection, or false for password or
// in-process connections.
func Granted(ctx context.Context) (Grant, bool) {
	grant, ok := ctx.Value(grantKey{}).(Grant)
	return grant, ok
}

// Scoped reports whether the connection uses a profile-scoped ticket and returns a predicate
// testing whether a given profile is allowed. Host-wide and other-profile resources are hidden
// from profile-scoped connections. An HTTP API request authenticated by a profile's API key is scoped to that profile, and its
// predicate is Reaches.
func Scoped(ctx context.Context) (reaches func(profile string) bool, scoped bool) {
	if confined(ctx) != "" {
		return func(profile string) bool { return Reaches(ctx, profile) }, true
	}
	grant, ok := Granted(ctx)
	if !ok || grant.Scope == ScopeHost {
		return nil, false
	}
	return grant.Reaches, true
}

// streamsMost caps concurrent streams on a single HTTP/2 connection. Because a ticket authenticates
// one connection, local windows multiplex all calls and watches over it and wait at the limit
// rather than opening a second connection. The cap is well above typical multi-pane usage.
const streamsMost = 4096

// granted redeems the request's ticket header (or reuses the connection's redeemed grant) and
// attaches it to the request context. It returns false if no usable ticket is present.
func (s *Server) granted(r *http.Request) (*http.Request, bool, error) {
	conn, _ := r.Context().Value(linkKey{}).(*link)
	text := strings.TrimSpace(r.Header.Get(TicketHeader))
	if conn != nil {
		conn.mu.Lock()
		defer conn.mu.Unlock()
		if conn.grant != nil {
			return r.WithContext(context.WithValue(r.Context(), grantKey{}, *conn.grant)), true, nil
		}
	}
	tickets := s.tickets.Load()
	if text == "" || tickets == nil {
		return r, false, nil
	}
	grant, err := tickets.Spend(text, strings.TrimSpace(r.Header.Get(ProfileHeader)))
	if err != nil {
		return r, false, err
	}
	if grant.RefuseDrain && s.control.get() == StateDraining {
		return r, false, errDraining
	}
	if conn != nil {
		conn.grant = &grant
	}
	return r.WithContext(context.WithValue(r.Context(), grantKey{}, grant)), true, nil
}

// Reaches reports whether ctx is allowed to act on profile. Password and in-process clients always
// return true, while ticketed connections are checked against their grant scope. Handlers use this
// for profile names carried outside the standard profile field (such as rename or delete targets). An HTTP API request authenticated by
// a profile's API key reaches that profile only, and a ticket its connection also carries narrows that further.
func Reaches(ctx context.Context, profile string) bool {
	if own := confined(ctx); own != "" && own != profile {
		return false
	}
	grant, ok := Granted(ctx)
	return !ok || grant.Reaches(profile)
}

// errDraining rejects tickets that opted out of connecting while the server is draining.
var errDraining = errors.New("The server is stopping. Connect again once it restarts.")

// Local reports whether ctx comes from a non-agent local process under this user account: either
// in-process or authenticated via a local control-channel ticket minted for itself. Password
// logins, web login-subject tickets, and agent-spawned processes return false.
func Local(ctx context.Context) bool {
	if Own(ctx) {
		return true
	}
	grant, ticketed := Granted(ctx)
	return ticketed && !grant.Agent && !strings.HasPrefix(grant.Subject, LoginSubjectPrefix)
}

// Elsewhere reports whether nothing shows the caller is on the server's computer: it is neither in-process nor authenticated by a
// ticket minted over this computer's control channel for itself. A password says nothing of where its client runs, so a password
// connection counts as elsewhere.
func Elsewhere(ctx context.Context) bool {
	return !Local(ctx)
}

// Here reports whether ctx is a local, host-scoped interactive caller (in-process or a local
// interactive host-scope ticket). Host-level operations such as managing the background service
// or installing packages require Here. Password logins, profile-scoped connections, web login
// tickets, and agent-spawned processes return false.
func Here(ctx context.Context) bool {
	if Own(ctx) {
		return true
	}
	grant, ticketed := Granted(ctx)
	return ticketed && Local(ctx) && grant.Purpose == PurposeInteractive && grant.Scope == ScopeHost
}

// Guarded is implemented by registrants with procedures that require specific capabilities.
// Ticketed connections must hold the listed capability for guarded procedures and an interactive
// grant for all other procedures. Password and in-process clients bypass capability checks.
// Agent grants never receive CanApprove, CanLower, or CanLock. For unproven local callers,
// CanApprove is rejected and CanLower/CanLock wait for /confirm in a window.
type Guarded interface {
	// Guards maps Connect procedure paths to required capabilities (for example, "profiles:create").
	Guards() map[string]string
}

// guards collects procedure capability requirements from all registrants.
func (s *Server) guards() map[string]string {
	all := map[string]string{}
	for _, registrant := range s.registrants {
		if guarded, ok := registrant.(Guarded); ok {
			for procedure, capability := range guarded.Guards() {
				all[procedure] = capability
			}
		}
	}
	return all
}

// Guarding lists the procedures the server holds to one of capabilities. The approvals guard refuses an agent command that calls one.
func (s *Server) Guarding(capabilities ...string) []string {
	var out []string
	for procedure, capability := range s.guards() {
		if slices.Contains(capabilities, capability) {
			out = append(out, procedure)
		}
	}
	return out
}

// procedureName formats a Connect procedure path as "Service.Method" for error messages.
func procedureName(procedure string) string {
	service, method, _ := strings.Cut(strings.TrimPrefix(procedure, "/"), "/")
	if at := strings.LastIndexByte(service, '.'); at >= 0 {
		service = service[at+1:]
	}
	return service + "." + method
}

// guarded returns an interceptor enforcing ticket capabilities, agent read-only limits, interactive
// confirmation for unproven callers, and profile scope confinement.
func (s *Server) guarded(guards map[string]string, reads map[string]bool) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			grant, ok := Granted(ctx)
			if !ok {
				return next(ctx, spec, stream)
			}
			needed, special := guards[spec.Procedure]
			if grant.Agent && (special || !reads[spec.Procedure]) {
				return agentRefusal(procedureName(spec.Procedure))
			}
			// The profile a request names is judged before a guard waits for /confirm, so a window is never asked to confirm a
			// request for a profile the ticket does not reach, which would be refused once confirmed.
			profile := Window(ctx)
			switch {
			case profile != "" && !grant.Reaches(profile):
				return connect.NewError(connect.CodePermissionDenied, "This connection's ticket is for profile "+grant.Profile+", not "+profile+".")
			case profile == "" && grant.Scope != ScopeHost:
				// When a profile-scoped connection omits a profile header, fall back to its granted profile.
				ctx = context.WithValue(ctx, windowKey{}, grant.Profile)
			}
			// An agent's grant reaching here asks for a procedure it may read, which no guard holds, and is for interactive use (Tickets.Mint,
			// agentGrant), so neither case below holds it.
			switch {
			case special:
				if err := s.demand(ctx, grant, needed, spec.Procedure, procedureName(spec.Procedure)); err != nil {
					return err
				}
			case grant.Purpose != PurposeInteractive:
				return connect.NewError(connect.CodePermissionDenied, "This connection's ticket allows only "+grant.Purpose+" requests.")
			}
			return next(ctx, spec, &scoped{ServerStream: stream, grant: grant})
		}
	}
}

// demand holds a ticketed request to capability, as a guard does (Guarded): an agent process and a ticket without the capability are
// refused, and a caller nothing proves the user started is refused a prompt answer (CanApprove) and waits for /confirm in a window before
// a protection is lowered (CanLower, CanLock). path is the procedure the refusal of a missing capability names, and name what the
// other refusals and the /confirm notice call the request. A request that did not reach a server has a nil s: a seated grant still passes
// (proven), and no window is there to confirm anything else.
func (s *Server) demand(ctx context.Context, grant Grant, capability, path, name string) error {
	switch {
	case grant.Agent:
		return agentRefusal(name)
	case !grant.Can(capability):
		return connect.NewError(connect.CodePermissionDenied, "This connection's ticket does not allow "+path+".")
	case capability != CanApprove && !slices.Contains(confirmable, capability):
		return nil
	case s.proven(ctx, grant):
		return nil
	case capability == CanApprove:
		// Only a proven local terminal or a client that answers server requests can answer interactive session prompts.
		return connect.NewError(connect.CodePermissionDenied, name+" responds to a session prompt, and icebath cannot verify that you "+
			"started this client because it has no controlling terminal and does not answer server requests. Answer from a client "+
			"that answers server requests.")
	case s == nil:
		return connect.NewError(connect.CodePermissionDenied, name+" lowers a protection, and "+unprovenGuard)
	}
	return s.confirm(ctx, grant, name)
}

// Demand holds the request in ctx to capability from inside its handler, by the rules a guard applies (Guarded), for a procedure that
// needs the capability for some of its requests only, such as one whose flag approves hooks or whose command answers a prompt, or for a
// command run through another procedure. what names the request in the refusals and the /confirm notice, the procedure when empty.
// Password and in-process callers, which no guard holds, pass.
func Demand(ctx context.Context, capability, what string) error {
	grant, ok := Granted(ctx)
	if !ok {
		return nil
	}
	path := "this request"
	if info, found := connect.CallInfoForServerContext(ctx); found && info.Spec.Procedure != "" {
		path = info.Spec.Procedure
		if what == "" {
			what = procedureName(path)
		}
	}
	if what == "" {
		what = "This request"
	}
	s, _ := ctx.Value(sharingKey{}).(*Server)
	return s.demand(ctx, grant, capability, path, what)
}

// scoped rejects messages targeting a profile outside the grant's scope and fills empty profile fields.
type scoped struct {
	connect.ServerStream
	grant Grant
}

func (s *scoped) Receive(msg any) error {
	if err := s.ServerStream.Receive(msg); err != nil {
		return err
	}
	message, ok := msg.(proto.Message)
	if !ok || s.grant.Scope == ScopeHost {
		return nil
	}
	reflected := message.ProtoReflect()
	if err := s.confine(reflected); err != nil {
		return err
	}
	// Confine nested scope messages used by some services as well.
	if field := reflected.Descriptor().Fields().ByName("scope"); field != nil && field.Kind() == protoreflect.MessageKind && !field.IsList() &&
		!field.IsMap() && reflected.Has(field) {
		return s.confine(reflected.Mutable(field).Message())
	}
	return nil
}

// confine fills an empty profile field with the grant's profile and rejects out-of-scope profiles.
func (s *scoped) confine(message protoreflect.Message) error {
	fill(message, s.grant.Profile)
	if profile := stringField(message, "profile"); profile != "" && !s.grant.Reaches(profile) {
		return connect.NewError(connect.CodePermissionDenied, "This connection's ticket is for profile "+s.grant.Profile+", not "+profile+".")
	}
	return nil
}
