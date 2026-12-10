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
	"github.com/rs/zerolog/log"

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
	// What it was built for: the profile, the provider and model, the directory, the posture, the tools, the skills and the settings that
	// gate its guidance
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
	// Surface it was built on, whose hints and Platform line it carries. A session taken up on another surface keeps it and is told of the
	// switch with its next message (surface.go)
	surface string
	// The store holds it with its record. One the store did not take is stored again on the next turn
	saved bool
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
	if text := strings.TrimSpace(s.named(route, primary) + "\n\n" + s.overlay); text != "" {
		return append([]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_SYSTEM, Text: text}}, s.prefill...)
	}
	return s.prefill
}

// The system prompt as a request on the route sends it before the overlay, its Model and Provider lines naming the route a fallback runs on
func (s *system) named(route, primary provider.Route) string {
	if routeKey(route) != routeKey(primary) {
		return renamed(s.text, route)
	}
	return s.text
}

// Start of the system message of a request on the route that the session's own prompt makes up, before what the personality or the
// user's own instructions add, where a prompt cache splits the prompt (provider.Request.SessionSystem). Empty when the prompt is empty
func (s *system) session(route, primary provider.Route) string {
	return strings.TrimSpace(s.named(route, primary))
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
	// The prompt is built again when what it was built for changes, the edit format the model's facts state among it. The surface it is
	// shown on is not: a session taken up on another surface keeps its prompt and is told of the switch with its next message
	// (surface.go). The guidance the session's record gates is decided by that record as the prompt is built, so its count of replies
	// moves no byte of a prompt in hand, and the settings that gate it count here. The session's id counts while the prompt names it
	passed := ""
	if settings.GetBool(agentconfig.PassSessionID) {
		passed = env.SessionID
	}
	// The key of a prompt built on the surface. The coding focus turns with the surface as well, so a prompt in hand is keyed with the focus
	// of the surface it was built on, which a switch alone leaves as it was
	keys := map[string]string{}
	keyOn := func(surface string) string {
		if key, ok := keys[surface]; ok {
			return key
		}
		focus := env.Focus
		if surface != env.Platform {
			focus, _ = agentprompt.Focusing(settings, surface, env.Cwd)
		}
		keys[surface] = strings.Join([]string{settings.Profile(), env.Provider, env.Kind, env.Model, env.Cwd, passed, fmt.Sprint(focus,
			env.OneShot, env.IgnoreRules), strings.Join(env.Tools, ","), strings.Join(env.Skills, ","),
			fmt.Sprint(settings.Get(agentconfig.ToolUseEnforcement), settings.Get(agentconfig.ExecutionGuidance)),
			fmt.Sprint(env.Facts.Extra[agentprompt.EditFormat])}, "\x00")
		return keys[surface]
	}
	r.mu.Lock()
	previous := r.system
	r.mu.Unlock()
	record := promptRecordOf(session)
	// The refresh count is read before the prompt is built, so a refresh asked for while it is built is taken on the next turn. One that
	// can't be read is taken as the count of the prompt in hand, which so stays
	var epoch int64
	switch {
	case previous != nil:
		epoch = previous.epoch
	case record != nil:
		epoch = record.Epoch
	}
	if storeErr == nil {
		if asked, err := store.PromptEpoch(ctx, r.sessionID()); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not read whether a refresh of the session's prompt was asked for, so the prompt it holds is used again")
		} else {
			epoch = asked
		}
	}
	built := previous
	if built != nil && built.epoch != epoch {
		log.Info().Str("session", r.sessionID()).Int64("refresh", epoch).Msg("A refresh of the session's prompt was asked for, so it is built again from the current sources")
		built = nil
	}
	// A refresh builds the prompt again from the current sources: the memory and the skills the session keeps for its prompt are read again
	if previous != nil && previous.epoch != epoch || previous == nil && record != nil && record.Epoch != epoch {
		a.unkeep(r)
	}
	// Whether the session stored a prompt before, so one built now goes on with it rather than starting it. A prompt in hand that a refresh
	// put aside is the newest the store can hold too
	stored := record != nil
	if previous == nil && storeErr == nil {
		surface := env.Platform
		if record != nil {
			surface = record.Surface
		}
		if built, stored = a.storedPrompt(ctx, store, settings, r.sessionID(), record, keyOn(surface), epoch, r.shell()); built != nil {
			r.mu.Lock()
			r.system = built
			r.mu.Unlock()
		}
	}
	switch {
	case built != nil && built.key == keyOn(built.surface):
		// A prompt in hand that the store did not take is stored again, its bytes as they were sent
		if !built.saved && storeErr == nil && a.keepPrompt(ctx, store, r.sessionID(), built, env.Tools) {
			saved := *built
			saved.saved = true
			r.mu.Lock()
			if r.system == built {
				r.system = &saved
			}
			r.mu.Unlock()
			built = &saved
		}
	default:
		if storeErr == nil {
			if history, err := store.Messages(ctx, session.GetId(), sessions.Model); err == nil {
				env.Conduct = conduct(history)
			}
		}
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
		built = &system{key: keyOn(env.Platform), text: prompt.Join(sections), static: prompt.Prefix(sections), prefill: prefill, epoch: epoch,
			surface: env.Platform}
		if storeErr == nil {
			built.saved = a.keepPrompt(ctx, store, r.sessionID(), built, env.Tools)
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
		// The session's first prompt starts it as its hooks know it. One built again, for a refresh, a compaction, another model, folder
		// or set of tools, goes on with the session
		if previous == nil && !stored {
			a.hooks.Fire(ctx, settings, hooks.SessionStarted{Session: session.GetId(), Model: env.Model, Platform: env.Platform})
		}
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

// Drops the text the session keeps for its prompt that a refresh reads again from the current sources, its memory and its skills, and has
// the skills index read from the skill folders whatever their versions say. The workspace snapshot of the session's start stays, and so
// does what tool search keeps for the pinned tool_search, as the pin stays
func (a *Agent) unkeep(r *run) {
	r.mu.Lock()
	maps.DeleteFunc(r.kept, func(name, _ string) bool { return name != tools.KeptSearch && !agentprompt.SessionStart(name) })
	r.mu.Unlock()
	if a.skills != nil {
		a.skills.Forget()
	}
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

// Lists the personalities outside this app, or sets the one this session and new sessions of the profile speak with from the next message
// on, saying what its row under Agent says
func (a *Agent) Personality(ctx context.Context, id, name string) (string, error) {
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
	// The session holds a personality of its own, so it keeps the one picked as well
	if err := a.keepOwn(ctx, r, map[string]any{agentconfig.Personality: personality.Name}); err != nil {
		return "", err
	}
	if personality.Name == "" {
		return "The agent speaks with no personality from your next message.", nil
	}
	return "Personality is now " + strs.Capital(personality.Name) + ". Takes effect from your next message.", nil
}
