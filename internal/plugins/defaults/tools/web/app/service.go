package app

import (
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	webv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/web/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// forBoth, forSearch and forPages are the choice IDs for the service roles: searches and pages, searches only, or pages only
const (
	forBoth   = "both"
	forSearch = "search"
	forPages  = "pages"
)

// useOf maps each service role choice to its webv1.Use value for the server
var useOf = map[string]webv1.Use{forBoth: webv1.Use_USE_BOTH, forSearch: webv1.Use_USE_SEARCH, forPages: webv1.Use_USE_PAGES}

// serviceRow is a service page row: the service role, the plan, signing in, an option, or the row that opens the advanced options
type serviceRow struct {
	use, plan, signIn bool
	setting           *configv1.Setting
	advanced          bool
}

// uses returns the roles that a service can take, as choices, and the current role. The current role is empty while the service has no
// role.
func (p *page) uses(s *webv1.Backend) ([]tui.Choice, string) {
	title := s.GetTitle()
	var choices []tui.Choice
	if s.GetSearch() && s.GetExtract() {
		choices = append(choices, tui.Choice{ID: forBoth, Title: "Both", Detail: title + " answers searches and reads pages"})
	}
	if s.GetSearch() {
		choices = append(choices, tui.Choice{ID: forSearch, Title: "Searches", Detail: title + " answers searches, and another service reads pages"})
	}
	if s.GetExtract() {
		choices = append(choices, tui.Choice{ID: forPages, Title: "Pages", Detail: title + " reads pages, and another service answers searches"})
	}
	// The current role follows from the settings: a service chosen only for searches or only for pages wins over the service chosen for
	// both
	name := s.GetName()
	both := p.state.GetBackend() == name
	searches := p.state.GetSearchBackend() == name || both && p.state.GetSearchBackend() == ""
	pages := p.state.GetExtractBackend() == name || both && p.state.GetExtractBackend() == ""
	switch {
	case searches && pages && s.GetSearch() && s.GetExtract():
		return choices, forBoth
	case searches && s.GetSearch():
		return choices, forSearch
	case pages && s.GetExtract():
		return choices, forPages
	}
	return choices, ""
}

// usedWords returns the title for the choice in use, or an empty string when no choice is in use.
func usedWords(choices []tui.Choice, current string) string {
	for _, c := range choices {
		if c.ID == current {
			return c.Title
		}
	}
	return ""
}

// needing returns the first plan outside the free tier that needs a key or an address, or nil when no such plan exists
func needing(s *webv1.Backend) *webv1.Plan {
	for _, plan := range s.GetPlans() {
		if plan.GetKey() != "" && plan.GetTier() != webconfig.Free {
			return plan
		}
	}
	return nil
}

// useFor asks the user to pick the role for a ready service from the roles it can take. For a service that is not ready, it asks for the
// key or address first, in a two-step job that writes both values only after the user answers the second step.
func (p *page) useFor(name string) tea.Cmd {
	s := p.find(name)
	if s == nil {
		return nil
	}
	choices, current := p.uses(s)
	intro := []string{"What " + s.GetTitle() + " does for the agent."}
	pick := func(choice tui.Choice) tea.Cmd {
		return p.choose(&webv1.ChooseRequest{Backend: name, Use: useOf[choice.ID]})
	}
	plan := needing(s)
	if s.GetUsable() || plan == nil {
		return p.kit.PickFrom(p.hub, "Use", intro, "choose", choices, current, pick)
	}
	f := p.kit.Flow(p.hub, "Use")
	return f.Ask("", []cards.Field{keyField(s, plan)}, "Next", func(values map[string]string) tea.Cmd {
		typed := strings.TrimSpace(values["value"])
		return f.PickVerb(intro[0], choices, current, "Save", func(choice tui.Choice) tea.Cmd {
			return p.keyed(plan.GetKey(), typed, &webv1.ChooseRequest{Backend: name, Use: useOf[choice.ID]}, f.End)
		})
	})
}

// keyField returns the form field for the key or address that a plan needs, with help text that says what to type and where to get it
func keyField(s *webv1.Backend, plan *webv1.Plan) cards.Field {
	field := cards.Field{ID: "value", Label: "API key", Kind: cards.FieldSecret, Required: true}
	if plan.GetNeeds() == webv1.Needs_NEEDS_ADDRESS {
		field.Label, field.Kind = "Address", cards.FieldText
	}
	var help []string
	if prompt := plan.GetPrompt(); prompt != "" {
		help = append(help, strs.Sentence(prompt))
	}
	if link := plan.GetLink(); link != "" && field.Kind == cards.FieldSecret {
		help = append(help, "Get a key at "+link+".")
	} else if link != "" {
		help = append(help, "Setup steps: "+link+".")
	}
	if len(help) == 0 && field.Kind == cards.FieldSecret {
		help = append(help, "Your "+s.GetTitle()+" API key.")
	} else if len(help) == 0 {
		help = append(help, "Your "+s.GetTitle()+" server's address, such as http://localhost:8080.")
	}
	field.Help = strings.Join(help, " ")
	return field
}

// keyed saves the typed key under its setting, then saves the choice, then ends the job. When either save fails, the hub shows the error
// and nothing more is written.
func (p *page) keyed(key, typed string, request *webv1.ChooseRequest, end func() tea.Cmd) tea.Cmd {
	request.Profile = p.profile
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*webv1.ChooseResponse, error) {
		ctx := p.kit.Env.Ctx
		if _, err := p.settings.Set(ctx, &configv1.SetRequest{Profile: p.profile, Key: key, Value: strconv.Quote(typed)}); err != nil {
			return nil, err
		}
		return p.service.Choose(ctx, request)
	}, func(response *webv1.ChooseResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(response.GetNote()), end(), p.load(true, p.changed))
	})
}

// plans returns the plan choices for a service: every plan that pins a tier, when the service has two or more such plans. Otherwise it
// returns nil.
func plans(s *webv1.Backend) []*webv1.Plan {
	var out []*webv1.Plan
	for _, plan := range s.GetPlans() {
		if plan.GetTier() != "" {
			out = append(out, plan)
		}
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

// planTitle returns the title for the current service plan, or Automatic while the key decides the plan
func planTitle(s *webv1.Backend) string {
	for _, plan := range plans(s) {
		if plan.GetTier() == s.GetTier() {
			return plan.GetTitle()
		}
	}
	return "Automatic"
}

// planPick asks the user to pick a service plan. A plan that needs a key while the service is not ready asks for the key first, in a
// two-step job.
func (p *page) planPick(name string) tea.Cmd {
	s := p.find(name)
	if s == nil {
		return nil
	}
	choices := []tui.Choice{{ID: webconfig.Auto, Title: "Automatic", Detail: "The free plan without a key, your own plan with one", Verb: "Save"}}
	current := webconfig.Auto
	for _, plan := range plans(s) {
		// A plan that saves at once ends the job. A plan that needs a key while the service is not ready asks for the key next
		verb := "Save"
		if plan.GetKey() != "" && plan.GetTier() != webconfig.Free && !s.GetReady() {
			verb = ""
		}
		choices = append(choices, tui.Choice{ID: plan.GetTier(), Title: plan.GetTitle(), Detail: plan.GetDescription(), Verb: verb})
		if plan.GetTier() == s.GetTier() {
			current = plan.GetTier()
		}
	}
	intro := "The " + s.GetTitle() + " plan for the agent."
	f := p.kit.Flow(p.hub, "Plan")
	return f.Pick(intro, choices, current, func(choice tui.Choice) tea.Cmd {
		request := &webv1.ChooseRequest{Backend: name, Plan: choice.ID}
		for _, plan := range plans(s) {
			if plan.GetTier() == choice.ID && plan.GetKey() != "" && choice.ID != webconfig.Free && !s.GetReady() {
				return f.Ask("", []cards.Field{keyField(s, plan)}, "Save", func(values map[string]string) tea.Cmd {
					return p.keyed(plan.GetKey(), strings.TrimSpace(values["value"]), request, f.End)
				})
			}
		}
		request.Profile = p.profile
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*webv1.ChooseResponse, error) {
			return p.service.Choose(p.kit.Env.Ctx, request)
		}, func(response *webv1.ChooseResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(response.GetNote()), f.End(), p.load(true, p.changed))
		})
	})
}

// servicePage opens a service page over the first view: the service status as a sentence, the service role, the plan, the key or address
// and the other options.
func (p *page) servicePage(name string) tea.Cmd {
	s := p.find(name)
	if s == nil {
		return nil
	}
	t := p.kit.Env.Theme
	var shown []serviceRow
	var view *cards.List
	// opened reports whether a view is open over the page. When that view closes, the page reads the service again to pick up any change
	opened := false
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		// When the page is back on top after a view over it closed, it reads the services again, because an option changed in that view
		// may change them. The options keep their changed values, so the page does not read them again
		OnFocus: func(*cards.List) tea.Cmd {
			if !opened || p.hub.Top() != view {
				return nil
			}
			opened = false
			return p.load(false, nil)
		},
		Title:   s.GetTitle(),
		Glyph:   t.Glyphs.Fetch,
		Key:     Screen + ":" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		// The frame's trailer shows the service's use for the agent, so a change in it does not move any row.
		Status:  func() string { return p.serviceStatus(name) },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			var advanced []string
			shown, advanced = p.serviceRows(name)
			cells := make([][]string, len(shown))
			for i, r := range shown {
				cells[i] = p.serviceCells(name, r, advanced)
			}
			return cells
		},
		Group: func(i int) string {
			if shown[i].setting != nil || shown[i].advanced {
				return "Options"
			}
			return ""
		},
		Detail: func(i int) []string { return p.serviceDetail(name, shown[i]) },
		Facts:  func(i int) []render.Fact { return p.options.Facts(shown[i].setting) },
		Empty:  func() string { return tui.Waiting(p.loaded, p.err, s.GetTitle()+" is no longer there.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			switch r := shown[i]; {
			case r.use, r.plan:
				return []wm.Hint{{Action: "hub.use", Label: "change"}}
			case r.signIn, r.advanced:
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			}
			return p.options.Hints(shown[i].setting)
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				switch r := shown[i]; {
				case r.use:
					return p.useFor(name)
				case r.plan:
					return p.planPick(name)
				case r.signIn:
					if now := p.find(name); now != nil {
						return p.kit.Open(providerapp.Screen, profile.Join(p.profile, providerapp.LoginsOf+signIn(now)))
					}
				case r.setting != nil:
					opened = true
					return p.options.Change(r.setting)
				case r.advanced:
					if _, _, open := p.serviceOptions(name); open != nil {
						opened = true
						return open()
					}
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := shown[i].setting; setting != nil {
					return p.options.Reset(l, setting)
				}
				return nil
			},
		},
	})
	view.ToggleDetail()
	p.watch(view)
	return p.hub.Push(view)
}

// signIn returns the provider kind for the service sign-in, or an empty string when the service has no sign-in
func signIn(s *webv1.Backend) string {
	for _, plan := range s.GetPlans() {
		if plan.GetSignIn() != "" {
			return plan.GetSignIn()
		}
	}
	return ""
}

// serviceStatus returns a service page's trailer: what the service does for the agent, or its status.
func (p *page) serviceStatus(name string) string {
	s := p.find(name)
	switch {
	case s == nil:
		return ""
	case s.GetRotating():
		return "In use, taking turns with the other free services"
	case s.GetSearching() && s.GetReading():
		return "In use for searches and pages"
	case s.GetSearching():
		return "In use for searches"
	case s.GetReading():
		return "In use for pages"
	case s.GetReady():
		return "Ready"
	case s.GetUsable():
		return "Free to use"
	}
	return s.GetState()
}

// serviceRows returns the service page rows, and the cells for the advanced options row when the page has that row
func (p *page) serviceRows(name string) ([]serviceRow, []string) {
	s := p.find(name)
	if s == nil {
		return nil, nil
	}
	rows := []serviceRow{{use: true}}
	if len(plans(s)) > 0 {
		rows = append(rows, serviceRow{plan: true})
	}
	if signIn(s) != "" {
		rows = append(rows, serviceRow{signIn: true})
	}
	shown, advanced, _ := p.serviceOptions(name)
	for _, setting := range shown {
		rows = append(rows, serviceRow{setting: setting})
	}
	if advanced != nil {
		rows = append(rows, serviceRow{advanced: true})
	}
	return rows, advanced
}

// serviceOptions returns the service options: the key or address first, then the other settings from the service section only. It also
// returns the cells for the advanced options row and the function that opens the advanced list. While the advanced options are few, they
// appear among the other options and the page has no advanced row.
func (p *page) serviceOptions(name string) (shown []*configv1.Setting, advanced []string, open func() tea.Cmd) {
	s := p.find(name)
	if s == nil {
		return nil, nil, nil
	}
	var keys []string
	for _, plan := range s.GetPlans() {
		if key := plan.GetKey(); key != "" && !slices.Contains(keys, key) {
			keys = append(keys, key)
			if setting := p.options.Setting(key); setting != nil && !setting.GetCustom() && !setting.GetInternal() {
				shown = append(shown, setting)
			}
		}
	}
	if s.GetSection() == "" {
		return shown, nil, nil
	}
	everyday, rare := p.options.Own(s.GetSection(), keys...)
	shown = append(shown, everyday...)
	if cells, open, ok := p.options.OwnAdvanced(s.GetSection(), keys...); ok {
		return shown, cells, open
	}
	return append(shown, rare...), nil, nil
}

// serviceCells returns the cells for a service page row. The advanced options row uses the given cells.
func (p *page) serviceCells(name string, r serviceRow, advanced []string) []string {
	s := p.find(name)
	t := p.kit.Env.Theme
	switch {
	case r.use:
		choices, current := p.uses(s)
		return []string{"Use", "", usedWords(choices, current)}
	case r.plan:
		return []string{"Plan", "", planTitle(s)}
	case r.signIn:
		return []string{"Sign in", render.Dim(t.Glyphs.Forward, t), ""}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	}
	return advanced
}

// serviceDetail returns the lines under the service page rows about the current row
func (p *page) serviceDetail(name string, r serviceRow) []string {
	s := p.find(name)
	if s == nil {
		return nil
	}
	t := p.kit.Env.Theme
	switch {
	case r.use:
		lines := []string{"Searches, pages, or both."}
		if needing(s) != nil && !s.GetUsable() {
			lines = append(lines, render.Dim("It asks for what "+s.GetTitle()+" needs first.", t))
		}
		return lines
	case r.plan:
		return []string{"The " + s.GetTitle() + " plan for the agent."}
	case r.signIn:
		return []string{"Sign in at the provider whose account " + s.GetTitle() + " runs on."}
	case r.setting != nil:
		return p.options.Detail(r.setting)
	}
	return []string{"Advanced " + s.GetTitle() + " settings."}
}
