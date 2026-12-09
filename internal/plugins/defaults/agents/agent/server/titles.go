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
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/internal/skills"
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
	hasPaste := strings.TrimSpace(preview) != ""
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		return
	}
	turns := 0
	for _, m := range history {
		if m.GetRole() == sessionsv1.Role_ROLE_USER && sessions.Titleable(m.GetText()) {
			turns++
		}
	}
	session, err := store.Get(ctx, r.sessionID())
	if err != nil {
		return
	}
	upgraded := session.GetTitle() != "" && sessions.TitleRank(session.GetTitleSource()) > sessions.TitleRank(sessions.TitleDerived)
	// A paste with no typed words still titles the session
	if turns > 1 && (upgraded || turns > 3 && session.GetTitle() != "") || !sessions.Titleable(message) && !hasPaste {
		return
	}
	task := auxiliary.Task{Name: sessions.TitleTask}
	if !aux.Config.GetBool(task.Key(sessions.TitleEnabled)) {
		return
	}
	// A session titled from its first message keeps that title unless retitling is on
	if turns > 1 && session.GetTitle() != "" && !aux.Config.GetBool(task.Key(sessions.TitleRetitle)) {
		return
	}
	if derived := sessions.DeriveTitle(message, preview); derived != "" {
		if stored, err := a.retitle(ctx, store, r, derived, sessions.TitleDerived); err != nil {
			log.Debug().Str("session", r.sessionID()).Err(err).Msg("Instant title failed")
		} else if stored != "" {
			a.titled(r, stored)
		}
	}
	if !aux.Config.GetBool(task.Key(sessions.TitleUpgrade)) {
		return
	}
	// The title model's call outlives the turn, even a stopped turn, but not icebath itself: closing icebath waits for the call to finish
	upgrade := func() {
		ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		defer context.AfterFunc(a.ctx, cancel)()
		a.upgradeTitle(ctx, r, store, aux, route, message, preview)
	}
	if route.Local && sharesEndpoint(aux, task, route) {
		r.mu.Lock()
		r.life.title = upgrade
		r.mu.Unlock()
		return
	}
	a.aside(upgrade)
}

// sharesEndpoint reports whether the title model would run on the local server that serves the turn, which then finishes the turn first.
// That happens when the title task's provider is unset, auto or main, or is the same provider as the turn
func sharesEndpoint(aux *auxiliary.Client, task auxiliary.Task, route provider.Route) bool {
	pinned := strings.TrimSpace(aux.Config.GetString(task.Key(auxiliaryconfig.Provider)))
	return pinned == "" || pinned == auxiliaryconfig.Auto || pinned == auxiliaryconfig.Main || pinned == route.Provider
}

// Writes the title the model gives, taking a numbered one when another session holds it, and tells the watchers
func (a *Agent) upgradeTitle(ctx context.Context, r *run, store sessions.Store, aux *auxiliary.Client, route provider.Route, message,
	preview string) {
	session, err := store.Get(ctx, r.sessionID())
	if err != nil || session.GetTitle() != "" && sessions.TitleRank(session.GetTitleSource()) > sessions.TitleRank(sessions.TitleDerived) {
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
	stored, err := a.retitle(ctx, store, r, title, source)
	if err != nil {
		next, nextErr := "", error(nil)
		// The stream numbers a title only for the execution whose own write the store just answered as taken
		if stream := r.writesThrough(); stream != nil && errors.Is(err, errTitleTaken) {
			next, nextErr = workers.NextTitle(ctx, stream, title)
		}
		if next == "" || nextErr != nil {
			next, nextErr = store.NextTitle(ctx, session.GetProfile(), title)
		}
		if nextErr != nil || next == title {
			log.Debug().Str("session", r.sessionID()).Err(err).Msg("Failed to set auto-generated title")
			return
		}
		if stored, err = a.retitle(ctx, store, r, next, source); err != nil {
			log.Debug().Str("session", r.sessionID()).Err(err).Msg("Failed to set auto-generated title")
			return
		}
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
