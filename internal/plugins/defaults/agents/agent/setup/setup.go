package setup

import (
	"context"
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
			About: "Choose a model and provider account for new sessions. Use an API key on this computer, " +
				"an existing sign-in from another program, or a local model."},
			Look: s.model, Prove: s.prove},
		{Step: firstrun.Step{ID: "agent", Title: "Agent", Order: 40, Area: agentconfig.Key,
			About: "Step limits, tool call display and other agent settings."},
			Look: s.defaults},
	}
}

// Reports whether new sessions have a usable model and saved credentials, or suggests detected local keys, external sign-ins, and local servers.
func (s steps) model(_ context.Context, cfg *config.Config) firstrun.Found {
	instance, route, err := s.agent.NewChats(cfg)
	if err == nil && route.Model != "" {
		return firstrun.Found{Done: true, Said: "New sessions use " + route.Model + " through " + instance.Label() + "."}
	}
	found := firstrun.Found{Offers: s.offers(cfg)}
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

// Lists detected credentials available without prompting: env keys and external sign-ins first, or local servers if none are found.
func (s steps) offers(cfg *config.Config) []string {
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

// Sends a one-word probe to the configured model, reporting latency, token cost, pricing, and model guard warnings.
func (s steps) prove(ctx context.Context, cfg *config.Config) (setup.Proof, error) {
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

// Reports the current ToolProgress display setting.
func (s steps) defaults(_ context.Context, cfg *config.Config) firstrun.Found {
	if words, ok := progressWords(cfg.GetString(agentconfig.ToolProgress)); ok {
		return firstrun.Found{Done: true, Said: strs.Capital(words) + "."}
	}
	return firstrun.Found{Done: true}
}
