package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// TicketHeader carries a single-use ticket minted over the local control channel. Redeeming it authenticates the client's connection
// for the connection's life.
const TicketHeader = "Icebath-Ticket"

type (
	grantKey struct{}
	linkKey  struct{}
)

// link is one client connection. A ticket redeemed on it authenticates every later request on the same connection.
type link struct {
	mu    sync.Mutex
	grant *Grant
}

// linked attaches a fresh link to a connection's base context.
func linked(ctx context.Context) context.Context {
	return context.WithValue(ctx, linkKey{}, &link{})
}

// Granted returns the grant of the ticket that authenticated the request's connection, or false for a connection authenticated by
// the server password or an in-process client.
func Granted(ctx context.Context) (Grant, bool) {
	grant, ok := ctx.Value(grantKey{}).(Grant)
	return grant, ok
}

// granted redeems the request's ticket header, or recalls the grant its connection redeemed earlier, and attaches the grant to the
// request context. It returns false when the request carries no usable ticket.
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

// Reaches reports whether the request may act for profile: always for the server password and in-process clients, and for a connection
// a ticket authenticated only when its grant reaches profile. Handlers check it for profile names carried in fields other than
// profile, such as the name a rename or delete targets.
func Reaches(ctx context.Context, profile string) bool {
	grant, ok := Granted(ctx)
	return !ok || grant.Reaches(profile)
}

// errDraining refuses a ticket that asked never to attach while the server is stopping.
var errDraining = errors.New("The server is stopping. Connect again once it restarts.")

// Guarded is implemented by registrants whose procedures need a capability beyond a full client connection. A connection a ticket
// authenticated may call a guarded procedure only when its grant carries the capability; every other procedure needs an interactive
// grant. The server password and in-process clients may call everything.
type Guarded interface {
	// Guards maps procedures to the capability each needs, such as profiles:create.
	Guards() map[string]string
}

// guards collects the procedure capabilities registrants declared.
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

// guarded enforces ticket grants on Connect procedures: the capability each procedure needs, and the profile a profile-scoped grant
// reaches.
func guarded(guards map[string]string) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			grant, ok := Granted(ctx)
			if !ok {
				return next(ctx, spec, stream)
			}
			needed, special := guards[spec.Procedure]
			switch {
			case special && !grant.Can(needed):
				return connect.NewError(connect.CodePermissionDenied, "This connection's ticket does not allow "+spec.Procedure+".")
			case !special && grant.Purpose != PurposeInteractive:
				return connect.NewError(connect.CodePermissionDenied, "This connection's ticket allows only "+grant.Purpose+" requests.")
			}
			profile := Window(ctx)
			switch {
			case profile != "" && !grant.Reaches(profile):
				return connect.NewError(connect.CodePermissionDenied, "This connection's ticket is for profile "+grant.Profile+", not "+profile+".")
			case profile == "" && grant.Scope != ScopeHost:
				// A profile-scoped connection that names no profile acts for its grant's profile, never the server's active one.
				ctx = context.WithValue(ctx, windowKey{}, grant.Profile)
			}
			return next(ctx, spec, &scoped{ServerStream: stream, grant: grant})
		}
	}
}

// scoped refuses requests naming a profile a profile-scoped grant does not reach, and fills an empty profile with the grant's.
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
	// Some services carry the profile in a nested scope message, which must not escape the grant either.
	if field := reflected.Descriptor().Fields().ByName("scope"); field != nil && field.Kind() == protoreflect.MessageKind && !field.IsList() &&
		!field.IsMap() && reflected.Has(field) {
		return s.confine(reflected.Mutable(field).Message())
	}
	return nil
}

// confine fills an empty profile field of message with the grant's profile and refuses one the grant does not reach.
func (s *scoped) confine(message protoreflect.Message) error {
	fill(message, s.grant.Profile)
	if profile := stringField(message, "profile"); profile != "" && !s.grant.Reaches(profile) {
		return connect.NewError(connect.CodePermissionDenied, "This connection's ticket is for profile "+s.grant.Profile+", not "+profile+".")
	}
	return nil
}
