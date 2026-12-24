// Package rpcerr reads the errors an icebath server answers with. It says them in a person's language, and it decodes the typed
// details a server attaches so a program branches on what failed instead of on the words of the message.
//
// A server attaches two kinds of detail. A message detail is a protobuf message: icebath.sessions.v1.Refusal (Refusal),
// icebath.sessions.v1.ImportErrors (ImportProblems) and icebath.plugins.mcp.v1.Refusal (MCPRefusal). A code detail carries nothing but
// its type, which names what failed: the Config and Agent constants of this package. A program in another language reads the same
// details from the error's "details" list on the Connect protocol, or from google.rpc.Status details on gRPC, each as a type name and
// the bytes of its message, empty for a code detail.
package rpcerr

import (
	"context"
	"errors"
	"slices"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Codes of the details ConfigService attaches when it refuses a write or a check, also answered as ValidateResponse.refusal.
const (
	// ConfigLocked refuses a key that managed or declarative configuration, or a package manager, holds.
	ConfigLocked = "config_key_locked"
	// ConfigIgnored refuses a write while the user's settings files are ignored.
	ConfigIgnored = "config_ignored"
	// ConfigMasked refuses a write that would store the masked copy of a secret.
	ConfigMasked = "config_masked"
	// ConfigPhantom refuses a key that conflicts with a dotted sibling key.
	ConfigPhantom = "config_phantom"
	// ConfigUnreadable refuses a write while a settings file cannot be read or parsed.
	ConfigUnreadable = "config_unreadable"
	// ConfigProfileGone refuses a write to a profile whose folder no longer exists.
	ConfigProfileGone = "config_profile_gone"
	// ConfigCustom refuses a write to a setting only the service its domain names changes.
	ConfigCustom = "config_custom"
	// ConfigConsent refuses turning on a toggle that asks for consent when the request did not say the person confirmed it.
	ConfigConsent = "config_consent"
)

// Codes of the details AgentService attaches when a message cannot be sent to a model.
const (
	// AgentNeedsModel refuses a message while no model is configured.
	AgentNeedsModel = "icebath.agent.NeedsModel"
	// AgentProviderNotConfigured refuses a message while no provider route can serve it.
	AgentProviderNotConfigured = "icebath.agent.ProviderNotConfigured"
	// AgentProviderCredentialsExhausted refuses a message while every credential of the provider is out of credit.
	AgentProviderCredentialsExhausted = "icebath.agent.ProviderCredentialsExhausted"
	// AgentProviderRateLimited refuses a message while every credential of the provider waits out a rate limit.
	AgentProviderRateLimited = "icebath.agent.ProviderRateLimited"
	// AgentProviderSignIn refuses a message while the provider needs the person to sign in again.
	AgentProviderSignIn = "icebath.agent.ProviderSignIn"
)

// Reason formats err using the language stored on ctx, defaulting to English.
func Reason(ctx context.Context, err error) string {
	return In(lang.Of(ctx), err)
}

// In formats err in l, returning the server message for Connect errors or a localized error string otherwise.
func In(l *lang.Language, err error) string {
	if failure, ok := errors.AsType[*connect.Error](err); ok {
		return failure.Message()
	}
	return l.Error(err)
}

// Failure is a server error in its typed form.
type Failure struct {
	// Code is the RPC status code.
	Code connect.Code
	// Message is the server's sentence: what failed and what to do about it.
	Message string
	// Kinds holds the type of every detail, in order: a message's full name, or the code of a code detail.
	Kinds []string
	// Refusal is the session store's refusal, nil when the error carries none.
	Refusal *sessionsv1.Refusal
	// Import holds the problem of each session a refused import named, nil when the error carries none.
	Import *sessionsv1.ImportErrors
	// MCP is the refusal of an MCP connection operation, nil when the error carries none.
	MCP *mcpv1.Refusal
}

// Typed returns the first Connect error in err's chain in its typed form, with every detail the errors of the chain carry, and false
// when the chain holds no Connect error. It is for a client program, which branches on Code, Kinds and the decoded messages.
func Typed(err error) (Failure, bool) {
	failure, ok := errors.AsType[*connect.Error](err)
	if !ok || failure == nil {
		return Failure{}, false
	}
	typed := Failure{Code: failure.Code(), Message: failure.Message(), Kinds: Kinds(err)}
	typed.Refusal, _ = Refusal(err)
	typed.Import, _ = ImportProblems(err)
	typed.MCP, _ = MCPRefusal(err)
	return typed, true
}

// Detail returns the first detail of message type T the Connect errors in err's chain carry, decoded, and whether there is one. A
// detail of another type, a code detail and a detail whose bytes do not decode are passed over.
func Detail[T proto.Message](err error) (T, bool) {
	var found T
	ok := connected(err, func(failure *connect.Error) bool {
		for _, detail := range failure.Details() {
			if detail == nil {
				continue
			}
			message, decodeErr := connectproto.UnmarshalErrorDetail(detail)
			if typed, ok := message.(T); decodeErr == nil && ok {
				found = typed
				return true
			}
		}
		return false
	})
	return found, ok
}

// Refusal returns the session store's refusal err carries (icebath.sessions.v1.Refusal): the reason a client branches on, such as
// "stale_epoch" or "revision_conflict", the field or check that failed, a short explanation and the session whose work caused it.
func Refusal(err error) (*sessionsv1.Refusal, bool) {
	return Detail[*sessionsv1.Refusal](err)
}

// ImportProblems returns the problem of each session a refused import named (icebath.sessions.v1.ImportErrors): its index in the
// batch, what is wrong with it, and its session ID when the batch gave one.
func ImportProblems(err error) (*sessionsv1.ImportErrors, bool) {
	return Detail[*sessionsv1.ImportErrors](err)
}

// MCPRefusal returns the reason an MCP connection operation was refused (icebath.plugins.mcp.v1.Refusal).
func MCPRefusal(err error) (*mcpv1.Refusal, bool) {
	return Detail[*mcpv1.Refusal](err)
}

// Kinds returns the type of every detail the Connect errors in err's chain carry, in order: the full name of a message detail, such
// as "icebath.sessions.v1.Refusal", or the code of a code detail, such as ConfigLocked.
func Kinds(err error) []string {
	var kinds []string
	connected(err, func(failure *connect.Error) bool {
		for _, detail := range failure.Details() {
			if detail != nil && detail.Type != "" {
				kinds = append(kinds, detail.Type)
			}
		}
		return false
	})
	return kinds
}

// Marked reports whether a Connect error in err's chain carries a detail of type kind, such as ConfigConsent or AgentNeedsModel.
func Marked(err error, kind string) bool {
	return slices.Contains(Kinds(err), kind)
}

// connected calls visit with every Connect error in err's chain, the branches of a joined error included, until visit reports true,
// and reports whether it did. The chain ends at a Connect error a server answered: an in-process call keeps the server's own causes below
// it, which a call over the network never carries, so a program reads the same details from both.
func connected(err error, visit func(*connect.Error) bool) bool {
	for err != nil {
		if failure, ok := err.(*connect.Error); ok && failure != nil {
			if visit(failure) {
				return true
			}
			if failure.IsRemote() {
				return false
			}
		}
		switch wrapped := err.(type) {
		case interface{ Unwrap() error }:
			err = wrapped.Unwrap()
		case interface{ Unwrap() []error }:
			for _, inner := range wrapped.Unwrap() {
				if connected(inner, visit) {
					return true
				}
			}
			return false
		default:
			return false
		}
	}
	return false
}
