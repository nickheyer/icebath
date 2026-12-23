package server

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providertarget "github.com/lotekrelay/icebath/v2/internal/provider/target"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/pasted"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// titleParts returns the typed text with paste labels removed, along with the first paste's content.
// Unfolded messages return the typed text and an empty paste string.
func titleParts(display, text string) (string, string) {
	if display == "" {
		return text, ""
	}
	folded, ok := pasted.Unfolded(display, text)
	if !ok {
		return display, ""
	}
	typed := display
	for _, paste := range folded {
		typed = strings.Replace(typed, paste.Label, " ", 1)
	}
	return strings.TrimSpace(typed), folded[0].Text
}

// title derives an immediate session title from the user message and optionally upgrades it with the title model.
// The first message always attempts generation. The second and third retry while the title stays derived, and later messages retry only if empty.
func (a *Agent) title(ctx context.Context, r *run, store sessions.Store, aux *auxiliary.Client, route provider.Route, message, preview string) {
	// Use the typed slash command and arguments rather than expanded skill bodies when deriving titles.
	if described, ok := skills.Describe(message, " "); ok {
		message = described
	}
	// Strip @ reference paths and URLs that do not reflect the subject.
	if a.references != nil {
		message = a.references.Stripped(aux.Config, message)
	}
	// Pasted text alone can still title a session.
	if !sessions.Titleable(message) && strings.TrimSpace(preview) == "" {
		return
	}
	task := auxiliary.Task{Name: sessions.TitleTask}
	if !aux.Config.GetBool(task.Key(sessions.TitleEnabled)) {
		return
	}
	// Never overwrite user-supplied or model-generated titles. Empty titles retry on every turn.
	session, err := store.Get(ctx, r.sessionID())
	if err != nil || upgradedTitle(session) {
		return
	}
	if session.GetTitle() != "" {
		history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
		if err != nil {
			return
		}
		// Count user-authored turns, excluding notices, hidden turns, and steering messages.
		turns := 0
		for _, m := range history {
			if m.GetRole() == sessionsv1.Role_ROLE_USER && m.GetDisplay() == "" && sessions.Titleable(m.GetText()) {
				turns++
			}
		}
		// Keep first-turn derived titles unless retitling is enabled. Allow second and third turns to replace provisional greeting titles.
		if turns > 1 && (turns > 3 || !aux.Config.GetBool(task.Key(sessions.TitleRetitle)) && !sessions.Provisional(session.GetTitle())) {
			return
		}
	}
	if derived := keptTitle(aux.Config, sessions.DeriveTitle(message, preview)); derived != "" {
		if stored, err := a.retitle(ctx, store, r, derived, sessions.TitleDerived); err != nil {
			log.Debug().Str("session", r.sessionID()).Err(err).Msg("Instant title failed")
		} else if stored != "" {
			a.titled(r, stored)
		}
	}
	if !aux.Config.GetBool(task.Key(sessions.TitleUpgrade)) {
		return
	}
	// Title generation outlives a cancelled turn, but shuts down gracefully during agent Close.
	// Skip the call if the user switched profiles, providers, or models to avoid reloading an evicted model.
	chose := a.runsOn(r)
	upgrade := func() {
		ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		defer context.AfterFunc(a.ctx, cancel)()
		if a.runsOn(r) != chose {
			log.Debug().Str("session", r.sessionID()).Msg("Skipped title model call after session changed model")
			return
		}
		a.upgradeTitle(ctx, r, store, aux, route, message, preview)
	}
	spec, _ := a.providers.RouteSpec(route)
	ownServer := route.Resolved != nil && (route.Resolved.Owned || route.Resolved.Own())
	if (route.Local || spec.Local || ownServer) && sharesEndpoint(ctx, aux, route) {
		r.mu.Lock()
		r.life.title = upgrade
		r.mu.Unlock()
		return
	}
	a.aside(upgrade)
}

// upgradedTitle reports whether the session already has a user-set or model-generated title (or an unsourced legacy title).
func upgradedTitle(session *sessionsv1.Session) bool {
	source := session.GetTitleSource()
	return session.GetTitle() != "" && (source == "" || sessions.TitleRank(source) > sessions.TitleRank(sessions.TitleDerived))
}

// sharesEndpoint reports whether the title task would share the local or turn server endpoint, which requires deferring titling until after the turn finishes.
// Unresolvable title routes are treated as shared conservatively.
func sharesEndpoint(ctx context.Context, aux *auxiliary.Client, route provider.Route) bool {
	first, err := aux.Route(ctx, sessions.TitleTask)
	return err != nil || provider.SameEndpoint(provider.IdentityOf(first), provider.IdentityOf(route))
}

// chosen returns the active profile and resolved provider/model for the run, leaving unconfigured fields empty.
func (r *run) chosen() [3]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return [3]string{r.profile, r.provider, r.model}
}

// runsOn returns the effective profile, expanded provider, and model for the session.
func (a *Agent) runsOn(r *run) [3]string {
	chosen := r.chosen()
	settings := a.ownSettings(r)
	t := a.resolver().Expand(settings, providertarget.Target{Provider: cmp.Or(chosen[1], strings.TrimSpace(settings.GetString(agentconfig.Provider))),
		Model: cmp.Or(chosen[2], strings.TrimSpace(settings.GetString(agentconfig.Model)))})
	return [3]string{chosen[0], t.Provider, t.Model}
}

// keptTitle redacts secrets, URLs, and optionally phone numbers before validating and normalizing the title, returning empty if invalid.
func keptTitle(settings *config.Config, title string) string {
	masked := redact.Text(settings.Profile(), title, redact.Mode{Force: true, URLs: true, Phones: !settings.GetBool(toolsconfig.RedactPhones)})
	kept, err := sessions.SanitizeTitle(masked)
	if err != nil {
		return ""
	}
	return kept
}

// subagentTitle sets a derived "Subagent: <goal>" title without calling a model, skipping sessions that already have a title and numbering duplicates.
func (a *Agent) subagentTitle(ctx context.Context, r *run, store sessions.Store, goal string) {
	// Title from the initial task goal rather than later retry messages.
	if c := r.subagent(); c != nil {
		goal = c.goal
	}
	session, err := store.Get(ctx, r.sessionID())
	if err != nil || session.GetTitle() != "" {
		return
	}
	title := sessions.SubagentTitle(goal)
	if title == "" {
		return
	}
	stored, err := a.numbered(ctx, store, r, session, title, sessions.TitleDerived)
	if err != nil {
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Failed to set subagent title")
		return
	}
	if stored != "" {
		a.titled(r, stored)
	}
}

// numbered redacts and saves title at source authority, appending a numeric suffix if another session already uses it.
// Returns empty if a higher-authority title kept its place.
func (a *Agent) numbered(ctx context.Context, store sessions.Store, r *run, session *sessionsv1.Session, title, source string) (string, error) {
	if title = keptTitle(a.settings(r), title); title == "" {
		return "", nil
	}
	stored, err := a.retitle(ctx, store, r, title, source)
	if err == nil {
		return stored, nil
	}
	_, conflict := errors.AsType[*sessions.TitleConflict](err)
	taken := errors.Is(err, errTitleTaken)
	if !conflict && !taken {
		return "", err
	}
	base := sessions.FitTitle(title)
	next, nextErr := "", error(nil)
	// Use the receipt stream only if it just rejected the write as a duplicate.
	if stream := r.writesThrough(); stream != nil && taken {
		next, nextErr = workers.NextTitle(ctx, stream, base)
	}
	if next == "" || nextErr != nil {
		next, nextErr = store.NextTitle(ctx, session.GetProfile(), base)
	}
	if nextErr != nil {
		return "", nextErr
	}
	if next == title {
		return "", err
	}
	return a.retitle(ctx, store, r, next, source)
}

// upgradeTitle generates and saves a model-written title, numbering duplicates and notifying title watchers.
func (a *Agent) upgradeTitle(ctx context.Context, r *run, store sessions.Store, aux *auxiliary.Client, route provider.Route, message,
	preview string) {
	session, err := store.Get(ctx, r.sessionID())
	if err != nil || upgradedTitle(session) {
		return
	}
	request := sessions.TitleRequest{Message: message, Preview: preview}
	task := auxiliary.Task{Name: sessions.TitleTask}
	if aux.Config.GetBool(task.Key(sessions.TitleHelper)) && route.Model != "" {
		if pinned := aux.Config.GetString(task.Key(auxiliaryconfig.Provider)); pinned == "" || pinned == auxiliaryconfig.Auto || pinned == auxiliaryconfig.Main {
			// Pick the provider's cheapest priced model supporting tools and sufficient context.
			if helper := a.models.Host().HelperModel(ctx, aux.Config, route, ""); helper != "" && helper != route.Model {
				request.Model = helper
			}
		}
	}
	title, source, err := sessions.GenerateTitle(ctx, aux, request)
	// Exit silently if cancelled during shutdown.
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Title generation failed")
		detail := strs.Line(maskedFailure(r.profileName(), err.Error()))
		r.mu.Lock()
		a.warned(r, "The helper model could not title this session: "+strings.TrimSuffix(cmp.Or(detail, "no reason given"), ".")+
			". Check its model with /settings session titles.")
		r.mu.Unlock()
	}
	if title == "" {
		title, source = sessions.DeriveTitle(message, preview), sessions.TitleDerived
	}
	if title == "" {
		return
	}
	stored, err := a.numbered(ctx, store, r, session, title, source)
	if err != nil {
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Failed to set auto-generated title")
		return
	}
	if stored != "" {
		a.titled(r, stored)
	}
}

// errTitleTaken indicates that the title receipt stream rejected the write as taken, reserved, or too long.
var errTitleTaken = errors.New(workers.TitleUnavailableText)

// retitle updates the session title at source authority via the receipt stream when active, or directly via store.
// Returns errTitleTaken on title conflict, or propagates stream/stop errors so callers fence out stale writes.
func (a *Agent) retitle(ctx context.Context, store sessions.Store, r *run, title, source string) (string, error) {
	id := r.sessionID()
	stream := r.writesThrough()
	if stream == nil {
		return store.SetTitle(ctx, id, title, source)
	}
	result, blind, err := receipted(ctx, store, stream, func() (workers.TitleResult, error) {
		return workers.SetTitle(ctx, stream, &title, workers.TitleSource(source))
	})
	switch {
	case err != nil:
		if _, stopped := errors.AsType[*workers.Stopped](err); stopped || !errors.Is(err, fault.ErrStaleGeneration) {
			return "", err
		}
		return store.SetTitle(ctx, id, title, source)
	case result.Error != "":
		return "", errTitleTaken
	case !blind && !result.Value:
		return "", nil
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return "", err
	}
	return session.GetTitle(), nil
}

// titled updates r.title and notifies watchers when the title changes.
func (a *Agent) titled(r *run, title string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if title == r.title {
		return
	}
	r.title = title
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Title{Title: title}})
}

// followTitles forwards store title changes to active session watchers until shutdown, skipping compression-ended sessions
// so a running window does not briefly clear its title before switching to the continuation session.
func (a *Agent) followTitles() {
	store, err := a.store()
	if err != nil {
		return
	}
	changes, stop := store.Subscribe()
	defer stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case ids, ok := <-changes:
			if !ok {
				return
			}
			runs := a.held()
			if len(ids) > 0 {
				runs = slices.DeleteFunc(runs, func(r *run) bool { return !slices.Contains(ids, r.sessionID()) })
			}
			for _, r := range runs {
				// Where the run is before its record is read, so a move this process makes while the record is on its way is told
				// from one the record brings (followSurface).
				r.mu.Lock()
				moves, on := r.moves, r.surface
				r.mu.Unlock()
				if session, err := store.Get(a.ctx, r.sessionID()); err == nil && session.GetEndReason() != sessions.EndCompression {
					a.titled(r, session.GetTitle())
					// Sync store-side interface changes (e.g., chat app handovers) to the run as well.
					a.followSurface(r, surfaceOf(session), moves, on)
				}
			}
		}
	}
}
