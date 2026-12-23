package server

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providertarget "github.com/lotekrelay/icebath/v2/internal/provider/target"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// MainRoute resolves the profile's default model route.
func (a *Agent) MainRoute(cfg *config.Config) (provider.Route, error) {
	_, route, err := a.routeModel(cfg, "", cfg.GetString(agentconfig.Provider), cfg.GetString(agentconfig.Model))
	return route, err
}

// Fallback represents a single entry in the profile's fallback chain.
type Fallback struct {
	// Entry in "<provider id>:<model>" format.
	Entry string
	Route provider.Route
	Err   error
}

// Fallbacks resolves every entry in the profile's fallback chain, preserving order and errors.
func (a *Agent) Fallbacks(cfg *config.Config) []Fallback {
	var out []Fallback
	resolver := a.resolver()
	for _, entry := range cfg.GetStringSlice(agentconfig.Fallbacks) {
		item := Fallback{Entry: strings.TrimSpace(entry)}
		id, model := resolver.Split(cfg, item.Entry)
		switch {
		case id == "" && strings.Contains(item.Entry, ":"):
			item.Err = errors.New("Provider is not in the profile. Write it as <provider id>:<model>.")
		case id == "" || model == "":
			item.Err = errors.New("Entry must be written as <provider id>:<model>.")
		default:
			_, item.Route, item.Err = resolver.At(cfg, providertarget.Target{Provider: id, Model: model}, resolver.Request(a.ctx))
		}
		out = append(out, item)
	}
	return out
}

// errAnswered stops the Ping stream once the first response token arrives.
var errAnswered = errors.New("the model answered")

// Ping sends a single-word probe to route and measures time to first response.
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
