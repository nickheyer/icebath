package icebath

import (
	"slices"

	"connectrpc.com/connect/v2"

	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/rpcerr"
)

// Types of the code details a server attaches to a refusal, which Refusal.Kinds lists and Refusal.Marked finds: the detail is its type
// alone, and names what was refused. A program in another language finds them as the type of each entry of the error's details.
const (
	// DetailConfigLocked refuses a setting that managed or declarative configuration, or a package manager, holds
	DetailConfigLocked = rpcerr.ConfigLocked
	// DetailConfigIgnored refuses a write while the user's settings files are ignored
	DetailConfigIgnored = rpcerr.ConfigIgnored
	// DetailConfigMasked refuses a write that would store the masked copy of a secret
	DetailConfigMasked = rpcerr.ConfigMasked
	// DetailConfigPhantom refuses a key that a dotted sibling key shadows
	DetailConfigPhantom = rpcerr.ConfigPhantom
	// DetailConfigUnreadable refuses a write while a settings file cannot be read
	DetailConfigUnreadable = rpcerr.ConfigUnreadable
	// DetailConfigProfileGone refuses a write to a profile whose folder no longer exists
	DetailConfigProfileGone = rpcerr.ConfigProfileGone
	// DetailConfigCustom refuses a write to a setting only the service its domain names changes
	DetailConfigCustom = rpcerr.ConfigCustom
	// DetailConfigConsent refuses turning on a toggle that asks for consent when the write did not say the person confirmed it. The
	// message is the consent text: a program asks the person and saves again with the consent given
	DetailConfigConsent = rpcerr.ConfigConsent
	// DetailAgentNeedsModel refuses a message while no model is chosen
	DetailAgentNeedsModel = rpcerr.AgentNeedsModel
	// DetailAgentProviderNotConfigured refuses a message while no provider can serve it
	DetailAgentProviderNotConfigured = rpcerr.AgentProviderNotConfigured
	// DetailAgentProviderCredentialsExhausted refuses a message while every credential of the provider is out of credit
	DetailAgentProviderCredentialsExhausted = rpcerr.AgentProviderCredentialsExhausted
	// DetailAgentProviderRateLimited refuses a message while every credential of the provider waits out a rate limit
	DetailAgentProviderRateLimited = rpcerr.AgentProviderRateLimited
	// DetailAgentProviderSignIn refuses a message while the provider needs the person to sign in again
	DetailAgentProviderSignIn = rpcerr.AgentProviderSignIn
)

// Refusal is an error a server answered, in its typed form: the code, the sentence, and every detail the server attached, decoded, so
// a program branches on what was refused instead of on the words of the message.
type Refusal struct {
	// Code is the RPC status code
	Code connect.Code
	// Message is the server's sentence: what failed and what to do about it, in the window's language
	Message string
	// Kinds holds the type of every detail, in order: the full name of a message detail, such as icebath.sessions.v1.Refusal, or the
	// code of a code detail, such as DetailConfigConsent
	Kinds []string
	// Session is the session store's refusal, with the reason a program branches on, such as stale_epoch or revision_conflict, the
	// field or check that failed and the session whose work caused it. Nil when the error carries none
	Session *sessionsv1.Refusal
	// Import holds the problem of each session a refused import named. Nil when the error carries none
	Import *sessionsv1.ImportErrors
	// MCP is the reason an MCP connection operation was refused. Nil when the error carries none
	MCP *mcpv1.Refusal
}

// RefusalOf returns the first error a server answered in err's chain in its typed form, with every detail the errors of the chain carry,
// and false when the chain holds no such error. Every call through Client.Conn fails with such an error when the server refuses it, and
// so does every helper of this package that makes a call, which keeps the server's error in the chain of the error it returns. A call
// the client itself ended carries the code Unavailable with ErrMoved or ErrClosed as its cause, which errors.Is finds, and an error that
// never reached a server, such as a refusal to overwrite a file on this computer, is no refusal.
func RefusalOf(err error) (*Refusal, bool) {
	typed, ok := rpcerr.Typed(err)
	if !ok {
		return nil, false
	}
	return &Refusal{Code: typed.Code, Message: typed.Message, Kinds: typed.Kinds, Session: typed.Refusal, Import: typed.Import,
		MCP: typed.MCP}, true
}

// Marked reports whether the refusal carries a detail of type kind, such as DetailConfigConsent or icebath.sessions.v1.Refusal.
func (r *Refusal) Marked(kind string) bool {
	return r != nil && slices.Contains(r.Kinds, kind)
}
