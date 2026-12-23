package slash

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	browserserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/browser/server"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	browserv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage lists the /browser verbs.
const usage = "[@profile] [status | connect [<address>] | disconnect | close-profile [<browser>] | services | <service>]"

// guide describes every /browser verb.
const guide = "**/browser** says where the agent's browser runs, and connects the agent to a browser of your own.\n\n" +
	"- bare or `status`: whether the agent uses a browser of yours, and where its browser runs otherwise\n" +
	"- `connect [<address>]`: attach the agent to the debuggable browser at the address, the local debugging port when you name none, " +
	"starting it when it is not running\n" +
	"- `disconnect`: detach the agent from your browser\n" +
	"- `close-profile [<browser>]`: close your own browser on the server's computer, your default one when you name none, so the agent " +
	"can copy its sign-ins\n" +
	"- `services`: every place the agent's browser can run and how each stands\n" +
	"- `<service>`: one of those places\n\n" +
	"connect and close-profile run only from a client on the server's computer. Start with @profile to act on another profile."

type commands struct {
	verbs *browserserver.Verbs
}

// Register adds /browser to registry. verbs are what BrowserService does, which /browser does too.
func Register(registry *slash.Registry, verbs *browserserver.Verbs) {
	c := commands{verbs: verbs}
	registry.Register(slash.Commands{{Name: "browser", Usage: usage, Help: "Connect the agent to your own browser", LocalOnly: true,
		Sessionless: true, ReadOnly: true, UiAction: slash.OpenView("browser"), Run: c.run}})
}

// run answers /browser: where the agent's browser stands when bare, or what its verb says.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	cfg, rest := call.Config, strings.TrimSpace(call.Argument)
	if named, after := profile.Split(rest); named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, rest = reached, strings.TrimSpace(after)
	}
	words, err := strs.Chat(rest)
	if err != nil {
		return slash.Answered("", slash.Wrong("browser", usage, err.Error()))
	}
	var args []string
	for _, word := range words {
		args = append(args, word.Text)
	}
	verb := ""
	if len(args) > 0 {
		verb = strings.ToLower(args[0])
	}
	if slash.Helping(verb) {
		return guide, nil
	}
	return slash.Answered(c.verb(ctx, cfg, call, verb, args))
}

// verb does what verb says with the words given after it.
func (c commands) verb(ctx context.Context, cfg *config.Config, call *slash.Call, verb string, args []string) (string, error) {
	none := func() error {
		if len(args) > 1 {
			return slash.Wrong("browser", usage, "/browser "+verb+" takes nothing after it.")
		}
		return nil
	}
	switch verb {
	case "", "status":
		if err := none(); err != nil {
			return "", err
		}
		return c.status(ctx, cfg), nil
	case "connect":
		if len(args) > 2 {
			return "", slash.Wrong("browser", usage, "Name one browser address, or none for the local debugging port.")
		}
		// Connecting hands the agent a browser with every site its user is signed in to, which BrowserService.Connect holds to CanLower.
		if err := server.Demand(ctx, server.CanLower, "/browser connect"); err != nil {
			return "", err
		}
		address := ""
		if len(args) == 2 {
			address = args[1]
		}
		var steps []string
		connected, err := c.verbs.Connect(ctx, cfg, address, func(message, level string) {
			if message = strings.TrimSpace(message); message != "" {
				if level == "error" {
					message = "✗ " + message
				}
				steps = append(steps, message)
			}
		})
		if err != nil {
			return "", err
		}
		return strings.Join(append(steps, connected.GetNote()), "\n"), nil
	case "disconnect":
		if err := none(); err != nil {
			return "", err
		}
		left, err := c.verbs.Disconnect(ctx, cfg)
		if err != nil {
			return "", err
		}
		return left.GetNote(), nil
	case "close-profile":
		if len(args) > 2 {
			return "", slash.Wrong("browser", usage, "Name one browser to close, or none for your default browser.")
		}
		named := ""
		if len(args) == 2 {
			named = args[1]
		}
		closed, err := c.verbs.CloseProfile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		return strs.Full(closed.GetMessage()), nil
	case "services":
		if err := none(); err != nil {
			return "", err
		}
		return listed(c.verbs.Services(ctx, cfg)), nil
	}
	if len(args) > 1 {
		return "", slash.Wrong("browser", usage, "/browser has no verb "+strs.Typed(verb)+". Run /browser help for every verb.")
	}
	return c.one(ctx, cfg, call, verb)
}

// status says whether the agent uses a browser of the user's, and where its browser runs otherwise.
func (c commands) status(ctx context.Context, cfg *config.Config) string {
	st := c.verbs.Status(cfg)
	var lines []string
	switch {
	case st.GetConnected() && st.GetVariable() != "":
		lines = append(lines, "The agent browses in your browser at "+st.GetUrl()+", set by "+st.GetVariable()+".")
	case st.GetConnected():
		lines = append(lines, "The agent browses in your browser at "+st.GetUrl()+". /browser disconnect detaches it.")
	default:
		lines = append(lines, "The agent uses no browser of yours. /browser connect attaches it to one.")
	}
	services := c.verbs.Services(ctx, cfg)
	for _, s := range services.GetServices() {
		if s.GetChosen() {
			lines = append(lines, "Its own browser runs on "+strs.Filled(s.GetTitle(), s.GetName())+": "+s.GetState()+".")
		}
	}
	return strings.Join(append(lines, "/browser services lists every place it can run."), "\n")
}

// listed lists every place the agent's browser can run, grouped as the server groups them, with how each stands.
func listed(services *browserv1.ServicesResponse) string {
	var lines []string
	group := ""
	for _, s := range services.GetServices() {
		if s.GetGroup() != group {
			group = s.GetGroup()
			lines = append(lines, "**"+strs.Capital(group)+"**")
		}
		line := "- " + strs.Filled(s.GetTitle(), s.GetName()) + " (" + s.GetName() + "): " + s.GetState()
		if s.GetChosen() {
			line += ", in use"
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return "No place for the agent's browser is known."
	}
	return strings.Join(lines, "\n")
}

// one describes the place called name where the agent's browser can run, and asks the caller's client for its view of that place.
func (c commands) one(ctx context.Context, cfg *config.Config, call *slash.Call, name string) (string, error) {
	for _, s := range c.verbs.Services(ctx, cfg).GetServices() {
		if !strings.EqualFold(s.GetName(), name) {
			continue
		}
		call.Open(slash.OpenView("browser").WithArgument(s.GetName()))
		lines := []string{"**" + strs.Filled(s.GetTitle(), s.GetName()) + "** (" + s.GetName() + "): " + s.GetState()}
		if about := strings.TrimSpace(s.GetAbout()); about != "" {
			lines = append(lines, strs.Full(about))
		}
		if s.GetChosen() {
			lines = append(lines, "The agent's browser runs here.")
		}
		if cost := strings.TrimSpace(s.GetCost()); cost != "" {
			lines = append(lines, cost)
		}
		if watch := s.GetWatch(); watch != "" {
			lines = append(lines, "Watch it at "+watch+".")
		}
		if section := s.GetSection(); section != "" {
			lines = append(lines, "Its settings are under "+section+".")
		}
		return strings.Join(lines, "\n"), nil
	}
	return "", slash.Wrong("browser", usage, "/browser has no verb or place "+strs.Typed(name)+". /browser services lists the places.")
}
