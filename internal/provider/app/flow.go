package app

import (
	"cmp"
	"context"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// job is a task in steps over the hub, with one title for every step: a list with headings, a form or a sign-in page. Esc returns to the
// previous step unchanged, and from the first step it leaves the job.
type job struct {
	*tui.Flow
	title string
}

func newJob(kit *tui.Kit, hub *cards.Hub, title string) *job {
	return &job{Flow: kit.Flow(hub, title), title: title}
}

// detected reports whether a credential for the provider type was found on this computer: an API key in the environment, another
// program's sign-in, or a saved credential. A type that does not need a credential is not detected.
func detected(spec *providerv1.Spec) bool {
	switch spec.GetDetectedOrigin() {
	case providerv1.Origin_ORIGIN_SAVED, providerv1.Origin_ORIGIN_ENVIRONMENT, providerv1.Origin_ORIGIN_EXTERNAL:
		return true
	}
	return false
}

// kindGroup returns a provider type's place among the add list's groups, and the group heading. A type its plugin ranks among the
// well-known types goes under Popular.
func kindGroup(spec *providerv1.Spec) (int, string) {
	switch {
	case detected(spec) && len(spec.GetProviders()) == 0:
		return 0, "Found on this computer"
	case spec.GetRank() > 0:
		return 1, "Popular"
	case spec.GetLocal():
		return 4, "Self-hosted"
	case spec.GetAggregator():
		return 3, "Gateways"
	}
	return 2, "Online"
}

// sortSpecs orders provider specs by group: found on this computer, then Popular by the rank each plugin gives its type, then Online,
// Gateways and Self-hosted by name.
func sortSpecs(specs []*providerv1.Spec) {
	slices.SortStableFunc(specs, func(a, b *providerv1.Spec) int {
		ra, _ := kindGroup(a)
		rb, _ := kindGroup(b)
		if ra != rb {
			return cmp.Compare(ra, rb)
		}
		if ra == 1 {
			return cmp.Compare(a.GetRank(), b.GetRank())
		}
		return cmp.Compare(strings.ToLower(a.GetDisplayName()), strings.ToLower(b.GetDisplayName()))
	})
}

// adding is the state of a provider being added: its type, its address, and the provider after it is written.
type adding struct {
	spec    *providerv1.Spec
	address string
	made    *providerv1.Provider
}

// add adds a provider as a job. The first step is the provider type, sorted under the group headings. The address step follows when the
// type needs an address, and the connection step follows unless a detected credential connects the provider or the type does not need an
// account. The provider is written when the last step succeeds.
func (p *providers) add() tea.Cmd {
	j := newJob(p.kit, p.hub, "Add a provider")
	p.hub.Busy("Loading provider types...")
	return tui.Call(p.hub, func() (*providerv1.SpecsResponse, error) {
		return p.service.Specs(p.kit.Env.Ctx, &providerv1.SpecsRequest{Profile: p.profile})
	}, func(response *providerv1.SpecsResponse) tea.Cmd {
		p.hub.Quiet()
		specs := slices.DeleteFunc(response.GetSpecs(), func(spec *providerv1.Spec) bool { return !spec.GetUsable() })
		sortSpecs(specs)
		return j.Show(p.kinds(specs, func(spec *providerv1.Spec) tea.Cmd { return p.kindPicked(j, &adding{spec: spec}) }))
	})
}

// addOf adds a provider with the given type as a job that starts after the type step, for a list that asks for that type. An unknown type
// opens the full list of types.
func (p *providers) addOf(kind string) tea.Cmd {
	p.hub.Busy("Loading provider types...")
	return tui.Call(p.hub, func() (*providerv1.SpecsResponse, error) {
		return p.service.Specs(p.kit.Env.Ctx, &providerv1.SpecsRequest{Profile: p.profile})
	}, func(response *providerv1.SpecsResponse) tea.Cmd {
		p.hub.Quiet()
		for _, spec := range response.GetSpecs() {
			if spec.GetName() == kind && spec.GetUsable() {
				return p.kindPicked(newJob(p.kit, p.hub, "Add "+spec.GetDisplayName()), &adding{spec: spec})
			}
		}
		return p.add()
	})
}

// kinds returns the list of provider types to add, grouped under headings. Each row shows the type's description and whether the profile
// already has it.
func (p *providers) kinds(specs []*providerv1.Spec, pick func(spec *providerv1.Spec) tea.Cmd) *cards.List {
	t := p.kit.Env.Theme
	var list *cards.List
	var rows [][]string
	var look theme.ID
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Add a provider",
		Glyph:   t.Glyphs.Models,
		Key:     "providers:add",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Columns: []render.Column{{}, {}, {Flex: 1}},
		// The types never change, so the rows are built once per theme and the same slice is returned until the theme changes. The list
		// treats the same slice as unchanged rows.
		Rows: func() [][]string {
			if now := p.kit.Env.Theme; rows == nil || look != now.ID() {
				look, rows = now.ID(), make([][]string, len(specs))
				for i, spec := range specs {
					state := ""
					if len(spec.GetProviders()) > 0 {
						state = render.Dim("Added", now)
					}
					rows[i] = []string{spec.GetDisplayName(), state, render.Dim(spec.GetDescription(), now)}
				}
			}
			return rows
		},
		Group: func(i int) string {
			_, group := kindGroup(specs[i])
			return group
		},
		Words: func(i int) string {
			return specs[i].GetDescription() + " " + specs[i].GetName() + " " + strings.Join(specs[i].GetAliases(), " ")
		},
		Detail: func(i int) []string {
			var lines []string
			if !list.Shows(2) && specs[i].GetDescription() != "" {
				lines = append(lines, specs[i].GetDescription())
			}
			return append(lines, p.kindFacts(specs[i])...)
		},
		Facts: func(i int) []render.Fact {
			spec := specs[i]
			if url := spec.GetSignupUrl(); url != "" && spec.GetKeyed() && spec.GetDetectedOrigin() == providerv1.Origin_ORIGIN_UNSPECIFIED {
				return []render.Fact{{Label: "API keys", Value: url}}
			}
			return nil
		},
		Empty: func() string { return "No provider types yet." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: "next"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{"hub.use": func(_ *cards.List, i int) tea.Cmd { return pick(specs[i]) }},
	})
	list.ToggleDetail()
	return list
}

// kindFacts returns the detail lines for a provider type in the add list: the detected credential that connects it, and the profile's
// providers with that type.
func (p *providers) kindFacts(spec *providerv1.Spec) []string {
	t := p.kit.Env.Theme
	var lines []string
	switch source := spec.GetDetectedSource(); spec.GetDetectedOrigin() {
	case providerv1.Origin_ORIGIN_SAVED:
		lines = append(lines, render.Good("Connects with a credential saved in this profile.", t))
	case providerv1.Origin_ORIGIN_ENVIRONMENT:
		lines = append(lines, render.Good("Connects with the API key in "+source+".", t))
	case providerv1.Origin_ORIGIN_EXTERNAL:
		lines = append(lines, render.Good("Connects with the "+source+" sign-in.", t))
	}
	if have := spec.GetProviders(); len(have) > 0 {
		names := make([]string, len(have))
		for i, name := range have {
			names[i] = name
			if entry := p.find(name); entry != nil {
				names[i] = entry.GetDisplayName()
			}
		}
		lines = append(lines, "Already added as "+strs.And(names)+".")
	}
	return lines
}

// kindPicked starts the step after the type: the address when the type needs an address, otherwise the connection method.
func (p *providers) kindPicked(j *job, a *adding) tea.Cmd {
	if !a.spec.GetNeedsAddress() {
		return p.connectStep(j, a)
	}
	fields := []cards.Field{{ID: "address", Label: "Model server address", Value: a.address, Check: checkAddress}}
	return j.Ask("", fields, "", func(values map[string]string) tea.Cmd {
		a.address = strings.TrimRight(strings.TrimSpace(values["address"]), "/")
		return p.connectStep(j, a)
	})
}

// checkAddress returns the refusal for text that is not an address, and an empty string for a valid address. The server judges an address
// that starts with a reference, such as ${MY_SERVER}/v1, after it expands the reference.
func checkAddress(value string) string {
	value = strings.TrimSpace(value)
	switch {
	case value == "":
		return "required"
	case !strings.HasPrefix(value, "http://") && !strings.HasPrefix(value, "https://") && !(config.Referencing(value) && strings.HasPrefix(value, "${")):
		return "http:// or https://"
	}
	return ""
}

// connectStep asks how to connect the provider being added. A detected credential, a type that does not need a credential, a self-hosted
// type or a type without connection methods skips the step and adds the provider immediately.
func (p *providers) connectStep(j *job, a *adding) tea.Cmd {
	stand := &providerv1.Provider{Name: a.spec.GetName(), Spec: a.spec.GetName(), DisplayName: a.spec.GetDisplayName(), Keyed: a.spec.GetKeyed(),
		SignupUrl: a.spec.GetSignupUrl(), KeyEnv: a.spec.GetKeyEnv(), SignsIn: a.spec.GetSignsIn()}
	ways := p.ways(stand)
	if a.spec.GetDetectedOrigin() != providerv1.Origin_ORIGIN_UNSPECIFIED || a.spec.GetLocal() || len(ways) == 0 {
		return p.finishAdd(j, a, nil)
	}
	target := Target{Profile: p.profile, Provider: stand, Hub: p.hub, Next: j.Show, Getenv: p.env,
		Keep: func(ctx context.Context, fields map[string]any, identity string) (*providerv1.Account, error) {
			return p.keepNew(ctx, a, fields, identity)
		},
		Done: func(account *providerv1.Account) tea.Cmd { return p.finishAdd(j, a, account) },
	}
	return p.wayStep(j, "How do you want to connect "+a.spec.GetDisplayName()+"?", ways, target)
}

// keepNew writes the provider being added once, with its address, and saves the credential in its first account. When the account can't
// be saved, the provider is removed again, so no half-added provider stays.
func (p *providers) keepNew(ctx context.Context, a *adding, fields map[string]any, identity string) (*providerv1.Account, error) {
	if a.made == nil {
		added, err := p.service.Add(ctx, &providerv1.AddRequest{Profile: p.profile, Spec: a.spec.GetName(), BaseUrl: a.address})
		if err != nil {
			return nil, err
		}
		a.made = added.GetProvider()
	}
	account, err := connectAccount(ctx, p, a.made.GetName(), "", "", identity, fields)
	if err != nil {
		p.service.Remove(ctx, &providerv1.RemoveRequest{Profile: p.profile, Provider: a.made.GetName()})
		a.made = nil
		return nil, err
	}
	return account, nil
}

// finishAdd ends the add job: it writes the provider when no account step wrote it, selects the provider in the list and reports the result.
func (p *providers) finishAdd(j *job, a *adding, account *providerv1.Account) tea.Cmd {
	p.hub.Busy("Adding " + a.spec.GetDisplayName() + "...")
	return tui.Call(p.hub, func() (*providerv1.Provider, error) {
		if a.made != nil {
			return a.made, nil
		}
		added, err := p.service.Add(p.kit.Env.Ctx, &providerv1.AddRequest{Profile: p.profile, Spec: a.spec.GetName(), BaseUrl: a.address})
		return added.GetProvider(), err
	}, func(made *providerv1.Provider) tea.Cmd {
		done := "Added " + made.GetDisplayName() + "."
		if account != nil {
			done = "Added " + made.GetDisplayName() + " with the account " + account.GetTitle() + "."
		}
		if p.returnAfterAdd {
			p.returnAfterAdd = false
			return tea.Batch(j.End(), p.hub.Done(done), p.kit.Set(providerconfig.Key, "added:"+made.GetName()), p.hub.Leave())
		}
		name := made.GetName()
		return tea.Batch(j.End(), p.hub.Done(done), p.kit.Set(providerconfig.Key, "added:"+name),
			p.reload(name, func() tea.Cmd { return p.offer(name) }), p.options.Load(nil))
	})
}

// addAccount adds an account to the provider as a job: the connection method, then a name when another account uses the same method,
// then the method's own step. The account exists only after it connects.
func (p *providers) addAccount(entry *providerv1.Provider) tea.Cmd {
	ways := p.ways(entry)
	if len(ways) == 0 {
		return p.hub.Say(entry.GetDisplayName()+" does not use accounts.", cards.NoteInfo)
	}
	j := newJob(p.kit, p.hub, "Add an account")
	target := Target{Profile: p.profile, Provider: entry, Hub: p.hub, Next: j.Show, Getenv: p.env}
	target.Done = func(account *providerv1.Account) tea.Cmd {
		return tea.Batch(j.End(), p.hub.Done("Added the account "+account.GetTitle()+" to "+entry.GetDisplayName()+"."),
			p.reload(entry.GetName(), func() tea.Cmd {
				return tea.Batch(p.inHand(entry.GetName(), account.GetName()), p.offer(entry.GetName()))
			}))
	}
	return p.wayStep(j, "How do you want to connect the account?", ways, target)
}

// offer opens the models of a provider just connected to pick the model new sessions start on, and leaving the list keeps the current one
func (p *providers) offer(name string) tea.Cmd {
	entry := p.find(name)
	if entry == nil || entry.GetDisabled() || !Ready(entry) {
		return nil
	}
	intro := "Pick the model new sessions start on, or leave the list to pick one later."
	if p.primaryModel != "" {
		now := p.primaryModel
		if p.primary != "" {
			shown, _ := p.names.of(p.profile, p.primary)
			now += " on " + shown
		}
		intro = "Pick the model new sessions start on, or leave the list to keep " + now + "."
	}
	ask := tui.Ask{Title: "Default model", Intro: []string{intro}, Profile: p.profile,
		Values: map[string]string{providerconfig.AskProvider: quoted(p.primary), providerconfig.AskModel: quoted(p.primaryModel)}}
	ask.Done = p.setPrimary
	return (&picker{kit: p.kit, service: p.service, ask: ask, hub: p.hub, names: p.names, alone: name}).open()
}

// setPrimary saves the picked model as the one new sessions start on, with the token of the guards' confirmation when they asked
func (p *providers) setPrimary(values map[string]string) tea.Cmd {
	provider, model := decode(values[providerconfig.AskProvider]), decode(values[providerconfig.AskModel])
	token := decode(values[providerconfig.AskConfirmed])
	if provider == "" || model == "" {
		return nil
	}
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*providerv1.SetPrimaryResponse, error) {
		return p.service.SetPrimary(p.kit.Env.Ctx, &providerv1.SetPrimaryRequest{Profile: p.profile, Provider: provider, Model: model, Token: token})
	}, func(set *providerv1.SetPrimaryResponse) tea.Cmd {
		p.primary, p.primaryModel = provider, model
		shown, _ := p.names.of(p.profile, provider)
		said := cmp.Or(set.GetSaid(), "New sessions start on "+model+" on "+shown+".")
		return tea.Batch(p.hub.Done(said), p.kit.Set(providerconfig.Key, "primary:"+providerconfig.Pair(provider, model)), p.options.Load(nil))
	})
}

// wayStep asks for the connection method, and skips the question when there is only one method. When another provider account already
// uses the chosen method, it asks for the account name. Then it opens the method's own step.
func (p *providers) wayStep(j *job, intro string, ways []way, target Target) tea.Cmd {
	take := func(w way) tea.Cmd {
		if target.Account != nil || !sameWay(target.Provider, w) {
			return w.Open(p.kit, p.kept(target, ""))
		}
		fields := []cards.Field{{ID: "name", Label: "Name", Check: func(value string) string {
			if config.Truthy(strings.TrimSpace(value)) {
				return ""
			}
			return "required"
		}}}
		return j.Ask(target.Provider.GetDisplayName()+" already has an account that signs in this way.", fields, "",
			func(values map[string]string) tea.Cmd {
				return w.Open(p.kit, p.kept(target, strings.TrimSpace(values["name"])))
			})
	}
	if len(ways) == 1 {
		return take(ways[0])
	}
	t := p.kit.Env.Theme
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   j.title,
		Glyph:   t.Glyphs.Models,
		Key:     "providers:ways",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   func() []string { return []string{intro} },
		Columns: []render.Column{{}, {Flex: 1}},
		Rows: func() [][]string {
			rows := make([][]string, len(ways))
			for i, w := range ways {
				rows[i] = []string{w.Title, render.Dim(w.about, t)}
			}
			return rows
		},
		Detail: func(i int) []string {
			if list.Shows(1) || ways[i].about == "" {
				return nil
			}
			return []string{ways[i].about}
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: "next"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{"hub.use": func(_ *cards.List, i int) tea.Cmd { return take(ways[i]) }},
	})
	list.ToggleDetail()
	return j.Show(list)
}

// kept returns the target with the user's account name. Unless the job saves the credential itself, the target saves it in a provider
// account.
func (p *providers) kept(target Target, title string) Target {
	target.Title = title
	if target.Keep == nil {
		target.Keep = func(ctx context.Context, fields map[string]any, identity string) (*providerv1.Account, error) {
			name := ""
			if target.Account != nil {
				name = target.Account.GetName()
			}
			return connectAccount(ctx, p, target.Provider.GetName(), name, title, identity, fields)
		}
	}
	return target
}

// sameWay reports whether a provider account already connects with the method, so a new account needs a name. The methods are a
// saved key, a key from an environment variable, and a sign-in.
func sameWay(entry *providerv1.Provider, w way) bool {
	return slices.ContainsFunc(entry.GetAccounts(), func(account *providerv1.Account) bool {
		switch {
		case w.key:
			return account.GetAuth() != "oauth" && account.GetProgram() == "" && account.GetKeyEnv() == ""
		case w.variable:
			return account.GetKeyEnv() != ""
		}
		return account.GetAuth() == "oauth" || account.GetProgram() != ""
	})
}

// ways returns the connection methods for the provider's accounts: every method a connector registered for its type, then a pasted API
// key and an environment variable when its accounts use a key.
func (p *providers) ways(entry *providerv1.Provider) []way {
	var ways []way
	for _, connector := range p.connectors {
		if connector.Spec == entry.GetSpec() {
			for _, w := range connector.Ways {
				about := "Sign in with your browser"
				if !strings.HasPrefix(w.Kind, credentials.OAuth) {
					about = ""
				}
				ways = append(ways, way{Way: w, about: about})
			}
		}
	}
	if entry.GetKeyed() {
		ways = append(ways, way{Way: Way{Title: "API key", Open: func(_ *tui.Kit, target Target) tea.Cmd { return p.key(target) }}, key: true,
			about: "Paste a key from your " + entry.GetDisplayName() + " account"},
			way{Way: Way{Title: "Environment variable", Open: func(_ *tui.Kit, target Target) tea.Cmd { return p.linked(target) }}, variable: true,
				about: "Read the key from an environment variable"})
	}
	return ways
}

// way is a connection method for an account, its description, and whether it is the API key or the environment variable method.
type way struct {
	Way
	about         string
	key, variable bool
}

// key opens the account's API key form as a step. The key is saved when the form is sent.
func (p *providers) key(target Target) tea.Cmd {
	var help []string
	if url := target.Provider.GetSignupUrl(); url != "" {
		help = append(help, "Get a key at "+url+".")
	}
	if target.Account != nil && target.Account.GetCredentialOrigin() != providerv1.Origin_ORIGIN_UNSPECIFIED {
		help = append(help, "Replaces the current key.")
	}
	field := cards.Field{ID: "key", Label: "API key", Kind: cards.FieldSecret, Help: strings.Join(help, " "), Check: func(value string) string {
		if strings.TrimSpace(value) == "" {
			return "required"
		}
		return ""
	}}
	return p.keepStep(target, "Paste your "+target.Provider.GetDisplayName()+" API key.", field, func(value string) map[string]any {
		return map[string]any{providerconfig.APIKeyField: value}
	})
}

// linked opens the form for the environment variable with the account's key as a step. The variable is saved when the form is sent.
func (p *providers) linked(target Target) tea.Cmd {
	field := cards.Field{ID: "key", Label: "Variable", Check: func(value string) string {
		if !config.EnvName(strings.TrimSpace(value)) {
			return "letters, digits and underscores"
		}
		return ""
	}}
	// The field starts with the provider's own variable
	if names := target.Provider.GetKeyEnv(); len(names) > 0 {
		field.Value = names[0]
	}
	return p.keepStep(target, "Enter the environment variable that has your "+target.Provider.GetDisplayName()+" API key.", field,
		func(value string) map[string]any { return map[string]any{providerconfig.KeyEnv: value} })
}

// keepStep opens a step with one text field, saves its value through the target, and shows a save error under the field.
func (p *providers) keepStep(target Target, intro string, field cards.Field, fields func(value string) map[string]any) tea.Cmd {
	var form *cards.Form
	form = cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "Connect",
		Intro:  []string{term.StripToolMetadata(term.SanitizeDisplay(intro))},
		Fields: []cards.Field{field},
		Submit: "Connect",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			form.SetBusy(true)
			value := strings.TrimSpace(values[field.ID])
			return tui.Async(func() func() tea.Cmd {
				account, err := target.Keep(p.kit.Env.Ctx, fields(value), "")
				return func() tea.Cmd {
					form.SetBusy(false)
					if err != nil {
						form.SetError(field.ID, lang.Reason(err))
						return nil
					}
					return target.Done(account)
				}
			})
		},
	})
	if target.Next == nil {
		return target.Hub.Push(form)
	}
	return target.Next(form)
}

// connectAccount saves a credential in a provider account: the named account, or a new account named by the server from the title, the
// signed-in identity or the sign-in method. Each field is sent as YAML, and nil fields are skipped.
func connectAccount(ctx context.Context, p *providers, provider, name, title, identity string, fields map[string]any) (*providerv1.Account, error) {
	request := &providerv1.ConnectRequest{Profile: p.profile, Provider: provider, Account: name, Title: title, Identity: identity,
		Fields: map[string]string{}}
	for field, value := range fields {
		if value == nil {
			continue
		}
		encoded, err := yaml.Marshal(value)
		if err != nil {
			return nil, err
		}
		request.Fields[field] = strings.TrimSuffix(string(encoded), "\n")
	}
	response, err := p.service.Connect(ctx, request)
	if err != nil {
		return nil, err
	}
	return response.GetAccount(), nil
}
