package slash

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
	return []slash.Command{{Name: "langfuse", UiAction: slash.OpenView("langfuse"), Usage: strings.TrimPrefix(usage, "/langfuse "),
		Help: "Check Langfuse trace status, enable or disable export, test connection, or flush queued traces", Run: c.run}}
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
		return "Usage: " + usage + "\nShow Langfuse trace export status (default), enable (on) or disable (off) tracing using configured keys, " +
			"send a content-free connectivity test trace (test), or flush queued traces (flush).", nil
	}
	if len(words) > 1 {
		return slash.Answered("", slash.Wrong("langfuse", usage, verb+" takes no arguments."))
	}
	profile := c.config.In(call.Config.Profile())
	if verb != "status" && verb != "show" && !access.Local(call.Platform) {
		return "", errors.New("Langfuse export settings must be changed locally. Run /langfuse on this machine.")
	}
	switch verb {
	case "status", "show":
		return said(c.traces.Standing(profile)), nil
	case "on", "off":
		// Tracing sends every turn off this computer, so turning it on is refused to a sender who may not lower a protection
		// (tools.GuardOf), as LangfuseService.Switch is. Turning it off is always allowed.
		if why := tools.GuardOf(ctx); verb == "on" && why != "" {
			return "", errors.New("Langfuse tracing sends every turn off this computer, so it was not turned on. " + why)
		}
		return traces.Switch(profile, verb == "on")
	case "test":
		took, err := c.traces.Test(ctx, profile)
		if err != nil {
			return "", err
		}
		return "Langfuse at " + traces.Of(profile).Shown + " accepted a test trace in " + strs.Span(took) +
			". Look for \"icebath connection test\" in your project traces.", nil
	case "flush", "send":
		ctx, cancel := context.WithTimeout(ctx, flushLimit)
		defer cancel()
		sent, err := c.traces.Send(ctx, profile.Profile())
		if err != nil {
			return "", err
		}
		if sent == 0 {
			return "No traces queued for export.", nil
		}
		return "Exported " + strs.Count(sent, "observation") + " to Langfuse.", nil
	}
	return slash.Answered("", slash.Wrong("langfuse", usage, "Unknown subcommand: "+verb+"."))
}

// said formats Langfuse standing into human-readable lines.
func said(standing traces.Standing) string {
	var lines []string
	if standing.On {
		lines = append(lines, "Langfuse is on. "+traces.Leaves(standing.Target))
	} else {
		lines = append(lines, "Langfuse is off. "+strs.Full(standing.Off))
	}
	for _, problem := range standing.Problems {
		lines = append(lines, "Problem: "+problem)
	}
	for _, warning := range standing.Warnings {
		lines = append(lines, "Note: "+warning)
	}
	if standing.Sent+standing.Refused+standing.Dropped > 0 || !standing.Tried.IsZero() {
		line := "Since startup: " + strs.Count(int(standing.Sent), "observation") + " exported"
		if standing.Refused > 0 {
			line += ", " + strs.Number(float64(standing.Refused)) + " rejected"
		}
		if standing.Dropped > 0 {
			line += ", " + strs.Number(float64(standing.Dropped)) + " dropped unsent"
		}
		if !standing.Last.IsZero() {
			line += ", last batch at " + standing.Last.Format(time.DateTime)
		}
		lines = append(lines, line+".")
	}
	if standing.Waiting+standing.Retrying+standing.Spooled > 0 {
		lines = append(lines, "Queued: "+strs.Count(standing.Waiting+standing.Retrying, "observation")+", "+
			strs.Count(standing.Spooled, "batch")+" spooled on disk.")
	}
	if standing.Failure != "" {
		lines = append(lines, "Last export error: "+strs.Full(standing.Failure))
	}
	if standing.On && !standing.Running {
		lines = append(lines, "The Langfuse export service is stopped. Start it with /services up langfuse.")
	}
	return strings.Join(lines, "\n")
}
