package server

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providertarget "github.com/nickheyer/icebath/v2/internal/provider/target"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/internal/skills"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/pasted"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// titleParts returns what a title is made from: the typed words with each paste's chip label taken out, and the first paste's text.
// A message sent with no chip is its own words, with no paste.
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

// title gives the session a title from the message the user sent: an instant title from its first line right away, then a better title
// that the title model writes. The first message always tries. The second and third messages try again while the title is still the
// instant title. Later messages try only while the session has no title
func (a *Agent) title(ctx context.Context, r *run, store sessions.Store, aux *auxiliary.Client, route provider.Route, message, preview string) {
	// A message that loads skills gets its title from the text the user typed: the slash command and its instruction
	if described, ok := skills.Describe(message, " "); ok {
		message = described
	}
	// The paths and addresses named by its @ references say nothing about its subject, so they are left out
	if a.references != nil {
		message = a.references.Stripped(aux.Config, message)
	}
	// A paste with no typed words still titles the session
	if !sessions.Titleable(message) && strings.TrimSpace(preview) == "" {
		return
	}
	task := auxiliary.Task{Name: sessions.TitleTask}
	if !aux.Config.GetBool(task.Key(sessions.TitleEnabled)) {
		return
	}
	// No automatic title replaces one the model wrote or the user gave, and a session with no title tries at every message
	session, err := store.Get(ctx, r.sessionID())
	if err != nil || upgradedTitle(session) {
		return
	}
	if session.GetTitle() != "" {
		history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
		if err != nil {
			return
		}
		// The messages a person wrote, the notices, hidden turns and steers of the session left out
		turns := 0
		for _, m := range history {
			if m.GetRole() == sessionsv1.Role_ROLE_USER && m.GetDisplay() == "" && sessions.Titleable(m.GetText()) {
				turns++
			}
		}
		// A session titled from its first message keeps that title unless retitling is on, and then tries again from its second and third
		// messages. The provisional title a bare greeting gets is no such title: the second or third message with a subject replaces it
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
	// The title model's call outlives the turn, even a stopped turn, but not icebath itself: closing icebath waits for the call to finish.
	// A call made once the user moved the session to another profile, provider or model is not made, as it would bring back a model its
	// server may have let go of
	chose := a.runsOn(r)
	upgrade := func() {
		ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		defer context.AfterFunc(a.ctx, cancel)()
		if a.runsOn(r) != chose {
			log.Debug().Str("session", r.sessionID()).Msg("The title model was not called, as the session moved to another model")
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

// Whether the session's title is one the model wrote or the user gave, which no automatic title replaces. A title with no source ranks as
// the user's, as the store ranks it
func upgradedTitle(session *sessionsv1.Session) bool {
	source := session.GetTitleSource()
	return session.GetTitle() != "" && (source == "" || sessions.TitleRank(source) > sessions.TitleRank(sessions.TitleDerived))
}

// sharesEndpoint reports whether the title model would run on the server of this computer or of the user's own address that serves the
// turn, which then finishes the turn first, as a server with one slot would serve the title's format into the turn. The title task's first
// route is compared with the turn's by address, so another provider of the profile on the same server shares it too. A title route that
// can't be resolved shares it, as nothing then shows it runs elsewhere
func sharesEndpoint(ctx context.Context, aux *auxiliary.Client, route provider.Route) bool {
	first, err := aux.Route(ctx, sessions.TitleTask)
	return err != nil || provider.SameEndpoint(provider.IdentityOf(first), provider.IdentityOf(route))
}

// The profile the session runs on and the provider and model its run picked, each empty where the session's settings name them
func (r *run) chosen() [3]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return [3]string{r.profile, r.provider, r.model}
}

// The profile, provider and model the session runs on as it chose them, a model shortcut read as what it names: what its run picked,
// otherwise what the session's own settings and its profile's settings name, as the session's route is made from them
func (a *Agent) runsOn(r *run) [3]string {
	chosen := r.chosen()
	settings := a.ownSettings(r)
	t := a.resolver().Expand(settings, providertarget.Target{Provider: cmp.Or(chosen[1], strings.TrimSpace(settings.GetString(agentconfig.Provider))),
		Model: cmp.Or(chosen[2], strings.TrimSpace(settings.GetString(agentconfig.Model)))})
	return [3]string{chosen[0], t.Provider, t.Model}
}

// keptTitle returns the title with the session's redaction applied, the values its profile holds and every secret masked whatever the
// profile says, phone numbers unless the profile shows them in replies and chat messages, and in the form the store keeps it. Empty when
// the store would refuse it
func keptTitle(settings *config.Config, title string) string {
	masked := redact.Text(settings.Profile(), title, redact.Mode{Force: true, URLs: true, Phones: !settings.GetBool(toolsconfig.RedactPhones)})
	kept, err := sessions.SanitizeTitle(masked)
	if err != nil {
		return ""
	}
	return kept
}

// subagentTitle gives a subagent's session the title Subagent: and its goal's first line, at derived authority and with no model call, as
// subagents start in bulk and the prefix tells them apart from conversations in the session lists. A session with a title keeps it, and a
// title another session holds takes the next number
func (a *Agent) subagentTitle(ctx context.Context, r *run, store sessions.Store, goal string) {
	// The goal its task was given titles it, never a later message of the subagent's, such as the retry an answer the contract refused gets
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
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("A subagent's session could not be titled")
		return
	}
	if stored != "" {
		a.titled(r, stored)
	}
}

// numbered writes the title at the authority of source with the session's redaction, and when another session holds it, the title with
// the next free number: the receipt stream's number for a write the stream answered as taken, otherwise the store's. A title too long to
// take a number is cut to make room for one. It returns the stored title, empty when a title with more authority kept its place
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
	// The stream numbers a title only for the execution whose own write the store just answered as taken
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

// Writes the title the model gives, taking a numbered one when another session holds it, and tells the watchers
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
			// The provider's cheapest priced model with tools and a long enough context. Default: the session's own model
			if helper := a.models.Host().HelperModel(ctx, aux.Config, route, ""); helper != "" && helper != route.Model {
				request.Model = helper
			}
		}
	}
	title, source, err := sessions.GenerateTitle(ctx, aux, request)
	// A call that icebath's close cut short ends here, with nothing told and nothing written
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Title generation failed")
		detail := strs.Line(maskedFailure(r.profileName(), err.Error()))
		r.mu.Lock()
		a.notify(r, "⚠ The helper model could not title this session: "+strings.TrimSuffix(cmp.Or(detail, "no reason given"), ".")+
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

// errTitleTaken is the failure of a title the store answered a write of the receipt stream as taken, reserved or too long
var errTitleTaken = errors.New(workers.TitleUnavailableText)

// retitle sets the title of the session at the authority of source and returns the stored title, empty when a title with more authority
// kept its place or the title is the one the session has. While the run writes through a receipt stream, the title is a write of that
// stream, and a title the store did not take is errTitleTaken. A write the store refused because the execution of its turn takes no
// write any more, as once its turn ended, and a run without a stream set the title with the store's own verb. Any other failure of the
// stream is returned: a write whose outcome is unknown may have landed, and a refusal that stands stops every later write of the turn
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

// Tells the watchers the session's new title, once for each change
func (a *Agent) titled(r *run, title string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if title == r.title {
		return
	}
	r.title = title
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Title{Title: title}})
}

// followTitles shows each running session's watchers the title changes in the store, whoever made them, such as a user renaming the
// session from the sessions list, until icebath closes. A session that a compression just continued gave its title to its
// continuation, which its run moves to a moment later, so the title the run's windows show is never cleared in between.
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
				if session, err := store.Get(a.ctx, r.sessionID()); err == nil && session.GetEndReason() != sessions.EndCompression {
					a.titled(r, session.GetTitle())
					// A surface changed in the store, such as by a hand-over to a chat app, is the run's too
					a.surfaced(r, surfaceOf(session))
				}
			}
		}
	}
}
