package server

import (
	"cmp"
	"context"
	"math"
	"os"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/models"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Where the size of the session's context comes from, as ContextViewResponse.Source names it: the provider's count of the newest request,
// that count with the messages stored since counted here, or a count made here alone
const (
	sourceProvider     = "provider_usage"
	sourceProviderPlus = "provider_usage_plus_estimate"
	sourceLocal        = "local_estimate"
)

// Where a size of the context the messages make comes from, on the provider's count of the newest request
func contextSource(anchor *contexts.Anchor, history []*sessionsv1.Message) string {
	delta, held := anchor.Delta(history)
	switch {
	case !held:
		return sourceLocal
	case len(delta) > 0:
		return sourceProviderPlus
	}
	return sourceProvider
}

// windowMarker labels a window shown for the route as models.MarkerOf does, from what this computer keeps. It is empty without a models
// host or a model
func (a *Agent) windowMarker(ctx context.Context, settings *config.Config, route provider.Route, window int) string {
	if host := a.models.Host(); host != nil && route.Model != "" {
		return host.MarkerOf(models.Offline(ctx), settings, route, window)
	}
	return ""
}

// ContextView is the session's context window as numbers and as /context writes it: what fills it by category, how full it is and where
// that size comes from, the model and how its window is known, and with all what each toolset and skill costs. The sizes are priced as the
// pressure that triggers a compression prices a request, with the tools the session's pin holds. A session this process does not run is
// read from its record and what the store keeps of it, and is never taken for the look
func (a *Agent) ContextView(ctx context.Context, id string, all bool) (*agentv1.ContextViewResponse, error) {
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	r := a.here(id)
	if r == nil {
		r = a.detached(session)
	}
	history, err := store.Messages(ctx, id, sessions.Model)
	if err != nil {
		return nil, err
	}
	settings := a.settings(r)
	// A view reads the session's own route as the routing reads it, renewing nothing for it
	instance, route, routeErr := a.currentBy(r, a.viewing(r))
	if routeErr != nil && len(history) == 0 {
		return &agentv1.ContextViewResponse{Categories: []*agentv1.ContextCategory{viewCategory(conversationCategory, 0)},
			Source: sourceLocal, Estimated: true, Text: emptyContext}, nil
	}
	env := a.contextEnv(ctx, r, settings, instance, route, a.helpers(r, settings, route))
	var engine contexts.Engine
	var status contexts.Status
	// A run made only to read the session by opens no engine for it
	if !r.reading {
		engine = a.engine(r, env)
	}
	if engine != nil {
		status = engine.Status()
	}
	window := cmp.Or(env.Window, status.Window)
	surface := platformOf(session)
	toolEnv := &tools.Env{Cwd: session.GetDirectory(), Config: settings, OneShot: r.oneshot, Client: r.shell(), Platform: surface}
	c := r.subagent()
	if c != nil {
		toolEnv.Platform, toolEnv.Delegated = c.platform, c.delegated()
	}
	focus, coding := agentprompt.Focusing(settings, surface, toolEnv.Cwd)
	// What the session's requests carry of its tools, as its turns assemble them
	assembly := a.assemble(ctx, r, toolEnv, settings, route, a.offered(toolEnv, focus, c))
	// The tools as the session's requests carry them, its pin's order and bytes
	a.pinnedView(ctx, r, store, toolEnv, &assembly)
	offered, definitions := assembly.Defs, assembly.Definitions
	a.restoreAnchor(ctx, r, history)
	p := r.pricing()
	fill := a.fill(ctx, r, store, settings, session, instance, route, offered, definitions, history, shaping{surface: surface, focus: focus,
		coding: coding}, p)
	r.mu.Lock()
	framed := r.system != nil || r.sent != nil
	r.mu.Unlock()
	used, source, estimated := fill.total, sourceLocal, !fill.counted
	switch tokens, held, more := p.anchored(history); {
	case held:
		used, source, estimated = tokens, contextSource(p.anchor, history), more
	// A run that built its prompt or sent a request here is sized as the dial and /usage size it, from that prompt and request
	case framed:
		used, estimated = r.measured(history, transcriptMark{})
	}
	view := &agentv1.ContextViewResponse{EstimatedTotal: int64(fill.total), Source: source, Estimated: estimated, Model: route.Model}
	for _, part := range fill.parts {
		view.Categories = append(view.Categories, viewCategory(part.id, part.tokens))
	}
	if window > 0 {
		// A single request never holds more than the window, so what a size gives past it is the drift of its estimate
		used = min(used, window)
		view.Max, view.Percent = int64(window), int32(min(max(math.RoundToEven(float64(used)/float64(window)*100), 0), 100))
		view.WindowMarker = a.windowMarker(ctx, settings, route, window)
	}
	view.Used = int64(max(used, 0))
	if sources, err := a.prompts.Sources(ctx, fill.prompt); err == nil {
		for _, s := range sources {
			view.ContextFiles = append(view.ContextFiles, &agentv1.ContextFile{Label: s.Label, Path: s.Path, Chars: int64(s.Chars),
				Tokens: int64(s.Tokens), Status: string(s.Status), Loaded: s.Loaded()})
		}
	}
	if all {
		view.Toolsets, view.Skills = a.costs(settings, session, surface, offered, definitions)
	}
	tokenizer := ""
	if p.counter != nil {
		tokenizer = p.counter.By()
	}
	by := ""
	if fill.counted {
		by = tokenizer
	}
	view.Text = a.contextText(view, contextShown{r: r, session: session, engine: engine, status: status, by: by,
		tokenizer: tokenizer, messages: len(history), expanded: all})
	return view, nil
}

// The category of the view of that id with its label and its tokens
func viewCategory(id string, tokens int) *agentv1.ContextCategory {
	label := id
	if at := slices.IndexFunc(categories, func(c categoryKind) bool { return c.id == id }); at >= 0 {
		label = categories[at].label
	}
	return &agentv1.ContextCategory{Id: id, Label: label, Tokens: int64(tokens)}
}

// What fills a request of the session: the categories in their order, the messages always and the others where they hold tokens, the
// whole request, whether every part was counted with the model's own tokenizer, and what the system prompt is built for
type filling struct {
	parts   []category
	total   int
	counted bool
	prompt  *prompt.Env
}

// What fills a request of the session by category, priced as the pressure that triggers a compression prices the request: the system
// messages the session's requests start with, its stored messages and the tool definitions given, each part the request less it, so the
// parts add up to the whole. The system prompt is shared among its kinds by what its sections are, the tool definitions among theirs by
// their schemas
func (a *Agent) fill(ctx context.Context, r *run, store sessions.Store, settings *config.Config, session *sessionsv1.Session,
	instance provider.Instance, route provider.Route, offered []tools.Def, definitions []map[string]any, history []*sessionsv1.Message,
	shape shaping, p pricing) filling {
	env := a.promptEnv(settings, session.GetId(), session.GetDirectory(), shape.surface, instance, route, definitions, session.GetCreated().AsTime())
	env.Focus, env.Coding, env.OneShot = shape.focus, shape.coding, r.oneshot
	env.Conduct = conduct(history)
	r.mu.Lock()
	env.Skills = slices.Clone(r.skills)
	built := r.system
	r.mu.Unlock()
	// The view reads what the session keeps of its prompt and keeps nothing of its own
	env.Keep = func(name string, make func() string) string {
		r.mu.Lock()
		text, ok := r.kept[name]
		r.mu.Unlock()
		if ok {
			return text
		}
		return make()
	}
	sections, sectionsErr := a.prompts.Sections(ctx, env)
	env.Keep = nil
	shares := map[string]int{}
	for _, section := range sections {
		tokens := contexts.EstimateText(section.Text)
		if p.counter != nil {
			if n, counted := p.counter.Text(section.Text); counted {
				tokens = n
			}
		}
		shares[sectionCategory(section)] += tokens
	}
	// The system messages as the session's requests carry them: the prompt a turn of the run built, otherwise the one the store keeps from
	// the session's last turn, otherwise the one its sections make now
	var head system
	if built != nil {
		head = *built
	} else {
		if text, err := store.SystemPrompt(ctx, session.GetId()); err == nil && strings.TrimSpace(text) != "" {
			head.text = text
		} else if sectionsErr == nil {
			head.text = prompt.Join(sections)
		}
		head.prefill, _ = agentprompt.Prefill(settings, r.shell())
	}
	head.overlay = agentprompt.Overlay(settings, r.shell())
	if c := r.subagent(); c != nil {
		head.overlay = c.prompt
	}
	start := noted(head.messages(route, route), history)
	messages := sent(history)
	whole, countedWhole := p.request(start, messages, definitions)
	bare, countedBare := whole, countedWhole
	if len(definitions) > 0 {
		bare, countedBare = p.request(start, messages, nil)
	}
	alone, countedAlone := p.request(start, nil, nil)
	toolTokens, conversation := max(whole-bare, 0), max(bare-alone, 0)
	prompted := max(whole-toolTokens-conversation, 0)
	sizes := map[string]int{"conversation": conversation}
	shared := 0
	for _, c := range categories {
		if c.id != "system_prompt" {
			shared += shares[c.id]
		}
	}
	given := 0
	for _, c := range categories {
		if c.id == "system_prompt" || shares[c.id] == 0 {
			continue
		}
		part := shares[c.id]
		if shared > prompted {
			part = prompted * shares[c.id] / shared
		}
		sizes[c.id] += part
		given += part
	}
	sizes["system_prompt"] += prompted - given
	kinds := map[string]int{}
	rough := 0
	for i, def := range offered {
		if i >= len(definitions) {
			break
		}
		kind := "tool_definitions"
		switch {
		case def.MCP != "":
			kind = "mcp"
		case def.Name == delegateName:
			kind = "subagent_definitions"
		}
		estimate := contexts.Definitions(definitions[i : i+1])
		kinds[kind] += estimate
		rough += estimate
	}
	if rough > 0 {
		left, last := toolTokens, "tool_definitions"
		for _, c := range categories {
			if share, ok := kinds[c.id]; ok {
				part := toolTokens * share / rough
				sizes[c.id] += part
				left -= part
				last = c.id
			}
		}
		sizes[last] += left
	} else {
		sizes["tool_definitions"] += toolTokens
	}
	out := filling{total: prompted + toolTokens + conversation, counted: countedWhole && countedBare && countedAlone, prompt: env}
	for _, c := range categories {
		if tokens := sizes[c.id]; tokens > 0 || c.id == conversationCategory {
			out.parts = append(out.parts, category{id: c.id, label: c.label, glyph: c.glyph, tokens: tokens})
		}
	}
	return out
}

// What each toolset's schemas and each skill the session shown on the surface can load cost, largest first. A skill whose SKILL.md can't
// be read costs nothing loaded
func (a *Agent) costs(settings *config.Config, session *sessionsv1.Session, surface string, offered []tools.Def,
	definitions []map[string]any) ([]*agentv1.ContextToolsetCost, []*agentv1.ContextSkillCost) {
	byName := map[string]*agentv1.ContextToolsetCost{}
	for i, def := range offered {
		if i >= len(definitions) {
			break
		}
		name := cmp.Or(def.Toolset, def.Name)
		if byName[name] == nil {
			byName[name] = &agentv1.ContextToolsetCost{Toolset: name}
		}
		byName[name].Tools++
		byName[name].SchemaTokens += int64(contexts.Definitions(definitions[i : i+1]))
	}
	toolsets := make([]*agentv1.ContextToolsetCost, 0, len(byName))
	for _, set := range byName {
		toolsets = append(toolsets, set)
	}
	slices.SortFunc(toolsets, func(x, y *agentv1.ContextToolsetCost) int {
		return cmp.Or(cmp.Compare(y.GetSchemaTokens(), x.GetSchemaTokens()), cmp.Compare(x.GetToolset(), y.GetToolset()))
	})
	if a.skills == nil {
		return toolsets, nil
	}
	scope := a.skills.Scope(settings, session.GetDirectory())
	scope.Platform = surface
	var skills []*agentv1.ContextSkillCost
	for _, entry := range scope.Loadable(false) {
		skill := &agentv1.ContextSkillCost{Name: entry.Name, IndexTokens: int64(contexts.EstimateText("- " + entry.Name + ": " + entry.Description))}
		if info, err := os.Stat(entry.Path); err == nil {
			skill.SkillTokens = (info.Size() + 3) / 4
		}
		skills = append(skills, skill)
	}
	slices.SortFunc(skills, func(x, y *agentv1.ContextSkillCost) int {
		return cmp.Or(cmp.Compare(y.GetIndexTokens()+y.GetSkillTokens(), x.GetIndexTokens()+x.GetSkillTokens()), cmp.Compare(x.GetName(), y.GetName()))
	})
	return toolsets, skills
}
