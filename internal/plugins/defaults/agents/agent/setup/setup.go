package setup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/pkg/display"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type steps struct {
	agent       *server.Agent
	providers   *provider.Registry
	credentials *credentials.Registry
	catalog     *models.Registry
}

// Register registers the model and agent default setup steps.
func Register(registry *setup.Registry, agent *server.Agent, providers *provider.Registry, creds *credentials.Registry,
	catalog *models.Registry) {
	registry.Register(steps{agent: agent, providers: providers, credentials: creds, catalog: catalog})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{
		{Step: firstrun.Step{ID: "model", Title: "Model", Order: 20, Needed: true, Setting: agentconfig.Model,
			About: "Choose a model and provider account for new sessions. Use an API key, a connected account, or a local model server."},
			Look: s.model, Prove: s.prove, Basis: s.basis},
		{Step: firstrun.Step{ID: "agent", Title: "Agent", Order: 40, Area: agentconfig.Key,
			About: "Step limits, tool call display and other agent settings."},
			Look: s.defaults},
	}
}

// model reports whether new sessions have a usable model and saved credentials, or suggests available credential sources.
func (s steps) model(_ context.Context, cfg *config.Config, caller setup.Caller) firstrun.Found {
	instance, route, err := s.agent.NewChats(cfg)
	if err == nil && route.Model != "" {
		return firstrun.Found{Done: true, Said: "New sessions use " + route.Model + " through " + instance.Label() + "."}
	}
	found := firstrun.Found{Offers: s.offers(cfg, caller)}
	switch {
	case err != nil:
		found.Said = strs.Full(err.Error())
	default:
		found.Said = "No model is set for " + instance.Label() + "."
	}
	if len(found.Offers) > 0 {
		found.Said += " Detected: " + strs.And(found.Offers) + "."
	}
	return found
}

// offers lists detected credentials available without prompting. Remote callers see only profile-origin keys.
func (s steps) offers(cfg *config.Config, caller setup.Caller) []string {
	if !caller.Here {
		return s.profileKeyOffers(cfg)
	}
	var keyed, local []string
	for _, spec := range s.providers.Specs() {
		if spec.Hidden {
			continue
		}
		credential, ok := s.credentials.Detect(cfg, spec)
		if !ok {
			continue
		}
		switch credential.Origin {
		case credentials.Environment:
			keyed = append(keyed, spec.Label()+"'s key in "+credential.Source)
		case credentials.External:
			keyed = append(keyed, credential.Source+"'s sign-in for "+spec.Label())
		case credentials.Unneeded:
			local = append(local, spec.Label()+" on this computer")
		}
	}
	if len(keyed) > 0 {
		return keyed
	}
	return local
}

// profileKeyOffers lists usable provider keys defined in the profile's .env or secret store without inspecting host state.
func (s steps) profileKeyOffers(cfg *config.Config) []string {
	loaded := cfg.Loaded()
	var keyed []string
	for _, spec := range s.providers.Specs() {
		if spec.Hidden {
			continue
		}
		for _, variable := range spec.KeyEnvNames() {
			store := cfg.EnvOrigin(variable)
			_, inProfile := loaded[variable]
			if store == "" && !inProfile {
				continue
			}
			value, ok := cfg.LookupEnv(variable)
			if !ok || !credentials.Usable(strings.TrimSpace(value)) {
				continue
			}
			source := variable
			if store != "" {
				source += " (from " + store + ")"
			}
			keyed = append(keyed, spec.Label()+"'s key in "+source)
			break
		}
	}
	return keyed
}

// basis names what a passed model check verifies: the provider and its account, the model, where requests go and how, and an API key
// when that is the credential, so a check passed for one of them stops counting once any changes. A signed-in account's tokens renew
// on their own, so the account stands for them. The key enters only through a digest. It is empty when no model is set.
func (s steps) basis(_ context.Context, cfg *config.Config, _ setup.Caller) string {
	instance, route, err := s.agent.NewChats(cfg)
	if err != nil || route.Model == "" {
		return ""
	}
	h := sha256.New()
	for _, part := range []string{instance.ID, route.Provider, route.Spec, route.Model, route.BaseURL, route.Account, string(route.Mode),
		string(route.Auth), route.Region} {
		fmt.Fprintf(h, "%d:%s", len(part), part)
	}
	if route.Auth == provider.AuthAPIKey {
		fmt.Fprintf(h, "%d:%s", len(route.APIKey), route.APIKey)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// prove sends a one-word probe to the configured model, reporting latency, token cost, pricing, and model guard warnings.
func (s steps) prove(ctx context.Context, cfg *config.Config, _ setup.Caller) (setup.Proof, error) {
	tried, err := s.agent.TryNewChats(ctx, cfg)
	if err != nil {
		return setup.Proof{}, err
	}
	host := s.catalog.Host()
	said := []string{fmt.Sprintf("%s (%s) replied in %.1f s.", tried.Served, tried.Instance.Label(), tried.Took.Seconds())}
	if tried.Usage != nil {
		if cost := host.Cost(ctx, cfg, tried.Route, *tried.Usage); cost.USD != nil {
			said = append(said, "This request cost "+cost.Label+".")
		}
	}
	if price, ok := host.ShownPrice(cfg, tried.Route); ok && price.Input != "" && price.Output != "" {
		said = append(said, "Price per million tokens: $"+price.Input+" for input and $"+price.Output+" for output.")
	} else if !tried.Instance.Spec.Included {
		said = append(said, "Neither the provider nor models.dev lists a price for this model.")
	}
	guarded := host.Guards(ctx, cfg, models.Pick{Route: tried.Route})
	if len(guarded.Warnings) > 0 {
		said = append(said, guarded.Text())
	}
	return setup.Proof{Worked: len(guarded.Never()) == 0, Said: strings.Join(said, " ")}, nil
}

// Blank returns the default step limit for a fresh configuration.
func (s steps) Blank(cfg *config.Config) []setup.Blank {
	_, setting, _ := cfg.Setting(agentconfig.MaxTurns)
	return []setup.Blank{{Key: agentconfig.MaxTurns, To: 0, Title: setting.Title, Said: setting.Say(0)}}
}

// progressWords describes a ToolProgress display mode in plain words, and reports whether it knows the mode.
func progressWords(mode string) (string, bool) {
	switch mode {
	case display.ProgressOff:
		return "hide tool calls", true
	case display.ProgressNew:
		return "show changing tool calls", true
	case display.ProgressAll:
		return "show all tool calls", true
	case display.ProgressVerbose:
		return "show all tool calls with inputs", true
	}
	return "", false
}

// defaults reports the current ToolProgress display setting.
func (s steps) defaults(_ context.Context, cfg *config.Config, _ setup.Caller) firstrun.Found {
	if words, ok := progressWords(cfg.GetString(agentconfig.ToolProgress)); ok {
		return firstrun.Found{Done: true, Said: strs.Capital(words) + "."}
	}
	return firstrun.Found{Done: true}
}
