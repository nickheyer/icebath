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
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/toggle"
)

type steps struct {
	agent       *server.Agent
	providers   *provider.Registry
	credentials *credentials.Registry
	catalog     *models.Registry
}

// Registers the steps of the agent: the model new chats think with, which icebath needs, tried with one word before it is said to work,
// and the agent's own defaults
func Register(registry *setup.Registry, agent *server.Agent, providers *provider.Registry, creds *credentials.Registry,
	catalog *models.Registry) {
	registry.Register(steps{agent: agent, providers: providers, credentials: creds, catalog: catalog})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{
		{Step: firstrun.Step{ID: "model", Title: "Model", Order: 20, Needed: true, Setting: agentconfig.Model,
			About: "The model the agent thinks with in new chats, with the provider that runs it and your account there. A key found on " +
				"this computer, the sign-in of another program or a model run here can be taken."},
			Look: s.model, Prove: s.prove},
		{Step: firstrun.Step{ID: "agent", Title: "Agent", Order: 40, Area: agentconfig.Key,
			About: "How many steps a reply may take, what the chat shows of the tools the agent runs, and the rest of how it works."},
			Look: s.defaults},
	}
}

// Whether new chats reach a model as the settings and the keys kept stand, read from what is kept alone; with none, what this computer
// has that a provider can take: keys in the environment, sign-ins of other programs, and the models a server of this computer runs
func (s steps) model(_ context.Context, cfg *config.Config) firstrun.Found {
	instance, route, err := s.agent.NewChats(cfg)
	if err == nil && route.Model != "" {
		return firstrun.Found{Done: true, Said: "New chats use " + route.Model + " of " + instance.Label() + "."}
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

// What this computer has that a provider of each kind takes without being asked for anything: a key in the environment and the sign-in
// of another program first; a server of this computer that needs no key only when none of those is there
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
			keyed = append(keyed, "the sign-in of "+credential.Source+" for "+spec.Label())
		case credentials.Unneeded:
			local = append(local, spec.Label()+" on this computer")
		}
	}
	if len(keyed) > 0 {
		return keyed
	}
	return local
}

// Asks the model new chats use for one word once the person asked: how long it took and what the try cost, with what the guards of picks
// say of the model, so the first run says it works only once it answered and the person knows what it costs
func (s steps) prove(ctx context.Context, cfg *config.Config) (setup.Proof, error) {
	tried, err := s.agent.TryNewChats(ctx, cfg)
	if err != nil {
		return setup.Proof{}, err
	}
	host := s.catalog.Host()
	said := []string{fmt.Sprintf("%s of %s answered in %.1f s.", tried.Served, tried.Instance.Label(), tried.Took.Seconds())}
	if tried.Usage != nil {
		if cost := host.Cost(ctx, cfg, tried.Route, *tried.Usage); cost.USD != nil {
			said = append(said, "The try cost "+cost.Label+".")
		}
	}
	if price, ok := host.ShownPrice(cfg, tried.Route, nil); ok && (price.Input != "" || price.Output != "") {
		said = append(said, "The model costs $"+price.Input+" a million tokens read and $"+price.Output+" a million written.")
	}
	guarded := host.Guards(ctx, cfg, models.Pick{Route: tried.Route})
	if len(guarded.Warnings) > 0 {
		said = append(said, guarded.Text())
	}
	return setup.Proof{Worked: len(guarded.Never()) == 0, Said: strings.Join(said, " ")}, nil
}

// Steps a reply may take on a blank slate, alpha's
const blankTurns = 90

// What the blank slate does of the agent: a reply takes at most alpha's 90 steps
func (s steps) Blank(*config.Config) []setup.Blank {
	return []setup.Blank{{Key: agentconfig.MaxTurns, To: blankTurns, Title: "Steps a reply may take", Said: "at most 90"}}
}

// Which tool calls get a line in the chat, by the value of Tool lines
var progressWords = map[string]string{toggle.ProgressOff: "no tool call gets a line", toggle.ProgressNew: "a tool gets a line as it changes",
	toggle.ProgressAll: "every tool call gets a line", toggle.ProgressVerbose: "every tool call gets a line with what it was given"}

// The agent's defaults as they stand, which are fine as they come: how many steps a reply may take and which tool calls get a line
func (s steps) defaults(_ context.Context, cfg *config.Config) firstrun.Found {
	said := "A reply takes up to " + strs.Number(float64(cfg.GetInt(agentconfig.MaxTurns))) + " steps"
	if words, ok := progressWords[cfg.GetString(agentconfig.ToolProgress)]; ok {
		said += ", and " + words
	}
	return firstrun.Found{Done: true, Said: said + "."}
}
