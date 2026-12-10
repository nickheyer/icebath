// Package app implements the 1Password store setup flow, token rotation prompt, and account picker for the Secret stores UI.
package app

import (
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	onepasswordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	secretsapp "github.com/nickheyer/icebath/v2/internal/secrets/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	onepasswordv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/onepassword/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/onepassword/v1/onepasswordv1connect"
	secretsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// tokenHelp describes where to create a 1Password service account token.
const tokenHelp = "A service account token, made at 1Password.com under Developer › Service accounts."

// Sign-in step IDs for service account token and desktop app authentication.
const (
	byToken   = "token"
	byAccount = "account"
)

type stores struct{}

func Register(registry *secretsapp.Registry) {
	registry.Register(stores{})
}

func (stores) Stores(conn *connect.Client) []secretsapp.Store {
	o := &onepassword{service: onepasswordv1connect.NewOnePasswordServiceClient(conn), settings: configv1connect.NewConfigServiceClient(conn)}
	return []secretsapp.Store{{Source: onepasswordconfig.Name, Setup: o.setup, Token: o.token,
		Pickers: map[string]tui.Picker{onepasswordconfig.Accounts: {Open: o.pickAccount}}}}
}

// pickAccount opens the 1Password account picker using accounts known to op, preserving any unknown configured account string verbatim.
func (o *onepassword) pickAccount(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	// Show accounts only if the user is still on the requesting view.
	asking := hub.Top()
	hub.Busy("Reading 1Password accounts...")
	return tui.Call(hub, func() (*onepasswordv1.AccountsResponse, error) {
		return o.service.Accounts(kit.Env.Ctx, &onepasswordv1.AccountsRequest{Profile: ask.Profile})
	}, func(listed *onepasswordv1.AccountsResponse) tea.Cmd {
		switch {
		case listed.GetBinaryMissing():
			return hub.Fail("The 1Password CLI (op) is not installed, so accounts cannot be listed. Install it at " + onepasswordconfig.Docs + ".")
		case listed.GetError() != "":
			return hub.Fail(listed.GetError())
		}
		if hub.Waiting() {
			hub.Quiet()
		}
		if hub.Top() != asking {
			return nil
		}
		var held string
		_ = yaml.Unmarshal([]byte(ask.Values[ask.Key]), &held)
		held = strings.TrimSpace(held)
		choices := withHeld(listed.GetAccounts(), held)
		return kit.PickAsked(hub, ask, ask.Title, ask.Intro, "choose", choices, held, func(choice tui.Choice) tea.Cmd {
			return ask.Done(map[string]string{ask.Key: strconv.Quote(choice.ID)})
		})
	})
}

// withHeld builds account choices from op and appends held verbatim when unrecognized (such as ${OP_ACCOUNT}) so selecting it preserves the setting.
func withHeld(accounts []*onepasswordv1.Account, held string) []tui.Choice {
	var choices []tui.Choice
	for _, account := range accounts {
		choices = append(choices, tui.Choice{ID: account.GetAddress(), Title: account.GetEmail(), Detail: account.GetAddress()})
	}
	held = strings.TrimSpace(held)
	if held != "" && !slices.ContainsFunc(choices, func(choice tui.Choice) bool { return choice.ID == held }) {
		choices = append(choices, tui.Choice{ID: held, Title: held, Detail: "Currently configured account"})
	}
	return choices
}

type onepassword struct {
	service onepasswordv1connect.OnePasswordServiceClient
	// settings reads the active account setting verbatim.
	settings configv1connect.ConfigServiceClient
}

// setup guides the user through choosing token or desktop app sign-in and saves settings only after op authenticates.
func (o *onepassword) setup(p *secretsapp.Page, source *secretsv1.Source) tea.Cmd {
	f := p.Kit.Flow(p.Hub, "Set up 1Password")
	if source.GetTokenSet() {
		return o.tokenStep(p, f, source)
	}
	ways := []tui.Choice{
		{ID: byToken, Title: "Service account token", Detail: "Created at 1Password.com and saved in your keys file"},
		{ID: byAccount, Title: "Desktop app sign-in", Detail: "Sign in with the 1Password desktop app via op"},
	}
	return f.Pick("Choose a 1Password sign-in method.", ways, "", func(choice tui.Choice) tea.Cmd {
		if choice.ID == byToken {
			return o.tokenStep(p, f, source)
		}
		return o.accountStep(p, f)
	})
}

// tokenStep prompts for a service account token; leaving it blank when one is saved preserves the existing token.
func (o *onepassword) tokenStep(p *secretsapp.Page, f *tui.Flow, source *secretsv1.Source) tea.Cmd {
	field := cards.Field{ID: "token", Label: "Token", Kind: cards.FieldSecret, Required: !source.GetTokenSet(),
		Help: tokenHelp + " Saved in your keys file as " + source.GetTokenEnv() + "."}
	return f.Ask("", []cards.Field{field}, "Set up", func(values map[string]string) tea.Cmd {
		return o.run(p, f, &onepasswordv1.SetupRequest{Token: strings.TrimSpace(values["token"])}, true)
	})
}

// known pairs accounts returned by op with the verbatim configured account string.
type known struct {
	listed *onepasswordv1.AccountsResponse
	held   string
}

// accountStep prompts the user to select an op account.
func (o *onepassword) accountStep(p *secretsapp.Page, f *tui.Flow) tea.Cmd {
	// Open the account list only if the user is still on this flow step.
	asking := p.Hub.Top()
	p.Hub.Busy("Reading 1Password accounts...")
	return tui.Call(p.Hub, func() (known, error) {
		listed, err := o.service.Accounts(p.Kit.Env.Ctx, &onepasswordv1.AccountsRequest{Profile: p.Profile})
		if err != nil {
			return known{}, err
		}
		found := known{listed: listed}
		// Default to an empty held string if the setting cannot be read, falling back to op's default account.
		if got, err := o.settings.Get(p.Kit.Env.Ctx, &configv1.GetRequest{Key: onepasswordconfig.Account, Profile: p.Profile}); err == nil {
			_ = yaml.Unmarshal([]byte(got.GetSetting().GetValue()), &found.held)
		}
		return found, nil
	}, func(found known) tea.Cmd {
		listed := found.listed
		switch {
		case listed.GetBinaryMissing():
			return p.Hub.Fail("The 1Password CLI (op) is not installed. Install it from " + onepasswordconfig.Docs + " and run setup again.")
		case listed.GetError() != "":
			return p.Hub.Fail(listed.GetError())
		case len(listed.GetAccounts()) == 0:
			return p.Hub.Fail("No 1Password accounts are configured in op. Run 'op account add' or set up with a token.")
		}
		if p.Hub.Waiting() {
			p.Hub.Quiet()
		}
		if p.Hub.Top() != asking {
			return nil
		}
		choices := withHeld(listed.GetAccounts(), found.held)
		return f.PickVerb("Select a 1Password account.", choices, strings.TrimSpace(found.held), "Set up", func(choice tui.Choice) tea.Cmd {
			return o.run(p, f, &onepasswordv1.SetupRequest{Account: choice.ID}, false)
		})
	})
}

// run completes 1Password setup and closes the flow on success, or displays the error on failure.
func (o *onepassword) run(p *secretsapp.Page, f *tui.Flow, request *onepasswordv1.SetupRequest, token bool) tea.Cmd {
	request.Profile = p.Profile
	p.Hub.Busy("Setting up 1Password...")
	return tui.Call(p.Hub, func() (*onepasswordv1.SetupResponse, error) {
		return o.service.Setup(p.Kit.Env.Ctx, request)
	}, func(set *onepasswordv1.SetupResponse) tea.Cmd {
		switch {
		case set.GetBinaryMissing():
			return p.Hub.Fail("The 1Password CLI (op) is not installed. Install it from " + onepasswordconfig.Docs + " and run setup again.")
		case set.GetNotSignedIn() && token:
			return p.Hub.Fail("1Password rejected the token; no changes were made.")
		case set.GetNotSignedIn():
			return p.Hub.Fail("op is not signed in to that account. Enable sign-in in the 1Password app and run setup again.")
		}
		return tea.Batch(f.End(), p.Done("1Password is enabled, signed in as "+set.GetIdentity()+"."))
	})
}

// token prompts for a new service account token and saves it after 1Password verifies it.
func (o *onepassword) token(p *secretsapp.Page, source *secretsv1.Source) tea.Cmd {
	field := cards.Field{Label: "Token", Kind: cards.FieldSecret,
		Help: tokenHelp + " Replaces the token in " + source.GetTokenEnv() + " after verification."}
	return p.Kit.Ask(p.Hub, "Replace token", field, "Replace", func(token string) tea.Cmd {
		p.Hub.Busy("Verifying token with 1Password...")
		return tui.Call(p.Hub, func() (*onepasswordv1.TokenResponse, error) {
			return o.service.Token(p.Kit.Env.Ctx, &onepasswordv1.TokenRequest{Profile: p.Profile, Token: token, Verify: true})
		}, func(rotated *onepasswordv1.TokenResponse) tea.Cmd {
			switch {
			case rotated.GetBinaryMissing():
				return p.Hub.Fail("op is not installed; the token cannot be verified and no changes were made.")
			case rotated.GetRejected():
				return p.Hub.Fail("1Password rejected the token; no changes were made.")
			case rotated.GetDisabled():
				return p.Done("Saved the new token. 1Password is disabled; it will take effect when enabled.")
			}
			return p.Done("1Password updated with the new token, signed in as " + rotated.GetIdentity() + ".")
		})
	})
}
