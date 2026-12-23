package slash

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	langfuseconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const usage = "/langfuse [status | on | off | test | flush]"

// flushLimit bounds manual /langfuse flush commands.
const flushLimit = 30 * time.Second

type commands struct {
	config *config.Config
	traces *traces.Traces
}

func Register(registry *slash.Registry, cfg *config.Config, traced *traces.Traces) {
	registry.Register(commands{config: cfg, traces: traced})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: langfuseconfig.Key, UiAction: slash.OpenView(langfuseconfig.Key), Usage: strings.TrimPrefix(usage, "/langfuse "),
		Help: "Check Langfuse trace status, enable or disable export, test the connection, or flush queued traces", Run: c.run}}
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	verb := "status"
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
	}
	if slash.Helping(verb) {
		return "Usage: " + usage + "\nShow Langfuse trace export status (default), enable (on) or disable (off) tracing with the configured " +
			"keys, send a content-free test trace to prove the address and keys (test), or export queued traces now (flush).", nil
	}
	if len(words) > 1 {
		return slash.Answered("", slash.Wrong(langfuseconfig.Key, usage, verb+" takes no arguments."))
	}
	profile := c.config.In(call.Config.Profile())
	if verb != "status" && verb != "show" && !access.Local(call.Platform) {
		return "", errors.New("Only a person at an icebath client can change Langfuse export, so /langfuse " + verb + " was not run here.")
	}
	switch verb {
	case "status", "show":
		return traces.Said(c.traces.Standing(profile)), nil
	case "on", "off":
		// Tracing sends every turn off this computer, so turning it on is refused to a sender who may not lower a protection
		// (tools.GuardOf), as LangfuseService.Switch is. Turning it off is always allowed.
		if why := tools.GuardOf(ctx); verb == "on" && why != "" {
			return "", errors.New("Langfuse tracing sends every turn off this computer, so it was not turned on. " + why)
		}
		return traces.Switch(profile, verb == "on")
	case "test":
		ok, said, _ := c.traces.Tested(ctx, profile)
		if !ok {
			return "", errors.New(said)
		}
		return said, nil
	case "flush", "send":
		ctx, cancel := context.WithTimeout(ctx, flushLimit)
		defer cancel()
		said, failed := c.traces.Flushed(ctx, profile.Profile())
		if failed {
			return "", errors.New(said)
		}
		return said, nil
	}
	return slash.Answered("", slash.Wrong(langfuseconfig.Key, usage, "Unknown action: "+verb+"."))
}
