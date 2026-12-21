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

// job wraps a multi-step wizard flow over the hub dialog.
type job struct {
	*tui.Flow
	title string
}

func newJob(kit *tui.Kit, hub *cards.Hub, title string) *job {
	return &job{Flow: kit.Flow(hub, title), title: title}
}

// detected reports whether a saved, environment, or external credential exists locally for spec.
func detected(spec *providerv1.Spec) bool {
	switch spec.GetDetectedOrigin() {
	case providerv1.Origin_ORIGIN_SAVED, providerv1.Origin_ORIGIN_ENVIRONMENT, providerv1.Origin_ORIGIN_EXTERNAL:
		return true
	}
	return false
}

// kindGroup returns the sort order and group heading for spec in the add-provider list.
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

// sortSpecs orders specs by group, then rank within Popular, then display name.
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

// adding tracks state across the add-provider wizard steps.
type adding struct {
	spec    *providerv1.Spec
	address string
	made    *providerv1.Provider
}

// specsLoaded carries Specs and SignInMethods results back to the UI thread.
type specsLoaded struct {
	specs     *providerv1.SpecsResponse
	methods   []*providerv1.SignInMethod
	methodsOK bool
}

// loadSpecs fetches available provider specs and built-in sign-in methods off the UI thread.
func (p *providers) loadSpecs() (specsLoaded, error) {
	response, err := p.service.Specs(p.kit.Env.Ctx, &providerv1.SpecsRequest{Profile: p.profile})
	if err != nil {
		return specsLoaded{}, err
	}
	loaded := specsLoaded{specs: response}
	if listed, merr := p.service.SignInMethods(p.kit.Env.Ctx, &providerv1.SignInMethodsRequest{Profile: p.profile}); merr == nil {
		loaded.methods, loaded.methodsOK = listed.GetMethods(), true
	}
	return loaded, nil
}

// add starts the multi-step wizard to add a new provider.
func (p *providers) add() tea.Cmd {
	j := newJob(p.kit, p.hub, "Add a provider")
	p.hub.Busy("Loading provider types...")
	return tui.Call(p.hub, p.loadSpecs, func(loaded specsLoaded) tea.Cmd {
		if loaded.methodsOK {
			p.methods = loaded.methods
		}
		p.hub.Quiet()
		specs := slices.DeleteFunc(loaded.specs.GetSpecs(), func(spec *providerv1.Spec) bool { return !spec.GetUsable() })
		sortSpecs(specs)
		return j.Show(p.kinds(specs, func(spec *providerv1.Spec) tea.Cmd { return p.kindPicked(j, &adding{spec: spec}) }))
	})
}

// addOf starts adding a specific provider kind directly, or falls back to the full list if unknown.
func (p *providers) addOf(kind string) tea.Cmd {
	p.hub.Busy("Loading provider types...")
	return tui.Call(p.hub, p.loadSpecs, func(loaded specsLoaded) tea.Cmd {
		if loaded.methodsOK {
			p.methods = loaded.methods
		}
		p.hub.Quiet()
		for _, spec := range loaded.specs.GetSpecs() {
			if spec.GetName() == kind && spec.GetUsable() {
				return p.kindPicked(newJob(p.kit, p.hub, "Add "+spec.GetDisplayName()), &adding{spec: spec})
			}
		}
		return p.add()
	})
}

// kinds builds the grouped list of available provider types to add.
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
		// Cache rows per theme so the list treats unchanged slices as static.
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

// kindFacts returns detail lines for a provider type showing detected credentials and existing providers.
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

// kindPicked advances from type selection to address entry (if required) or credential setup.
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

// checkAddress validates basic URL syntax or leading ${VAR} reference before server-side expansion.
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

// connectStep prompts for account credentials unless auto-detected, local, or no connection methods exist.
func (p *providers) connectStep(j *job, a *adding) tea.Cmd {
	stand := &providerv1.Provider{Spec: a.spec.GetName(), DisplayName: a.spec.GetDisplayName(), BaseUrl: a.address, Keyed: a.spec.GetKeyed(),
		SignupUrl: a.spec.GetSignupUrl(), KeyEnv: a.spec.GetKeyEnv(), SignsIn: a.spec.GetSignsIn()}
	ways := p.ways(stand)
	if a.spec.GetDetectedOrigin() != providerv1.Origin_ORIGIN_UNSPECIFIED || a.spec.GetLocal() || len(ways) == 0 {
		return p.finishAdd(j, a, nil)
	}
	target := Target{Profile: p.profile, Provider: stand, Hub: p.hub, Next: j.Show,
		Keep: func(ctx context.Context, fields map[string]any, identity string) (*providerv1.Account, error) {
			return p.keepNew(ctx, a, fields, identity)
		},
		Saved: func(made *providerv1.Provider) { a.made = made },
		Done:  func(account *providerv1.Account) tea.Cmd { return p.finishAdd(j, a, account) },
	}
	return p.wayStep(j, "How do you want to connect "+a.spec.GetDisplayName()+"?", ways, target)
}

// keepNew creates the provider and attaches the first account, rolling back the provider if account creation fails. Add hands back the
// provider a kind with an address of its own already has at that address, and that one is the user's, so it is never rolled back.
func (p *providers) keepNew(ctx context.Context, a *adding, fields map[string]any, identity string) (*providerv1.Account, error) {
	made := false
	if a.made == nil {
		listed, err := p.service.List(ctx, &providerv1.ListRequest{Profile: p.profile})
		if err != nil {
			return nil, err
		}
		added, err := p.service.Add(ctx, &providerv1.AddRequest{Profile: p.profile, Spec: a.spec.GetName(), BaseUrl: a.address})
		if err != nil {
			return nil, err
		}
		a.made = added.GetProvider()
		made = !slices.ContainsFunc(listed.GetProviders(), func(have *providerv1.Provider) bool { return have.GetName() == a.made.GetName() })
	}
	account, err := connectAccount(ctx, p, a.made.GetName(), "", "", identity, fields)
	if err != nil {
		if made {
			p.service.Remove(ctx, &providerv1.RemoveRequest{Profile: p.profile, Provider: a.made.GetName()})
		}
		a.made = nil
		return nil, err
	}
	return account, nil
}

// finishAdd completes the add-provider wizard and refreshes provider lists.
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
			done = "Added " + made.GetDisplayName() + " with account " + account.GetTitle() + "."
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

// addAccount launches the wizard to connect an additional account to entry.
func (p *providers) addAccount(entry *providerv1.Provider) tea.Cmd {
	ways := p.ways(entry)
	if len(ways) == 0 {
		return p.hub.Say(entry.GetDisplayName()+" does not use accounts.", cards.NoteInfo)
	}
	j := newJob(p.kit, p.hub, "Add an account")
	target := Target{Profile: p.profile, Provider: entry, Hub: p.hub, Next: j.Show}
	// A sign-in that belongs to another provider kind saves its account to a provider of that kind.
	saved := entry
	target.Saved = func(to *providerv1.Provider) { saved = to }
	target.Done = func(account *providerv1.Account) tea.Cmd {
		return tea.Batch(j.End(), p.hub.Done("Added account "+account.GetTitle()+" to "+saved.GetDisplayName()+"."),
			p.reload(saved.GetName(), func() tea.Cmd {
				return tea.Batch(p.inHand(saved.GetName(), account.GetName()), p.offer(saved.GetName()))
			}))
	}
	return p.wayStep(j, "How do you want to connect the account?", ways, target)
}

// offer opens the model picker for a newly connected provider so the user can choose a default session model.
func (p *providers) offer(name string) tea.Cmd {
	entry := p.find(name)
	if entry == nil || entry.GetDisabled() || !Ready(entry) {
		return nil
	}
	intro := "Pick the default model for new sessions, or dismiss to pick later."
	if p.primaryModel != "" {
		now := p.primaryModel
		if p.primary != "" {
			shown, _ := p.names.of(p.profile, p.primary)
			now += " via " + shown
		}
		intro = "Pick the default model for new sessions, or dismiss to keep " + now + "."
	}
	ask := tui.Ask{Title: "Default model", Intro: []string{intro}, Profile: p.profile,
		Values: map[string]string{providerconfig.AskProvider: quoted(p.primary), providerconfig.AskModel: quoted(p.primaryModel)}}
	ask.Done = p.setPrimary
	return (&picker{kit: p.kit, service: p.service, ask: ask, hub: p.hub, names: p.names, alone: name}).open()
}

// setPrimary persists the selected primary session provider and model.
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
		said := cmp.Or(set.GetSaid(), "New sessions start on "+model+" via "+shown+".")
		return tea.Batch(p.hub.Done(said), p.kit.Set(providerconfig.Key, "primary:"+providerconfig.Pair(provider, model)), p.options.Load(nil))
	})
}

// wayStep selects a connection method (skipping the menu if only one exists) and prompts for an account name if needed.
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
		return j.Ask(target.Provider.GetDisplayName()+" already has an account using this sign-in method.", fields, "",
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
			now := p.kit.Env.Theme
			rows := make([][]string, len(ways))
			for i, w := range ways {
				rows[i] = []string{w.Title, render.Dim(w.about, now)}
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

// kept sets the target display title and default Keep callback if unset.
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

// sameWay reports whether entry already has an account using method w.
func sameWay(entry *providerv1.Provider, w way) bool {
	return slices.ContainsFunc(entry.GetAccounts(), func(account *providerv1.Account) bool {
		switch {
		case w.key:
			return account.GetAuth() != "oauth" && account.GetProgram() == "" && account.GetKeyEnv() == "" && account.GetKeyCmd() == ""
		case w.variable:
			return account.GetKeyEnv() != ""
		}
		return account.GetAuth() == "oauth" || account.GetProgram() != ""
	})
}

// ways returns the connection methods for entry: sign-ins, API key, and environment variable. A sign-in that both the server and
// this app can run runs on the server while the app is on the server's computer, and in the app while it is not, since the browser
// and the files a sign-in reads are where the app is.
func (p *providers) ways(entry *providerv1.Provider) []way {
	served, own := p.served(entry), p.owned(entry)
	first, rest := served, own
	if p.kit.Env.Elsewhere {
		first, rest = own, served
	}
	named := func(w way) string { return strings.ToLower(strings.TrimSpace(cmp.Or(w.Title, w.Kind))) }
	ways := first
	for _, w := range rest {
		if !slices.ContainsFunc(first, func(taken way) bool { return named(taken) == named(w) }) {
			ways = append(ways, w)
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

// served returns the sign-ins the server runs for entry's provider kind.
func (p *providers) served(entry *providerv1.Provider) []way {
	var ways []way
	for _, method := range p.methods {
		if !strings.EqualFold(method.GetSpec(), entry.GetSpec()) || method.GetOutside() {
			continue
		}
		about := method.GetAbout()
		if about == "" && strings.EqualFold(method.GetType(), credentials.OAuth) {
			about = "Sign in with your browser"
		}
		if through := method.GetThrough(); through != "" {
			about = strings.TrimSpace(strings.TrimSuffix(about, ".") + ". Saves the account to a " + through + " provider")
			about = strings.TrimPrefix(about, ". ")
		}
		ways = append(ways, way{
			Way: Way{
				Title: cmp.Or(method.GetTitle(), method.GetName()),
				About: about,
				Kind:  method.GetName(),
				Open: func(kit *tui.Kit, target Target) tea.Cmd {
					return (&signing{kit: kit, service: p.service, target: target, method: method}).run()
				},
			},
			about:   about,
			through: method.GetThrough(),
		})
	}
	return ways
}

// owned returns the sign-ins this app runs itself for entry's provider kind.
func (p *providers) owned(entry *providerv1.Provider) []way {
	var ways []way
	for _, connector := range p.connectors {
		if connector.Spec != entry.GetSpec() {
			continue
		}
		for _, w := range connector.Ways {
			about := w.About
			if about == "" && strings.HasPrefix(w.Kind, credentials.OAuth) {
				about = "Sign in with your browser"
			}
			ways = append(ways, way{Way: w, about: about})
		}
	}
	return ways
}

// way wraps Way with a description and kind flags.
type way struct {
	Way
	about         string
	key, variable bool
	// through is the provider kind that gets the account when the sign-in belongs to another kind than the provider's.
	through string
}

// key prompts for a pasted API key and saves it to target.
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

// linked prompts for an environment variable name holding the API key.
func (p *providers) linked(target Target) tea.Cmd {
	field := cards.Field{ID: "key", Label: "Variable", Check: func(value string) string {
		if !config.EnvName(strings.TrimSpace(value)) {
			return "letters, digits and underscores"
		}
		return ""
	}}
	// Pre-fill with the provider's default key variable name.
	if names := target.Provider.GetKeyEnv(); len(names) > 0 {
		field.Value = names[0]
	}
	return p.keepStep(target, "Enter the environment variable that has your "+target.Provider.GetDisplayName()+" API key.", field,
		func(value string) map[string]any { return map[string]any{providerconfig.KeyEnv: value} })
}

// keepStep displays a single-field form and persists the submitted value via target.Keep.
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

// connectAccount sends a Connect RPC with YAML-encoded credential fields.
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
