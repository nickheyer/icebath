// The 1Password store on the Secret stores page: a setup job that asks how op signs in and then for the token or the account, a step that
// replaces the token, and the account picker for settings that identify a 1Password account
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

// tokenHelp describes the service account token and where the user creates it
const tokenHelp = "A service account token, made at 1Password.com under Developer › Service accounts."

// byToken and byAccount are the sign-in step IDs for a service account token and for the desktop app sign-in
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

// pickAccount opens the 1Password account picker. It reads the accounts that op knows on this computer when it opens, lists them, and adds
// the account from the setting verbatim when op does not know that account. The account in use starts selected, and when the setting can
// be empty, the empty key clears it
func (o *onepassword) pickAccount(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	// The accounts come as a list over the view that asked for them, unless the user left that view while op was asked
	asking := hub.Top()
	hub.Busy("Reading the accounts of op...")
	return tui.Call(hub, func() (*onepasswordv1.AccountsResponse, error) {
		return o.service.Accounts(kit.Env.Ctx, &onepasswordv1.AccountsRequest{Profile: ask.Profile})
	}, func(listed *onepasswordv1.AccountsResponse) tea.Cmd {
		switch {
		case listed.GetBinaryMissing():
			return hub.Fail("op, the 1Password command line tool, is not installed, so its accounts can't be listed. Get it at " + onepasswordconfig.Docs + ".")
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

// withHeld returns a choice for each account that op knows, then a choice for the held account when op does not know it, for example a
// variable reference such as ${OP_ACCOUNT}. The held choice keeps the verbatim setting text, so picking it leaves the setting unchanged
func withHeld(accounts []*onepasswordv1.Account, held string) []tui.Choice {
	var choices []tui.Choice
	for _, account := range accounts {
		choices = append(choices, tui.Choice{ID: account.GetAddress(), Title: account.GetEmail(), Detail: account.GetAddress()})
	}
	held = strings.TrimSpace(held)
	if held != "" && !slices.ContainsFunc(choices, func(choice tui.Choice) bool { return choice.ID == held }) {
		choices = append(choices, tui.Choice{ID: held, Title: held, Detail: "The account your settings name now"})
	}
	return choices
}

type onepassword struct {
	service onepasswordv1connect.OnePasswordServiceClient
	// settings reads the account setting in use with its verbatim text
	settings configv1connect.ConfigServiceClient
}

// setup sets 1Password up in steps: the sign-in way, then the token or the op account, picked from the accounts that op knows. When a token
// is saved already, only the token step runs, and an empty answer keeps the saved token. icebath saves nothing until op signs in
func (o *onepassword) setup(p *secretsapp.Page, source *secretsv1.Source) tea.Cmd {
	f := p.Kit.Flow(p.Hub, "Set up 1Password")
	if source.GetTokenSet() {
		return o.tokenStep(p, f, source)
	}
	ways := []tui.Choice{
		{ID: byToken, Title: "Service account token", Detail: "Made at 1Password.com and kept in your keys file"},
		{ID: byAccount, Title: "Desktop app sign-in", Detail: "The 1Password app sign-in, through op"},
	}
	return f.Pick("How 1Password signs in.", ways, "", func(choice tui.Choice) tea.Cmd {
		if choice.ID == byToken {
			return o.tokenStep(p, f, source)
		}
		return o.accountStep(p, f)
	})
}

// tokenStep asks for the service account token. When a token is saved already, an empty answer keeps the saved token
func (o *onepassword) tokenStep(p *secretsapp.Page, f *tui.Flow, source *secretsv1.Source) tea.Cmd {
	field := cards.Field{ID: "token", Label: "Token", Kind: cards.FieldSecret, Required: !source.GetTokenSet(),
		Help: tokenHelp + " It is kept in your keys file as " + source.GetTokenEnv() + "."}
	return f.Ask("", []cards.Field{field}, "Set up", func(values map[string]string) tea.Cmd {
		return o.run(p, f, &onepasswordv1.SetupRequest{Token: strings.TrimSpace(values["token"])}, true)
	})
}

// known lists the accounts that op knows, and held is the account setting with its verbatim text. held is empty when the setting is unset
type known struct {
	listed *onepasswordv1.AccountsResponse
	held   string
}

// accountStep asks which known account op signs in to.
func (o *onepassword) accountStep(p *secretsapp.Page, f *tui.Flow) tea.Cmd {
	// The account list opens as the next job step, unless the user left the job while op answered
	asking := p.Hub.Top()
	p.Hub.Busy("Reading the accounts of op...")
	return tui.Call(p.Hub, func() (known, error) {
		listed, err := o.service.Accounts(p.Kit.Env.Ctx, &onepasswordv1.AccountsRequest{Profile: p.Profile})
		if err != nil {
			return known{}, err
		}
		found := known{listed: listed}
		// When the setting cannot be read, held stays empty, so the step treats the op default account as the account in use
		if got, err := o.settings.Get(p.Kit.Env.Ctx, &configv1.GetRequest{Key: onepasswordconfig.Account, Profile: p.Profile}); err == nil {
			_ = yaml.Unmarshal([]byte(got.GetSetting().GetValue()), &found.held)
		}
		return found, nil
	}, func(found known) tea.Cmd {
		listed := found.listed
		switch {
		case listed.GetBinaryMissing():
			return p.Hub.Fail("op, the 1Password command line tool, is not installed. Get it at " + onepasswordconfig.Docs + ", then set up again.")
		case listed.GetError() != "":
			return p.Hub.Fail(listed.GetError())
		case len(listed.GetAccounts()) == 0:
			return p.Hub.Fail("op has no 1Password account on this computer yet. Add an account with op account add, or set up with a token.")
		}
		if p.Hub.Waiting() {
			p.Hub.Quiet()
		}
		if p.Hub.Top() != asking {
			return nil
		}
		choices := withHeld(listed.GetAccounts(), found.held)
		return f.PickVerb("Which account op signs in to.", choices, strings.TrimSpace(found.held), "Set up", func(choice tui.Choice) tea.Cmd {
			return o.run(p, f, &onepasswordv1.SetupRequest{Account: choice.ID}, false)
		})
	})
}

// run sets 1Password up with the answers from the steps and ends the job once op signs in. When 1Password refuses, the job shows the error
// and stays on its last step
func (o *onepassword) run(p *secretsapp.Page, f *tui.Flow, request *onepasswordv1.SetupRequest, token bool) tea.Cmd {
	request.Profile = p.Profile
	p.Hub.Busy("Setting up 1Password...")
	return tui.Call(p.Hub, func() (*onepasswordv1.SetupResponse, error) {
		return o.service.Setup(p.Kit.Env.Ctx, request)
	}, func(set *onepasswordv1.SetupResponse) tea.Cmd {
		switch {
		case set.GetBinaryMissing():
			return p.Hub.Fail("op, the 1Password command line tool, is not installed. Get it at " + onepasswordconfig.Docs + ", then set up again.")
		case set.GetNotSignedIn() && token:
			return p.Hub.Fail("1Password refused the token, so nothing changed.")
		case set.GetNotSignedIn():
			return p.Hub.Fail("op is not signed in to that account. Turn on its sign-in in the 1Password app, then set up again.")
		}
		return tea.Batch(f.End(), p.Done("1Password is on, signed in as "+set.GetIdentity()+"."))
	})
}

// Asks for a new service account token, kept once 1Password takes it
func (o *onepassword) token(p *secretsapp.Page, source *secretsv1.Source) tea.Cmd {
	field := cards.Field{Label: "Token", Kind: cards.FieldSecret,
		Help: tokenHelp + " Replaces the token in " + source.GetTokenEnv() + " after 1Password verifies it."}
	return p.Kit.Ask(p.Hub, "Replace token", field, "Replace", func(token string) tea.Cmd {
		p.Hub.Busy("Checking the token with 1Password...")
		return tui.Call(p.Hub, func() (*onepasswordv1.TokenResponse, error) {
			return o.service.Token(p.Kit.Env.Ctx, &onepasswordv1.TokenRequest{Profile: p.Profile, Token: token, Verify: true})
		}, func(rotated *onepasswordv1.TokenResponse) tea.Cmd {
			switch {
			case rotated.GetBinaryMissing():
				return p.Hub.Fail("op is not installed, so the token can't be checked and nothing changed.")
			case rotated.GetRejected():
				return p.Hub.Fail("1Password refused the token, so nothing changed.")
			case rotated.GetDisabled():
				return p.Done("Kept the new token. 1Password is off, so it is used once you turn it on.")
			}
			return p.Done("1Password uses the new token, signed in as " + rotated.GetIdentity() + ".")
		})
	})
}
