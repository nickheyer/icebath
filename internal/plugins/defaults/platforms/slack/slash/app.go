package slash

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	slackgateway "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack/gateway"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// appUsage is the argument hint of /slackapp.
const appUsage = "[assistant|agent|none] [save]"

// appCommand is /slackapp, which builds the complete Slack app manifest.
func (c commands) appCommand() slash.Command {
	return slash.Command{
		Name:  "slackapp",
		Usage: appUsage,
		Help:  "Build the complete Slack app manifest to create or update your Slack app, and save it with save",
		Run:   c.app,
		Values: func(context.Context, slash.Ask) []slash.Value {
			return []slash.Value{{Text: "assistant"}, {Text: "agent"}, {Text: "none"}, {Text: "save"}}
		},
	}
}

// app prints the complete Slack app manifest for the session's profile in the chosen messaging experience, saving it as
// slack-manifest.json in the profile folder when "save" is given.
func (c commands) app(ctx context.Context, call *slash.Call) (string, error) {
	if call.Config == nil {
		return "", errors.New("Could not read the profile settings, so no manifest was built.")
	}
	ask := slackgateway.AppAsk{Experience: slackgateway.Assistant}
	save := false
	for _, word := range strings.Fields(strings.ToLower(call.Argument)) {
		switch word {
		case string(slackgateway.Assistant), string(slackgateway.Agent), string(slackgateway.Plain):
			ask.Experience = slackgateway.Experience(word)
		case "save":
			save = true
		default:
			return "", fmt.Errorf("%q is not an option of %s. Use %s.", word, c.typed(ctx, call, "slackapp"), appUsage)
		}
	}
	manifest, err := slackgateway.AppFor(ctx, call.Config, c.apps, ask)
	if err != nil {
		return "", err
	}
	written, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", errors.New("Could not write the Slack manifest. Try again.")
	}
	written = append(written, '\n')
	path := ""
	if save {
		// Saving writes a file in the profile folder on this computer, which a chat app user may not do.
		if !access.Local(call.Platform) || call.Commands != nil {
			return "", fmt.Errorf("Only a person at an icebath client can save the Slack manifest. Run %s without save to see it.",
				c.typed(ctx, call, "slackapp"))
		}
		if !call.Config.Exists(call.Config.Profile()) {
			return "", errors.New("The profile folder is gone, so the manifest was not saved.")
		}
		path = slackgateway.AppPath(call.Config)
		if err := fsx.Write(path, written, 0o600); err != nil {
			return "", errors.New("Could not save the Slack manifest. " + strs.Full(err.Error()))
		}
	}
	var out strings.Builder
	if path != "" {
		out.WriteString("Saved the Slack app manifest to " + path + ".\n\n")
	} else {
		out.WriteString("```json\n" + string(written) + "```\n\n")
	}
	for i, step := range slackgateway.AppSteps(path) {
		fmt.Fprintf(&out, "%d. %s\n", i+1, step)
	}
	if len(manifest.Left) > 0 {
		out.WriteString("\nSlack allows 50 slash commands per app, so these stay reachable only as /icebath followed by the name: " +
			strings.Join(manifest.Left, ", ") + ".")
	}
	return strings.TrimSpace(out.String()), nil
}
