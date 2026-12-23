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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentprompt "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// system caches a session's built system prompt so prompt caches stay stable until inputs or epoch change.
type system struct {
	// Cache key covering profile, provider, model, directory, posture, tools, skills, and gating settings.
	key  string
	text string
	// Bytes each prompt tier takes in text, so the parts a provider is set not to receive can be cut out as the prompt is sent.
	spans []int
	// Static prefix shared across sessions for block-level prompt caching.
	static string
	// Dynamic suffix from personality or user instructions.
	overlay string
	// Example prefill messages appended after the system prompt.
	prefill []*sessionsv1.Message
	// Prompt refresh epoch (a higher epoch forces rebuild).
	epoch int64
	// Surface the prompt was built on (cross-surface switches emit a notice on the next turn in surface.go).
	surface string
	// True once persisted to the session store.
	saved bool
}

// shaping carries surface and coding-focus inputs for prompt construction.
type shaping struct {
	surface string
	focus   bool
	coding  *bool
}

// messages returns the leading system prompt as route's provider receives it (with overlay and fallback route adjustments) and prefill
// messages. The overlay is always sent: it is the user's own instructions or a subagent's task, not a part of the built prompt.
func (s *system) messages(settings *config.Config, route, primary provider.Route) []*sessionsv1.Message {
	if text := strings.TrimSpace(s.named(settings, route, primary) + "\n\n" + s.overlay); text != "" {
		return append([]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_SYSTEM, Text: text}}, s.prefill...)
	}
	return s.prefill
}

// received returns the prompt text route's provider receives and the tiers it is made of: the whole prompt unless the provider's
// System prompt setting or the service of the route's kind leaves parts out. A prompt whose parts cannot be told apart is withheld
// whole, so a provider is never sent a part it goes without.
func (s *system) received(settings *config.Config, route provider.Route) (string, []prompt.Tier) {
	tiers := prompt.Received(settings, route)
	if len(tiers) == len(prompt.Tiers) {
		return s.text, tiers
	}
	text, ok := prompt.Cut(s.text, s.spans, tiers)
	if !ok {
		return "", nil
	}
	return text, tiers
}

// named returns the system prompt route's provider receives, adjusted for route when running on a fallback.
func (s *system) named(settings *config.Config, route, primary provider.Route) string {
	text, tiers := s.received(settings, route)
	// The Model and Provider lines belong to the turn tier, so without it there is nothing of the prompt's own to rename.
	if routeKey(route) != routeKey(primary) && slices.Contains(tiers, prompt.Turn) {
		return renamed(text, route)
	}
	return text
}

// session returns the cache-split session prompt prefix before overlay, or empty.
func (s *system) session(settings *config.Config, route, primary provider.Route) string {
	return strings.TrimSpace(s.named(settings, route, primary))
}

// prefix returns the static prefix of the prompt route's provider receives: the static tiers it is sent, or empty when it is sent none.
func (s *system) prefix(settings *config.Config, route provider.Route) string {
	_, tiers := s.received(settings, route)
	static := slices.DeleteFunc(slices.Clone(tiers), func(tier prompt.Tier) bool { return !slices.Contains(prompt.Static, tier) })
	switch len(static) {
	case 0:
		return ""
	case len(prompt.Static):
		return s.static
	}
	text, _ := prompt.Cut(s.text, s.spans, static)
	return text
}

// system returns the session's cached system prompt and prompt.Env, rebuilding if inputs or epoch changed.
func (a *Agent) system(ctx context.Context, r *run, settings *config.Config, session *sessionsv1.Session, instance provider.Instance, route provider.Route,
	definitions []map[string]any, shape shaping) (*system, *prompt.Env, error) {
	env := a.promptEnv(settings, session.GetId(), session.GetDirectory(), shape.surface, instance, route, definitions, session.GetCreated().AsTime())
	env.Focus, env.Coding, env.OneShot = shape.focus, shape.coding, r.oneshot
	r.mu.Lock()
	// Combine session skills with any turn-specific skill requests.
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
	// Rebuild when model, tool, or setting inputs change (including edit format). Surface switches do not invalidate the prompt.
	passed := ""
	if settings.GetBool(agentconfig.PassSessionID) {
		passed = env.SessionID
	}
	// Key prompts using the coding focus of the surface they were built on.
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
			fmt.Sprint(env.Facts.Extra[agentprompt.EditFormat]),
			// Session state a registrant's sections depend on, such as the user's own computer the session can act on: a stored prompt
			// built for another computer, or for none, is never reused.
			a.prompts.Key(env)}, "\x00")
		return keys[surface]
	}
	r.mu.Lock()
	previous := r.system
	r.mu.Unlock()
	record := promptRecordOf(session)
	// Read prompt epoch before building so concurrent refreshes apply on the next turn.
	var epoch int64
	switch {
	case previous != nil:
		epoch = previous.epoch
	case record != nil:
		epoch = record.Epoch
	}
	if storeErr == nil {
		if asked, err := store.PromptEpoch(ctx, r.sessionID()); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to read session prompt epoch, so the cached prompt is reused")
		} else {
			epoch = asked
		}
	}
	built := previous
	if built != nil && built.epoch != epoch {
		log.Info().Str("session", r.sessionID()).Int64("refresh", epoch).
			Msg("Session prompt refresh requested, so the prompt is rebuilt from current sources")
		built = nil
	}
	// Clear cached memory and skills on refresh so they are re-read from current sources.
	if previous != nil && previous.epoch != epoch || previous == nil && record != nil && record.Epoch != epoch {
		a.unkeep(r)
	}
	// Track whether the session already had a persisted prompt before deciding SessionStarted hooks.
	stored := record != nil
	if previous == nil && storeErr == nil {
		surface := env.Platform
		if record != nil {
			surface = record.Surface
		}
		if built, stored = a.storedPrompt(ctx, store, settings, r.sessionID(), r.bareSettings(), record, keyOn(surface), epoch, r.shell()); built != nil {
			r.mu.Lock()
			r.system = built
			r.mu.Unlock()
		}
	}
	switch {
	case built != nil && built.key == keyOn(built.surface):
		// Retry persisting an unsaved in-memory prompt.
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
		prefill, err := a.examples.of(session.GetId(), r.bareSettings(), settings, r.shell())
		if err != nil {
			notes = append(notes, err.Error())
		}
		built = &system{key: keyOn(env.Platform), text: prompt.Join(sections), spans: prompt.Spans(sections), static: prompt.Prefix(sections),
			prefill: prefill, epoch: epoch, surface: env.Platform}
		if storeErr == nil {
			built.saved = a.keepPrompt(ctx, store, r.sessionID(), built, env.Tools)
		}
		r.mu.Lock()
		r.system = built
		// What building the prompt left out or could not read is something the person should heed.
		for _, note := range notes {
			a.warned(r, note)
		}
		r.mu.Unlock()
		// Broadcast prompt-scanner findings to listeners including the session notice stream.
		for _, found := range flagged {
			a.prompts.Report(ctx, found)
		}
		// Fire SessionStarted only for the session's initial prompt.
		if previous == nil && !stored {
			a.hooks.Fire(ctx, settings, hooks.SessionStarted{Session: session.GetId(), Model: env.Model, Platform: env.Platform})
		}
	}
	turn := *built
	turn.overlay = agentprompt.Overlay(settings, r.shell())
	if r.child != nil {
		// Subagents use their task brief instead of profile personality.
		turn.overlay = r.child.prompt
	}
	env.Note, env.Keep = nil, nil
	return &turn, env, nil
}

// unkeep clears refreshable prompt fragments and resets the skills index while keeping workspace snapshots and tool pins.
func (a *Agent) unkeep(r *run) {
	r.mu.Lock()
	maps.DeleteFunc(r.kept, func(name, _ string) bool { return name != tools.KeptSearch && !agentprompt.SessionStart(name) })
	r.mu.Unlock()
	// A refresh asks for current sources, so the example messages are read again too (prefills.go).
	a.examples.drop(r.sessionID())
	if a.skills != nil {
		a.skills.Refresh()
	}
}

// promptEnv constructs the prompt.Env used to build or inspect a session's system prompt.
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
		Unsent:        prompt.Unsent(settings, route),
	}
}

// conduct counts assistant replies and those nudged to continue after announcing work without calling tools.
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

// Refresh clears the cached system prompt for matching sessions in settings' profile.
func (a *Agent) Refresh(ctx context.Context, settings *config.Config, id string) error {
	profile := settings.Profile()
	store, err := a.store()
	if err != nil {
		return err
	}
	session, err := store.Resolve(ctx, profile, id)
	if err != nil || session.GetProfile() != profile {
		return connect.NewError(connect.CodeNotFound, "Session "+id+" not found in profile "+profile+".")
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

// Preview builds a sample prompt.Env and toolset map for a prospective session.
func (a *Agent) Preview(ctx context.Context, settings *config.Config, directory, surface string) (*prompt.Env, map[string]string, error) {
	instance, route, err := a.routeModel(settings, "", settings.GetString(agentconfig.Provider), settings.GetString(agentconfig.Model))
	if err != nil {
		route = provider.Route{Provider: instance.ID, Model: settings.GetString(agentconfig.Model)}
	}
	// Reuse the directory focus result across tool assembly and prompt construction.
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

// Personality lists available personalities or sets the active personality for the session and profile.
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
	// Update the profile default for new sessions, unless the session ignores the profile's settings: then only the session changes.
	if !r.ignoresSettings() {
		if err := a.config.In(r.profileName()).Change(agentconfig.Personality, stored); err != nil {
			return "", err
		}
	}
	// Update the session-specific override as well.
	if err := a.keepOwn(ctx, r, map[string]any{agentconfig.Personality: personality.Name}); err != nil {
		return "", err
	}
	if personality.Name == "" {
		return "The agent will use no personality starting with your next message.", nil
	}
	return "Personality is now " + strs.Capital(personality.Name) + ". Takes effect from your next message.", nil
}
