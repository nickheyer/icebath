package slash

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	camofoxconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/camofox/config"
	camofoxtools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/camofox/tools"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage lists the /camofox verbs.
const usage = "[@profile] [status | setup [<address>]]"

// guide describes every /camofox verb.
const guide = "**/camofox** sets up the Camofox browser server the agent's Camofox tools browse with. icebath does not install or start " +
	"Camofox.\n\n" +
	"- bare or `status`: the server's address, whether it answers, and where to watch its browser\n" +
	"- `setup [<address>]`: save the server's address, " + camofoxconfig.DefaultURL + " when you name none\n\n" +
	"The API key stays as it is: set it in " + camofoxconfig.APIKey + " from your icebath client. Start with @profile to act on another " +
	"profile."

type commands struct {
	camofox *camofoxtools.Camofox
}

// Register adds /camofox to registry. camofox is what CamofoxService runs, which /camofox runs too.
func Register(registry *slash.Registry, camofox *camofoxtools.Camofox) {
	c := commands{camofox: camofox}
	registry.Register(slash.Commands{{Name: "camofox", Usage: usage, Help: "Set up the Camofox browser server the agent browses with",
		LocalOnly: true, Sessionless: true, ReadOnly: true, Run: c.run}})
}

// run answers /camofox: the server's state when bare, or what its verb says.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	cfg, rest := call.Config, strings.TrimSpace(call.Argument)
	if named, after := profile.Split(rest); named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, rest = reached, strings.TrimSpace(after)
	}
	args := strings.Fields(rest)
	verb := ""
	if len(args) > 0 {
		verb = strings.ToLower(args[0])
	}
	switch {
	case slash.Helping(verb):
		return guide, nil
	case (verb == "" || verb == "status") && len(args) <= 1:
		return c.status(ctx, cfg), nil
	case verb == "setup" && len(args) <= 2:
		// Setting Camofox up chooses where the agent's browsing goes and what key goes there, which CamofoxService.Setup holds to
		// CanLower.
		if err := server.Demand(ctx, server.CanLower, "/camofox setup"); err != nil {
			return "", err
		}
		address := ""
		if len(args) == 2 {
			address = args[1]
		}
		if err := c.camofox.Setup(cfg, address, ""); err != nil {
			return "", err
		}
		return "Saved the Camofox server address. The agent can use the Camofox tools from its next reply.\n" + c.status(ctx, cfg), nil
	}
	return slash.Answered("", slash.Wrong("camofox", usage, "Run /camofox help for every verb."))
}

// status says where the Camofox server is, whether it answers, and where its browser can be watched.
func (c commands) status(ctx context.Context, cfg *config.Config) string {
	st := c.camofox.Status(ctx, cfg)
	if st.URL == "" {
		return "No Camofox server is set up. /camofox setup <address> sets one up."
	}
	lines := []string{"The Camofox server is at " + st.URL + "."}
	if st.Reachable {
		lines = append(lines, "It answers.")
	} else {
		lines = append(lines, "It does not answer. Check that Camofox runs there.")
	}
	if st.Identity != "" {
		lines = append(lines, "Sessions use Camofox users by "+st.Identity+".")
	}
	if st.VNC != "" {
		lines = append(lines, "Watch its browser at "+st.VNC+".")
	}
	return strs.Line(strings.Join(lines, " "))
}
