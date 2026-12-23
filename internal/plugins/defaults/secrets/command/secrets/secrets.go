package secrets

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	commandconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/command/config"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// maxOutput caps helper stdout at 1 MiB.
const maxOutput = 1 << 20

// line matches a single anchored NAME=value assignment, compiled on first use.
var line = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)=(.*)$`) })

// limitedBuffer caps buffered subprocess output at limit bytes and cancels the command context immediately when exceeded.
type limitedBuffer struct {
	buf    bytes.Buffer
	limit  int
	cancel context.CancelFunc
	over   atomic.Bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.over.Load() {
		return len(p), nil
	}
	if l.buf.Len()+len(p) > l.limit {
		keep := max(0, l.limit-l.buf.Len())
		if keep > 0 {
			_, _ = l.buf.Write(p[:keep])
		}
		l.over.Store(true)
		if l.cancel != nil {
			l.cancel()
		}
		return len(p), nil
	}
	return l.buf.Write(p)
}

type source struct{}

func Register(registry *secrets.Registry) {
	registry.Register(secrets.Sources{source{}})
}

func (source) Spec() secrets.Spec {
	return secrets.Spec{Name: commandconfig.Name, Label: "Custom command", Short: "custom command", Shape: secrets.Bulk,
		Hints: map[secrets.Failure]string{
			secrets.NotConfigured: "Set " + commandconfig.Command + " with /settings to a command that asks nothing and prints NAME=value lines.",
			secrets.Internal:      "Run the command in a shell to inspect its stderr, since icebath hides error output to avoid leaking secrets.",
		}}
}

// Needs reports missing configuration requirements for the command secret store.
func (source) Needs(_ context.Context, f secrets.Fetch) (string, string) {
	if strings.TrimSpace(f.Config.GetString(commandconfig.Command)) == "" {
		return "Needs a command", "No command is configured yet."
	}
	return "", ""
}

// Describe says the command the store runs and its own settings, giving a setting written as a ${NAME} reference as written.
func (source) Describe(_ context.Context, f secrets.Fetch) []secrets.Fact {
	cfg := f.Config
	override := "Off"
	if cfg.GetBool(commandconfig.Override) {
		override = "On"
	}
	return []secrets.Fact{
		{Label: "Command", Value: secrets.AsWritten(cfg, commandconfig.Command, strs.Filled(cfg.GetString(commandconfig.Command), "None"))},
		{Label: "Command timeout", Value: secrets.AsWritten(cfg, commandconfig.Helper, strs.Span(cfg.GetDuration(commandconfig.Helper)))},
		{Label: "Override existing", Value: secrets.AsWritten(cfg, commandconfig.Override, override)},
	}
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
	assignment := line()
	for raw := range strings.Lines(strings.ReplaceAll(out, "\r\n", "\n")) {
		text := strings.TrimSpace(raw)
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		if m := assignment.FindStringSubmatch(text); m != nil {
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
	out, reason, kind, ok := helper(ctx, command, f.Config.GetDuration(commandconfig.Helper), f.Env)
	if !ok {
		return secrets.Failed(reason, kind)
	}
	found := parse(out)
	if len(found) == 0 {
		return secrets.Result{Secrets: map[string]string{}, Warnings: []string{"Helper command did not print any NAME=value lines, so no variables were set."}}
	}
	return secrets.Result{Secrets: found}
}
