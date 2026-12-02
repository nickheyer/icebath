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

	"github.com/nickheyer/icebath/v2/internal/config"
	webhooksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Address services post to the route of the name of the profile at, and why a service outside this computer can't reach it, a sentence,
// empty when it can: the listener is off, or its public address is not set or does not start with https://
func (s *Service) Address(cfg *config.Config, name string) (string, string) {
	public := strings.TrimRight(strings.TrimSpace(s.config.GetString(webhooksconfig.Public)), "/")
	switch {
	case !s.config.GetBool(webhooksconfig.Enabled):
		return "http://" + reachable(s.wanted()) + path(cfg.Profile(), name), "The webhook listener is off, so no service can post events to " +
			"icebath. Turn it on under Webhooks in /settings."
	case public == "":
		return "http://" + reachable(s.wanted()) + path(cfg.Profile(), name), "Services outside this computer can't reach the webhook " +
			"listener. Set its public address under Webhooks in /settings to an address that starts with https://, such as the address of a " +
			"tunnel to this computer."
	case !strings.HasPrefix(strings.ToLower(public), "https://"):
		return public + path(cfg.Profile(), name), "The public address of the webhook listener does not start with https://, which a " +
			"service that posts events needs. Set an https address under Webhooks in /settings."
	}
	return public + path(cfg.Profile(), name), ""
}

// Route as the features that keep routes see a webhook
func routeOf(hook *Hook) runner.Route {
	return runner.Route{Name: hook.Name, Owner: hook.Owner, Description: hook.Description, Secret: hook.Secret, Deliver: hook.Deliver,
		Disabled: hook.Disabled, Created: hook.Created}
}

// Makes the route a feature keeps or changes it, its secret kept when given none, its places checked as the profile's
func (s *Service) Keep(ctx context.Context, cfg *config.Config, route runner.Route) error {
	name := normalName(route.Name)
	switch {
	case !namePattern.MatchString(name):
		return fmt.Errorf("%q can't be a webhook's name.", route.Name)
	case route.Owner == "":
		return errors.New("A route a feature keeps names the feature.")
	}
	for _, address := range runner.Split(route.Deliver) {
		if err := s.host.Check(cfg, address); err != nil {
			return err
		}
	}
	return storeOf(cfg).Change(ctx, func(hooks map[string]*Hook) error {
		old := hooks[name]
		if old != nil && old.Owner != route.Owner {
			return fmt.Errorf("There is a webhook named %s already that %s does not keep.", name, route.Owner)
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
			return errors.New("A route a feature keeps needs the secret its service signs with.")
		}
		hooks[name] = hook
		return nil
	})
}

// Takes the route of the name out, its waiting runs cancelled and its list of events forgotten; false when there was none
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
	s.host.CancelOf(cfg.Profile(), Source, name, "The subscription the webhook took events for ended.")
	return true, journalOf(cfg).forget(ctx, name)
}

// Routes of the profile the owner keeps, by name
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

// What the feature that keeps the webhook makes of a post to it: false when it is an occurrence to run, with the taker's text; else the
// answer the service gets, the route taken out first when the service ended it, its places told why
func (s *Service) owned(ctx context.Context, cfg *config.Config, hook *Hook, payload any, journal journal, id string) (runner.Taken, int,
	map[string]any, bool) {
	taker, ok := s.host.Taker(hook.Owner)
	if !ok {
		reason := "Nothing here takes the events of " + hook.Name + " now."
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
			log.Warn().Str("webhook", hook.Name).Err(err).Msg("A webhook whose service ended what it posted could not be removed")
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

// Starts the run of an occurrence the feature that keeps the webhook made the text of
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

// Delivers the words to the places of the webhook, through a run so a place that failed is tried again; nothing for a webhook with nowhere
// to deliver to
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
		log.Warn().Str("webhook", hook.Name).Err(err).Msg("A notice of a webhook could not be delivered")
	}
}
