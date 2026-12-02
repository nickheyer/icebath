package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The model new chats of the profile answer with, routed as a reply routes it, or why no reply can reach it
func (a *Agent) MainRoute(cfg *config.Config) (provider.Route, error) {
	_, route, err := a.routeModel(cfg, "", cfg.GetString(agentconfig.Provider), cfg.GetString(agentconfig.Model))
	return route, err
}

// One entry of the fallback chain of a profile as the chain reads it: its route, or why the chain leaves it out
type Fallback struct {
	// The entry as the settings hold it, provider:model
	Entry string
	Route provider.Route
	Err   error
}

// Every entry of the fallback chain of the profile in its order, each routed as the chain routes it or with why the chain leaves it out
func (a *Agent) Fallbacks(cfg *config.Config) []Fallback {
	var out []Fallback
	for _, entry := range cfg.GetStringSlice(agentconfig.Fallbacks) {
		item := Fallback{Entry: strings.TrimSpace(entry)}
		name, model, ok := strings.Cut(item.Entry, ":")
		name, model = strings.TrimSpace(name), strings.TrimSpace(model)
		if !ok || name == "" || model == "" {
			item.Err = errors.New("It is not written as provider:model.")
			out = append(out, item)
			continue
		}
		instance, found := a.provider(cfg, name)
		if !found {
			item.Err = fmt.Errorf("The profile has no provider named %s.", name)
			out = append(out, item)
			continue
		}
		item.Route, item.Err = a.credentials.Route(instance, model)
		out = append(out, item)
	}
	return out
}

// The stream of a probe ends at the first words of the reply
var errAnswered = errors.New("the model answered")

// Asks the model of the route for one word and waits for the first words of its reply, as a check that it answers: how long they took to
// come, or why they did not
func (a *Agent) Ping(ctx context.Context, cfg *config.Config, route provider.Route) (time.Duration, error) {
	client, err := a.transports.Client(route)
	if err != nil {
		return 0, err
	}
	began := time.Now()
	request := &provider.Request{Model: route.Model, MaxTokens: 64, Config: cfg, Source: "doctor",
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Reply with the one word ok."}}}
	_, err = client.Stream(ctx, request, func(event provider.StreamEvent) error {
		if event.Delivers() {
			return errAnswered
		}
		return nil
	})
	if err == nil || errors.Is(err, errAnswered) {
		return time.Since(began), nil
	}
	return 0, err
}
