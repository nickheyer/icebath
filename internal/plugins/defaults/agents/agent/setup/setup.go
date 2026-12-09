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

// Registers the agent's setup steps: the model new sessions think with, which icebath needs and tries with one word before it counts as
// working, and the agent's own defaults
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

// Whether new sessions reach a model with the current settings and saved keys, judged only by what is saved. When none do, the
// credentials on this computer that a provider can use: keys in the environment, sign-ins from other programs, and the models that local
// servers run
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
		found.Said += " Found here: " + strs.And(found.Offers) + "."
	}
	return found
}

// offers lists the credentials on this computer that providers can use without asking the user: environment keys and other programs'
// sign-ins first. Local servers that do not need a key are listed only when no key or sign-in is found.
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

// Asks the model new sessions use for one word once the user asks: how long the reply took, what the try cost, and any warnings that
// the model pick guards give, so the first run says it works only after it answered and the user knows what it costs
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

// Blank returns the blank slate's step limit, which is Max steps' default.
func (s steps) Blank(cfg *config.Config) []setup.Blank {
	_, setting, _ := cfg.Setting(agentconfig.MaxTurns)
	return []setup.Blank{{Key: agentconfig.MaxTurns, To: agentconfig.Steps, Title: setting.Title, Said: setting.Say(agentconfig.Steps)}}
}

// Which tool calls get a line in the session, by the value of Tool lines
var progressWords = map[string]string{display.ProgressOff: "no tool call gets a line",
	display.ProgressNew: "a tool gets a line as it changes", display.ProgressAll: "every tool call gets a line",
	display.ProgressVerbose: "every tool call gets a line with its input"}

// defaults reports which tool calls get a line.
func (s steps) defaults(_ context.Context, cfg *config.Config) firstrun.Found {
	if words, ok := progressWords[cfg.GetString(agentconfig.ToolProgress)]; ok {
		return firstrun.Found{Done: true, Said: strs.Capital(words) + "."}
	}
	return firstrun.Found{Done: true}
}
