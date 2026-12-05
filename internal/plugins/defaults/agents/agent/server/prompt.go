package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// System prompt a session sends, built on its first turn and kept, so a provider's prompt cache holds it whole from turn to turn, until
// what it was built for changes or it is refreshed
type system struct {
	// What it was built for: the profile, the provider and model, the directory, the surface, the posture and the tools
	key  string
	text string
	// Start of the text that stays the same from session to session, which a provider caching in blocks caches on its own
	static string
	// What the chosen personality or the user's own instructions add after it, as the settings say when the turn starts
	overlay string
	// Example messages sent after it
	prefill []*sessionsv1.Message
	// Count of prompt refreshes of the session it was built under. A higher one builds it again
	epoch int64
}

// What the prompt of a turn is shaped by besides the model and the tools: the surface the session is shown on and the coding focus, and
// whether the session works on code when telling the focus found that out for the session's folder, nil for the prompt to find it out
type shaping struct {
	surface string
	focus   bool
	coding  *bool
}

// Messages every request of the session starts with: the system prompt and what the chosen personality or the user's own instructions add
// to it, its Model and Provider lines naming the route a fallback runs on, then the prefill messages
func (s *system) messages(route, primary provider.Route) []*sessionsv1.Message {
	text := s.text
	if routeKey(route) != routeKey(primary) {
		text = renamed(text, route)
	}
	if text = strings.TrimSpace(text + "\n\n" + s.overlay); text == "" {
		return s.prefill
	}
	return append([]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_SYSTEM, Text: text}}, s.prefill...)
}

// System prompt of the session for the turn, built on its first turn, kept and stored, built again once what it was built for changes or
// a refresh asked for it. And what it was built for
func (a *Agent) system(ctx context.Context, r *run, settings *config.Config, session *sessionsv1.Session, instance provider.Instance, route provider.Route,
	definitions []map[string]any, shape shaping) (*system, *prompt.Env, error) {
	env := a.promptEnv(settings, session.GetId(), session.GetDirectory(), shape.surface, instance, route, definitions, session.GetCreated().AsTime())
	env.Focus, env.Coding, env.OneShot = shape.focus, shape.coding, r.oneshot
	r.mu.Lock()
	// The skills the session loads, and those a run asks the turn running to load as well
	env.Skills = slices.Clone(r.skills)
	if r.wants != nil {
		for _, name := range r.wants.skills {
			if !slices.Contains(env.Skills, name) {
				env.Skills = append(env.Skills, name)
			}
		}
	}
	r.mu.Unlock()
	store, storeErr := a.store()
	if storeErr == nil {
		if history, err := store.Messages(ctx, session.GetId(), sessions.Model); err == nil {
			env.Conduct = conduct(history)
		}
	}
	// The prompt is built again when the sections the session's record turns on change, and when the edit format the model's facts state
	// changes
	key := strings.Join([]string{settings.Profile(), env.Provider, env.Kind, env.Model, env.Cwd, env.Platform, fmt.Sprint(env.Focus, env.OneShot,
		env.IgnoreRules, settings.GetBool(agentconfig.PassSessionID)), strings.Join(env.Tools, ","), strings.Join(env.Skills, ","),
		agentprompt.Guided(env), fmt.Sprint(env.Facts.Extra[agentprompt.EditFormat])}, "\x00")
	r.mu.Lock()
	built := r.system
	r.mu.Unlock()
	var epoch int64
	if storeErr == nil {
		epoch, _ = store.PromptEpoch(ctx, r.sessionID())
	}
	if built != nil && built.epoch != epoch {
		built = nil
	}
	if built == nil && storeErr == nil {
		built = a.storedPrompt(ctx, store, settings, session, key, epoch, r.shell())
	}
	if built == nil || built.key != key {
		var notes []string
		var flagged []prompt.Found
		env.Note = func(text string) { notes = append(notes, text) }
		env.Flagged = func(found prompt.Found) { flagged = append(flagged, found) }
		env.Keep = r.keep
		sections, err := a.prompts.Sections(ctx, env)
		if err != nil {
			return nil, nil, err
		}
		prefill, err := agentprompt.Prefill(settings, r.shell())
		if err != nil {
			notes = append(notes, err.Error())
		}
		built = &system{key: key, text: prompt.Join(sections), static: prompt.Prefix(sections), prefill: prefill, epoch: epoch}
		if storeErr == nil {
			a.keepPrompt(ctx, store, r.sessionID(), built, env.Tools)
		}
		r.mu.Lock()
		r.system = built
		for _, note := range notes {
			a.notify(r, note)
		}
		r.mu.Unlock()
		// What the scanner found in the files the prompt was to carry reaches every hearer, the notice of the session among them (heard.go)
		for _, found := range flagged {
			a.prompts.Report(ctx, found)
		}
		// A prompt built rather than restored starts the session as its hooks know it
		a.hooks.Fire(ctx, settings, hooks.SessionStarted{Session: session.GetId(), Model: env.Model, Platform: env.Platform})
	}
	turn := *built
	turn.overlay = agentprompt.Overlay(settings, r.shell())
	if r.child != nil {
		// A subagent speaks with no personality of its own: what it adds is its task's brief
		turn.overlay = r.child.prompt
	}
	env.Note, env.Keep = nil, nil
	return &turn, env, nil
}

// What the prompt of a session is built for
func (a *Agent) promptEnv(settings *config.Config, id, directory, surface string, instance provider.Instance, route provider.Route, definitions []map[string]any, started time.Time) *prompt.Env {
	names := make([]string, 0, len(definitions))
	for _, definition := range definitions {
		function, _ := definition["function"].(map[string]any)
		if name, _ := function["name"].(string); name != "" {
			names = append(names, name)
		}
	}
	return &prompt.Env{
		Config:        settings,
		SessionID:     id,
		Cwd:           directory,
		Provider:      route.Provider,
		Model:         route.Model,
		Tools:         names,
		Kind:          instance.Spec.Name,
		Platform:      surface,
		Started:       started,
		Definitions:   definitions,
		IgnoreRules:   settings.GetBool(agentconfig.IgnoreRules),
		ContextLength: a.window(a.ctx, settings, route),
		Facts:         a.facts(a.ctx, settings, route),
	}
}

// conduct returns the session record's evidence about the model's tool use: the count of the model's replies, and the count of those
// sent back to work because they announced an action without making the tool call. Those are the interim replies with the continue nudge
// after them. A reply sent back for a stray fragment does not count. The record does not identify the model behind each reply, so every
// session reply counts.
func conduct(history []*sessionsv1.Message) prompt.Conduct {
	var out prompt.Conduct
	for i, m := range history {
		if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
			continue
		}
		out.Replies++
		if m.GetFinishReason() != sentBack || i+1 >= len(history) {
			continue
		}
		if next := history[i+1]; next.GetRole() == sessionsv1.Role_ROLE_USER && next.GetText() == continueNow {
			out.Announced++
		}
	}
	return out
}

// Builds the prompt the session holds again on its next turn, the session found among those of the profile of the settings alone
func (a *Agent) Refresh(ctx context.Context, settings *config.Config, id string) error {
	profile := settings.Profile()
	store, err := a.store()
	if err != nil {
		return err
	}
	session, err := store.Resolve(ctx, profile, id)
	if err != nil || session.GetProfile() != profile {
		return connect.NewError(connect.CodeNotFound, "There is no session "+id+" of "+profile+".")
	}
	a.mu.Lock()
	runs := slices.Collect(maps.Values(a.runs))
	a.mu.Unlock()
	for _, r := range runs {
		if r.sessionID() != session.GetId() {
			continue
		}
		r.mu.Lock()
		if r.profile == profile {
			r.system = nil
		}
		r.mu.Unlock()
	}
	return nil
}

// What a new session of the profile of the settings, in the directory and shown on the surface, would be sent, for prompt-size
func (a *Agent) Preview(ctx context.Context, settings *config.Config, directory, surface string) (*prompt.Env, map[string]string, error) {
	instance, route, err := a.routeModel(settings, "", settings.GetString(agentconfig.Provider), settings.GetString(agentconfig.Model))
	if err != nil {
		route = provider.Route{Provider: instance.ID, Model: settings.GetString(agentconfig.Model)}
	}
	// What telling the focus found of the folder is what the prompt's coding posture takes, so the folder is looked at once
	focus, coding := agentprompt.Focusing(settings, surface, directory)
	toolEnv := &tools.Env{Cwd: directory, Config: settings, Platform: surface}
	assembly := a.assemble(ctx, nil, toolEnv, settings, route, a.offered(toolEnv, focus, nil))
	definitions := assembly.Definitions
	toolsets := map[string]string{}
	for _, def := range append(a.tools.Tools(), assembly.Defs...) {
		toolsets[def.Name] = def.Toolset
	}
	env := a.promptEnv(settings, "", directory, surface, instance, route, definitions, time.Now())
	env.Focus, env.Coding = focus, coding
	return env, toolsets, nil
}

// Lists the personalities outside this app, or sets the one every session of the profile speaks with from its next message on, saying what
// its row under Agent says
func (a *Agent) Personality(id, name string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	settings := a.settings(r)
	if name = strings.TrimSpace(name); name == "" {
		current := strings.ToLower(strings.TrimSpace(settings.GetString(agentconfig.Personality)))
		lines := []string{"**Personalities**", "", "- `none`: the agent's own tone"}
		if current == "" {
			lines[2] += " · In use"
		}
		for _, personality := range agentprompt.Personalities(settings) {
			mark := ""
			if personality.Name == current {
				mark = " · In use"
			}
			lines = append(lines, "- `"+personality.Name+"`: "+personality.About()+mark)
		}
		return strings.Join(append(lines, "", "Usage: /personality [name|none]"), "\n"), nil
	}
	personality, ok := agentprompt.Find(settings, name)
	if !ok {
		var names []string
		for _, known := range agentprompt.Personalities(settings) {
			names = append(names, "`"+known.Name+"`")
		}
		return "", errors.New("There is no personality named `" + strings.ToLower(name) + "`. You can choose `none`, " + strings.Join(names, ", ") + ".")
	}
	var stored any
	if personality.Name != "" {
		stored = personality.Name
	}
	// The personality of new sessions, as its row under Agent sets it, which every session of the profile takes from its next message
	if err := a.config.In(r.profileName()).Change(agentconfig.Personality, stored); err != nil {
		return "", err
	}
	if personality.Name == "" {
		return "The agent speaks with no personality from your next message.", nil
	}
	return "Personality is now " + strs.Capital(personality.Name) + ". Takes effect from your next message.", nil
}
