package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webhooksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Address returns the URL for the named webhook and a warning if the listener is unreachable externally.
func (s *Service) Address(cfg *config.Config, name string) (string, string) {
	public := strings.TrimRight(strings.TrimSpace(s.config.GetString(webhooksconfig.Public)), "/")
	switch {
	case !s.config.GetBool(webhooksconfig.Enabled):
		return "http://" + reachable(s.wanted()) + path(cfg.Profile(), name), "The webhook listener is disabled, so external services cannot " +
			"post events. Enable it under Webhooks in /settings."
	case public == "":
		return "http://" + reachable(s.wanted()) + path(cfg.Profile(), name), "External services cannot reach the local webhook listener. " +
			"Set its public address under Webhooks in /settings to an https:// URL, such as a tunnel address."
	case !strings.HasPrefix(strings.ToLower(public), "https://"):
		return public + path(cfg.Profile(), name), "The webhook listener's public address must start with https://. Update it under " +
			"Webhooks in /settings."
	}
	return public + path(cfg.Profile(), name), ""
}

// routeOf converts a Hook into a runner.Route.
func routeOf(hook *Hook) runner.Route {
	return runner.Route{Name: hook.Name, Owner: hook.Owner, Description: hook.Description, Secret: hook.Secret, Deliver: hook.Deliver,
		Disabled: hook.Disabled, Created: hook.Created}
}

// Keep creates or updates a plugin-owned route, preserving an existing secret when route.Secret is empty.
func (s *Service) Keep(ctx context.Context, cfg *config.Config, route runner.Route) error {
	name := normalName(route.Name)
	switch {
	case !namePattern().MatchString(name):
		return fmt.Errorf("Invalid webhook name %q.", route.Name)
	case route.Owner == "":
		return errors.New("Plugin-owned routes require an owner name.")
	}
	for _, address := range runner.Split(route.Deliver) {
		if err := s.host.Check(cfg, address); err != nil {
			return err
		}
	}
	err := storeOf(cfg).Change(ctx, func(hooks map[string]*Hook) error {
		old := hooks[name]
		if old != nil && old.Owner != route.Owner {
			return fmt.Errorf("Webhook %s already exists and is not owned by %s.", name, route.Owner)
		}
		hook := &Hook{Name: name, Owner: route.Owner, Description: route.Description, Secret: route.Secret, Deliver: route.Deliver,
			Disabled: route.Disabled, Created: route.Created}
		if old != nil {
			hook.Secret, hook.Created = cmp.Or(hook.Secret, old.Secret), old.Created
		}
		if hook.Created.IsZero() {
			hook.Created = time.Now().UTC()
		}
		if strings.TrimSpace(hook.Secret) == "" {
			return errors.New("Plugin-owned routes require a signing secret.")
		}
		hooks[name] = hook
		return nil
	})
	if err == nil {
		s.raise(cfg.Profile())
	}
	return err
}

// Drop deletes a route, cancels its pending runs, and clears its journal entries. It returns false if the route is not found.
func (s *Service) Drop(ctx context.Context, cfg *config.Config, name string) (bool, error) {
	name = normalName(name)
	dropped := false
	err := storeOf(cfg).Change(ctx, func(hooks map[string]*Hook) error {
		_, dropped = hooks[name]
		delete(hooks, name)
		return nil
	})
	if err != nil || !dropped {
		return false, err
	}
	s.raise(cfg.Profile())
	s.dropHook(cfg.Profile(), name, "The webhook subscription ended before coalesced events ran.")
	s.host.CancelOf(cfg.Profile(), Source, name, "The webhook subscription ended.")
	return true, s.journal(cfg).forget(ctx, name)
}

// Kept returns all routes for the profile owned by owner, sorted by name.
func (s *Service) Kept(cfg *config.Config, owner string) ([]runner.Route, error) {
	hooks, err := storeOf(cfg).Load()
	if err != nil {
		return nil, err
	}
	var out []runner.Route
	for _, hook := range sorted(hooks) {
		if hook.Owner == owner {
			out = append(out, routeOf(hook))
		}
	}
	return out, nil
}

// owned delegates a post on a plugin-owned route to its owner, deleting the route if the subscription ended.
func (s *Service) owned(ctx context.Context, cfg *config.Config, hook *Hook, payload any, journal journal, id string) (runner.Taken, int,
	map[string]any, bool) {
	taker, ok := s.host.Taker(hook.Owner)
	if !ok {
		reason := "Events for " + hook.Name + " are not currently accepted."
		journal.add(ctx, Received{ID: id, Hook: hook.Name, Event: "unknown", At: time.Now(), Status: statusFailed, Reason: reason,
			Code: http.StatusServiceUnavailable})
		return runner.Taken{}, http.StatusServiceUnavailable, map[string]any{"status": statusFailed, "reason": reason}, true
	}
	taken := taker.Take(ctx, cfg, routeOf(hook), payload)
	if taken.Ended {
		if taken.Tell != "" {
			s.tell(ctx, cfg, hook, taken.Tell)
		}
		if _, err := s.Drop(context.WithoutCancel(ctx), cfg, hook.Name); err != nil {
			log.Warn().Str("webhook", hook.Name).Err(err).Msg("Failed to remove ended plugin-owned webhook")
		}
	}
	if taken.Code == 0 && !taken.Ended {
		return taken, 0, nil, false
	}
	code := cmp.Or(taken.Code, http.StatusOK)
	journal.add(ctx, Received{ID: id, Hook: hook.Name, Event: "control", At: time.Now(), Status: statusReceived, Code: code,
		Reason: strs.Full(taken.Display)})
	return taken, code, taken.Answer, true
}

// takeOwned dispatches an agent run for an event formatted by a plugin-owned route.
func (s *Service) takeOwned(cfg *config.Config, hook *Hook, taken runner.Taken, event, id, entry string) answered {
	arrived := &arrival{profile: cfg.Profile(), cfg: cfg, hook: hook, event: event, id: id, entry: entry, prompt: taken.Text, deliver: hook.Deliver}
	request := s.request(arrived, taken.Text)
	if taken.Display != "" {
		request.Display = taken.Display
	}
	run, err := s.host.Dispatch(s.host.Context(), request, nil)
	if err != nil {
		return answered{code: http.StatusServiceUnavailable, status: statusFailed, reason: strs.Full(err.Error())}
	}
	return answered{code: http.StatusAccepted, status: statusAccepted, run: run.ID}
}

// tell delivers a notice message to the webhook's delivery targets.
func (s *Service) tell(ctx context.Context, cfg *config.Config, hook *Hook, words string) {
	if hook.Deliver == "" || hook.Deliver == runner.Local {
		return
	}
	request := s.request(&arrival{profile: cfg.Profile(), cfg: cfg, hook: hook, event: "notice", deliver: hook.Deliver}, words)
	request.Display = strs.Line(words)
	request.Prepare = func(context.Context, *runner.Run) (string, *runner.Reply, error) {
		return "", &runner.Reply{Text: words}, nil
	}
	if _, err := s.host.Run(context.WithoutCancel(ctx), request); err != nil {
		log.Warn().Str("webhook", hook.Name).Err(err).Msg("Failed to deliver webhook notice")
	}
}
