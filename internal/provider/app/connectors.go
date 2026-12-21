package app

import (
	"context"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/registry"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Target describes the provider and account destination for a connection flow.
type Target struct {
	// Profile is the target profile name, or empty to use the active profile.
	Profile  string
	Provider *providerv1.Provider
	// Account is the existing account to reconnect, or nil when adding a new account.
	Account *providerv1.Account
	// Title is the user-supplied name for a new account, or empty to generate a default name.
	Title string
	// Hub and Next allow the flow to push steps onto the caller's dialog stack.
	Hub  *cards.Hub
	Next func(step wm.Card) tea.Cmd
	// Keep persists the credential fields and identity that this app holds into the target account: a pasted key, or the result of
	// a sign-in the app ran itself. A sign-in the server runs is saved by the server and never passes through Keep.
	Keep func(ctx context.Context, fields map[string]any, identity string) (*providerv1.Account, error)
	// Saved is told the provider a sign-in the server ran saved its account to, which the sign-in may have added. Nil when nobody asks.
	Saved func(provider *providerv1.Provider)
	// Done runs after the account is saved to close the flow and refresh parent views.
	Done func(account *providerv1.Account) tea.Cmd
}

// Label returns the account title, or the pending Title for a new account.
func (t Target) Label() string {
	if t.Account != nil {
		return t.Account.GetTitle()
	}
	return t.Title
}

// Way defines an interactive or external account connection method besides pasting an API key.
type Way struct {
	// Title is the menu label shown when multiple methods are available.
	Title string
	// About is an optional short description shown beside Title.
	About string
	// Kind identifies the authentication mechanism (e.g. "oauth").
	Kind string
	Open func(kit *tui.Kit, target Target) tea.Cmd
}

// Page defines a plugin-provided subpage under /providers (e.g. a local model manager).
type Page struct {
	Title string
	About string
	Keys  []string
	Open  func(kit *tui.Kit, hub *cards.Hub, profile string, provider *providerv1.Provider) tea.Cmd
}

// Connector defines the connection methods and subpages that a plugin adds for one provider kind.
type Connector struct {
	// Spec is the provider spec name.
	Spec  string
	Ways  []Way
	Pages []Page
}

type Registrant interface {
	Connectors(conn *connect.Client) []Connector
}

type Registry struct {
	registrants registry.List[Registrant]
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants.Register(registrant)
}

func (r *Registry) Connectors(conn *connect.Client) []Connector {
	var connectors []Connector
	for _, registrant := range r.registrants.All() {
		connectors = append(connectors, registrant.Connectors(conn)...)
	}
	return connectors
}

// Connectors aggregates registered provider connection flows and subpages.
type Connectors struct {
	Registry
}

func New() *Connectors {
	return &Connectors{}
}
