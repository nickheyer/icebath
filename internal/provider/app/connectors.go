package app

import (
	"context"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/registry"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Target is the account that a connection method signs in, for one provider in the profile
type Target struct {
	// Profile is the profile that has the provider. Empty selects the profile in use
	Profile  string
	Provider *providerv1.Provider
	// Account is the account to sign in again. It is nil when the method connects a new account
	Account *providerv1.Account
	// Title is the name that the user gave a new account. When it is empty, the server picks the account name from the signed-in identity or
	// the connection method
	Title string
	// Hub is the dialog for the page that started the connection method. Next shows the method page there as the next step in its job, so
	// the trail continues and esc goes back a step
	Hub  *cards.Hub
	Next func(step wm.Card) tea.Cmd
	// Keeps what the way gave in the account, adding the provider first when the job adds it: the account as kept
	Keep func(ctx context.Context, fields map[string]any, identity string) (*providerv1.Account, error)
	// Done runs on the page after the account is saved, for example to end its job and report the result
	Done func(account *providerv1.Account) tea.Cmd
	// Getenv reads the profile variables on this computer. A sign-in that the method runs here reads them, for example for its proxy
	Getenv httpx.Env
}

// Label returns the account display name, or the name that the user gave a new account until that account exists
func (t Target) Label() string {
	if t.Account != nil {
		return t.Account.GetTitle()
	}
	return t.Title
}

// Way to sign an account in from the app besides pasting an API key, such as a browser sign in
type Way struct {
	// Shown as a choice when there is more than one way, such as "Subscription"
	Title string
	// Kind is the sign-in type that the sign-in declares, for example oauth for a browser sign-in
	Kind string
	Open func(kit *tui.Kit, target Target) tea.Cmd
}

// Page is a screen that a plugin adds to its provider page in /providers, such as a local engine and model manager.
type Page struct {
	Title string
	About string
	Keys  []string
	Open  func(kit *tui.Kit, hub *cards.Hub, profile string, provider *providerv1.Provider) tea.Cmd
}

// Connector defines the connection methods and subpages that a plugin adds for one provider kind.
type Connector struct {
	// Kind of provider, by the name of its spec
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

// Connectors plugins register, read by the providers screen
type Connectors struct {
	Registry
}

func New() *Connectors {
	return &Connectors{}
}
