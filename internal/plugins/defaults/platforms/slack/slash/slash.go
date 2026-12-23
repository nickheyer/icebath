package slash

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	slackconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack/config"
	slackgateway "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack/gateway"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

type commands struct {
	apps *gateway.Registry
}

// Register registers /slackmanifest, which lists the commands the gateway in apps offers on Slack.
func Register(registry *slash.Registry, apps *gateway.Registry) {
	registry.Register(commands{apps: apps})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{
		Name: "slackmanifest",
		Help: "Show the slash commands to paste into your Slack app manifest",
		Run:  c.manifest,
	}, c.appCommand()}
}

// typed returns how the person who sent call types the named command: as the Slack app manifest offers it when the call came from
// Slack (slackgateway.SpelledFor), /name elsewhere.
func (c commands) typed(ctx context.Context, call *slash.Call, command string) string {
	if strings.EqualFold(strings.TrimSpace(call.Platform), slackconfig.Name) {
		return slackgateway.SpelledFor(ctx, call.Config, c.apps, command)
	}
	return "/" + command
}

// manifest prints the features.slash_commands manifest portion with instructions for merging it into the Slack app.
func (c commands) manifest(ctx context.Context, call *slash.Call) (string, error) {
	if call.Config == nil {
		return "", errors.New("Could not read the profile settings, so no manifest was built.")
	}
	manifest, err := slackgateway.ManifestFor(ctx, call.Config, c.apps, "")
	if err != nil {
		return "", err
	}
	written, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", errors.New("Could not write the Slack manifest. Try again.")
	}
	out := "Open your app at api.slack.com/apps, choose App Manifest, and merge this into the manifest so each command gets its own " +
		"slash command. Socket Mode ignores the url values.\n\n```json\n" + string(written) + "\n```"
	if len(manifest.Left) > 0 {
		out += "\n\nSlack allows 50 slash commands per app, so these stay reachable only as /icebath followed by the name: " +
			strings.Join(manifest.Left, ", ") + ". List rarely used commands under Commands under /icebath in /settings slack to " +
			"make room for these."
	}
	return out, nil
}
