package server

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providertarget "github.com/nickheyer/icebath/v2/internal/provider/target"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The model new sessions of the profile answer with, routed as a reply routes it, or why no reply can reach it
func (a *Agent) MainRoute(cfg *config.Config) (provider.Route, error) {
	_, route, err := a.routeModel(cfg, "", cfg.GetString(agentconfig.Provider), cfg.GetString(agentconfig.Model))
	return route, err
}

// One entry of the fallback chain of a profile as the chain reads it: its route, or why the chain leaves it out
type Fallback struct {
	// The entry as the settings hold it, "<provider id>:<model>"
	Entry string
	Route provider.Route
	Err   error
}

// Every entry of the fallback chain of the profile in its order, each routed as the chain routes it when the session moves to it, or with
// why the chain leaves it out
func (a *Agent) Fallbacks(cfg *config.Config) []Fallback {
	var out []Fallback
	resolver := a.resolver()
	for _, entry := range cfg.GetStringSlice(agentconfig.Fallbacks) {
		item := Fallback{Entry: strings.TrimSpace(entry)}
		id, model := resolver.Split(cfg, item.Entry)
		switch {
		case id == "" && strings.Contains(item.Entry, ":"):
			item.Err = errors.New("It names no provider of the profile. Write it as <provider id>:<model>.")
		case id == "" || model == "":
			item.Err = errors.New("It is not written as <provider id>:<model>.")
		default:
			_, item.Route, item.Err = resolver.At(cfg, providertarget.Target{Provider: id, Model: model}, resolver.Request(a.ctx))
		}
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
