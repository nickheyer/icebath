package slash

import (
	"context"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	cuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	cuserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/server"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage lists the /computer verbs.
const usage = "[@profile] [status | drivers | health [<check>...] | permissions | grant]"

// guide describes every /computer verb.
const guide = "**/computer** says whether the agent can use the apps on the server's computer, and runs the driver's checks.\n\n" +
	"- bare: the selected driver, whether it is ready, and each of its health checks that did not pass\n" +
	"- `status`: the selected driver, where its program is, the version and runtime contract the program reports, its macOS " +
	"permissions, and whether its servers answer\n" +
	"- `drivers`: the drivers the profile can select in " + cuconfig.Backend + "\n" +
	"- `health [<check>...]`: what each of the driver's health checks found, only the named checks when you name any\n" +
	"- `permissions`: whether the driver has the macOS Accessibility and Screen Recording permissions\n" +
	"- `grant`: ask macOS for each permission the driver lacks, then approve the prompt macOS shows on the server's computer\n\n" +
	"Start with @profile to ask about another profile."

type commands struct {
	// verbs are the calls ComputerUseService answers, which /computer makes too.
	verbs *cuserver.Verbs
}

// Register adds /computer to registry, answering from verbs, the calls ComputerUseService answers. The grant verb needs the same ticket
// grant as ComputerUseService.Grant.
func Register(registry *slash.Registry, verbs *cuserver.Verbs) {
	c := commands{verbs: verbs}
	registry.Register(slash.Commands{{Name: "computer", Usage: usage, Help: "Let the agent use the apps on the server's computer",
		LocalOnly: true, Sessionless: true, ReadOnly: true, UiAction: slash.OpenView("computer"), Run: c.run,
		Who: []slash.Who{{Verbs: []string{"grant"}, Grant: server.CanLower,
			Because: "asks macOS to let the computer use driver see and operate every app"}}}})
}

// run answers /computer: the summary when bare, or what its verb says.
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
		return slash.Answered("", slash.Wrong("computer", usage, err.Error()))
	}
	verb := ""
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
	}
	if slash.Helping(verb) {
		return guide, nil
	}
	given, err := slash.Parse("computer", verb, usage, slash.Options{}, rest, words[min(1, len(words)):])
	if err != nil {
		return slash.Answered("", err)
	}
	if verb != "health" && len(given.Words) > 0 {
		return slash.Answered("", given.Wrong("/computer "+verb+" takes nothing after it."))
	}
	switch verb {
	case "":
		return c.summary(ctx, cfg)
	case "drivers":
		return drivered(c.verbs.Drivers(ctx, cfg)), nil
	case "status":
		st, err := c.verbs.Status(ctx, cfg)
		if err != nil {
			return "", unchecked(err)
		}
		return statused(st), nil
	case "health":
		report, err := c.verbs.Health(ctx, cfg, given.Words, nil)
		if err != nil {
			return "", unchecked(err)
		}
		return reported(report), nil
	case "permissions":
		permissions, err := c.verbs.Permissions(ctx, cfg)
		if err != nil {
			return "", unchecked(err)
		}
		return permitted(permissions), nil
	case "grant":
		permissions, err := c.verbs.Grant(ctx, cfg)
		if err != nil {
			return "", fmt.Errorf("Could not ask macOS for the permissions. %s", strs.Full(err.Error()))
		}
		return granted(permissions), nil
	}
	return slash.Answered("", slash.Wrong("computer", usage, "/computer has no verb "+strs.Typed(verb)+". Run /computer help for "+
		"every verb."))
}

// summary says whether computer use works with the driver the profile selected: which driver it is and whether it is ready, and for
// a driver with health checks that the profile's sessions use, the overall verdict and each check that did not pass.
func (c commands) summary(ctx context.Context, cfg *config.Config) (string, error) {
	st, err := c.verbs.Status(ctx, cfg)
	if err != nil {
		return "", unchecked(err)
	}
	said := headline(st)
	// The program on the server's computer is not the one a sandboxed desktop's sessions use, so its checks say nothing about them.
	if st.GetProblem() != "" || !st.GetSupported() || st.GetSandboxed() || !st.GetInstalled() || !st.GetDoctor() {
		return said, nil
	}
	report, err := c.verbs.Health(ctx, cfg, nil, nil)
	if err != nil {
		return "", unchecked(err)
	}
	lines := append([]string{said}, failing(report)...)
	lines = append(lines, "", "/computer health lists every check, and /computer status the program and its servers.")
	return strings.Join(lines, "\n"), nil
}

// unchecked wraps err in the sentence that says computer use could not be checked.
func unchecked(err error) error {
	return fmt.Errorf("Computer use could not be checked. %s", strs.Full(err.Error()))
}
