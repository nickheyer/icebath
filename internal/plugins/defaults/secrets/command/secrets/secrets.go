// Package secrets implements a secret store backed by a user-configured /bin/sh command that prints KEY=VALUE lines.
package secrets

import (
	"context"
	"regexp"
	"runtime"
	"strings"

	commandconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/command/config"
	"github.com/nickheyer/icebath/v2/internal/secrets"
)

// maxOutput caps helper stdout at 1 MiB.
const maxOutput = 1 << 20

// line matches a single anchored NAME=value assignment.
var line = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)=(.*)$`)

type source struct{}

func Register(registry *secrets.Registry) {
	registry.Register(secrets.Sources{source{}})
}

func (source) Spec() secrets.Spec {
	return secrets.Spec{Name: commandconfig.Name, Label: "Custom command", Short: "custom command", Shape: secrets.Bulk,
		Hints: map[secrets.Failure]string{
			secrets.NotConfigured: "Set Command in /secrets to a non-interactive command that prints NAME=value lines.",
			secrets.Internal:      "Run the command in a shell to inspect its stderr; icebath hides error output to avoid leaking secrets.",
		}}
}

// Needs reports missing configuration or platform requirements for the command secret store.
func (source) Needs(_ context.Context, f secrets.Fetch) (string, string) {
	switch {
	case strings.TrimSpace(f.Config.GetString(commandconfig.Command)) == "":
		return "Needs a command", "No command is configured yet."
	case runtime.GOOS == "windows":
		return "Unsupported platform", "Custom command requires /bin/sh, which is unavailable on Windows."
	}
	return "", ""
}

// unquote strips one layer of matching single or double quotes around a trimmed value.
func unquote(raw string) string {
	t := strings.TrimSpace(raw)
	if len(t) >= 2 && t[0] == t[len(t)-1] && (t[0] == '"' || t[0] == '\'') {
		return t[1 : len(t)-1]
	}
	return t
}

// parse extracts KEY=VALUE pairs from helper output, ignoring blank lines, comments, and non-matching lines.
func parse(out string) map[string]string {
	found := map[string]string{}
	for raw := range strings.Lines(strings.ReplaceAll(out, "\r\n", "\n")) {
		text := strings.TrimSpace(raw)
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		if m := line.FindStringSubmatch(text); m != nil {
			found[m[1]] = unquote(m[2])
		}
	}
	return found
}

func (source) Fetch(ctx context.Context, f secrets.Fetch) secrets.Result {
	command := strings.TrimSpace(f.Config.GetString(commandconfig.Command))
	if command == "" {
		return secrets.Failed("Custom command is enabled, but no command is configured.", secrets.NotConfigured)
	}
	if runtime.GOOS == "windows" {
		return secrets.Failed("Custom command requires /bin/sh, which is unavailable on Windows, so it was skipped.", secrets.NotConfigured)
	}
	out, ok := helper(ctx, command, f.Config.GetDuration(commandconfig.Helper), f.Env)
	if !ok {
		return secrets.Failed("Helper command failed; no variables were set. Check the logs for details.", secrets.Internal)
	}
	found := parse(out)
	if len(found) == 0 {
		return secrets.Result{Secrets: map[string]string{}, Warnings: []string{"Helper command produced no NAME=value lines; no variables were set."}}
	}
	return secrets.Result{Secrets: found}
}
