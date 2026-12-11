package gateway

import (
	"context"
	"slices"
	"sort"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	connectorconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/connector/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/connector/wire"
)

// Linked is a profile's connector link as account linking sees it.
type Linked struct {
	// Configured reports a relay URL on a connector chat app that is on; Connected a live, handshook link.
	Configured, Connected bool
	// Exclusive reports that the connector carries every chat, so chat apps the agent would connect itself stay off. Revoked reports
	// that the connector revoked the link's credentials, which keeps it off until new ones arrive. Pending reports that the link holds
	// no credentials yet; Problem then says why and whether they can be requested.
	Exclusive, Revoked, Pending bool
	// Who governs account linking ("connector", another service the connector names, or "unknown"), and why credentials or account
	// details are missing.
	ManagedBy, Problem string
	Apps               []App
}

// App is one fronted chat app: the capabilities its descriptor advertised, once negotiated, the shared bot address and the accounts
// linked to this agent.
type App struct {
	Platform, Bot string
	// Descriptor is the zero value before the first handshake.
	Descriptor wire.Descriptor
	Accounts   []wire.Account
}

// Code is a minted link code and how to redeem it.
type Code struct {
	Platform, Code, Command, Expires, Bot string
}

// manager returns the management client for cfg's connector, authenticated with the link's credentials. Codes are minted with the
// per-gateway secret, which only the link holds, so a profile whose link has none yet is told to wait.
func (a *Apps) manager(cfg *config.Config) (wire.Manager, settings, error) {
	s := read(cfg)
	if s.dial == "" {
		return wire.Manager{}, s, &wire.LinkError{Code: wire.LinkUnconfigured, Message: "No connector is set up for this agent. Set Relay URL in the connector chat app settings."}
	}
	if !cfg.GetBool(gatewayconfig.Enabled(connectorconfig.Name)) {
		return wire.Manager{}, s, &wire.LinkError{Code: wire.LinkUnconfigured, Message: "The connector chat app is turned off for this agent. Turn it on to link accounts."}
	}
	credentials := s.pinned
	if !credentials.Ready() {
		a.mu.Lock()
		if p := a.profiles[cfg.Profile()]; p != nil {
			credentials = p.issued[s.dial+"\x00"+s.gatewayID]
		}
		a.mu.Unlock()
	}
	if !credentials.Ready() {
		return wire.Manager{}, s, &wire.LinkError{Code: wire.LinkUnprovisioned,
			Message: "This agent has not received connector credentials yet. Wait a minute and try again."}
	}
	return wire.Manager{Connector: wire.NewConnector(s.dial, gateway.Env(cfg)), Credentials: credentials}, s, nil
}

// Linking reports the profile's connector link: per fronted chat app the negotiated capabilities, the shared bot address and the
// linked accounts. The list survives a failure to learn who manages linking, which minting asks again and refuses on.
func (a *Apps) Linking(ctx context.Context, cfg *config.Config) Linked {
	s := read(cfg)
	out := Linked{Configured: s.dial != "" && cfg.GetBool(gatewayconfig.Enabled(connectorconfig.Name)), ManagedBy: "connector"}
	if !out.Configured {
		return out
	}
	out.Exclusive = exclusive(cfg)
	a.mu.Lock()
	p := a.profiles[cfg.Profile()]
	var live *conn
	credentials := s.pinned
	if p != nil {
		live, out.Problem = p.live, p.problem
		if !credentials.Ready() {
			credentials = p.issued[s.dial+"\x00"+s.gatewayID]
		}
		out.Revoked = credentials.Ready() && p.revoked[fingerprint(credentials)]
	}
	a.mu.Unlock()
	out.Pending = !credentials.Ready()
	if out.Pending && s.provider.URL == "" {
		out.Problem = cmpText(out.Problem, wire.ErrNoIdentity.Error())
	}
	if out.Revoked {
		out.Problem = cmpText(wire.ErrRevoked.Error(), out.Problem)
	}
	if live != nil {
		out.Connected = live.transport.Connected()
	}
	fronted := s.fronted()
	for _, platform := range fronted {
		app := App{Platform: platform, Bot: wire.BotURL(platform, s.bots[platform], "")}
		if live != nil {
			if descriptor, ok := live.transport.Descriptor(platform); ok {
				app.Descriptor = descriptor
				app.Descriptor.Ops = slices.Clone(descriptor.Ops)
			}
		}
		out.Apps = append(out.Apps, app)
	}
	manager, _, err := a.manager(cfg)
	if err != nil {
		out.Problem = cmpText(out.Problem, err.Error())
		return out
	}
	if by, err := manager.ManagedBy(ctx); err != nil {
		out.ManagedBy = "unknown"
	} else {
		out.ManagedBy = by
	}
	accounts, err := manager.Accounts(ctx, fronted)
	if err != nil {
		out.Problem = cmpText(out.Problem, err.Error())
		return out
	}
	for i := range out.Apps {
		out.Apps[i].Accounts = accounts[out.Apps[i].Platform]
	}
	return out
}

// RequestLink mints a one-time code that binds the chat account which sends "/link <code>" to the shared bot to this agent.
func (a *Apps) RequestLink(ctx context.Context, cfg *config.Config, platform string) (Code, error) {
	manager, s, err := a.manager(cfg)
	if err != nil {
		return Code{}, err
	}
	if !slices.Contains(s.fronted(), platform) {
		return Code{}, &wire.LinkError{Code: wire.LinkNotFronted, Message: "The connector does not carry " + platform + " for this agent."}
	}
	code, err := manager.RequestLink(ctx, platform)
	if err != nil {
		return Code{}, err
	}
	return Code{Platform: platform, Code: code.Code, Command: "/link " + code.Code, Expires: code.Expires,
		Bot: wire.BotURL(platform, s.bots[platform], code.Code)}, nil
}

// LinkState reports whether a link code is still waiting to be redeemed.
func (a *Apps) LinkState(ctx context.Context, cfg *config.Config, code string) (string, string, error) {
	manager, _, err := a.manager(cfg)
	if err != nil {
		return "", "", err
	}
	return manager.LinkState(ctx, code)
}

// Unlink removes a linked chat account from this agent.
func (a *Apps) Unlink(ctx context.Context, cfg *config.Config, platform, user string) error {
	manager, _, err := a.manager(cfg)
	if err != nil {
		return err
	}
	return manager.Unlink(ctx, platform, user)
}

// Fronted returns the chat apps cfg's connector carries, sorted.
func Fronted(cfg *config.Config) []string {
	out := read(cfg).fronted()
	sort.Strings(out)
	return out
}

// cmpText joins two problems, either of which may be blank.
func cmpText(first, second string) string {
	switch {
	case first == "":
		return second
	case second == "" || first == second:
		return first
	}
	return first + " " + second
}
