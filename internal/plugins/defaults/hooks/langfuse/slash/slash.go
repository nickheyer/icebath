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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const usage = "/langfuse [status | on | off | test | flush]"

// Longest a send asked for now waits for Langfuse
const flushLimit = 30 * time.Second

type commands struct {
	config *config.Config
	traces *traces.Traces
}

func Register(registry *slash.Registry, cfg *config.Config, traced *traces.Traces) {
	registry.Register(commands{config: cfg, traces: traced})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "langfuse", Usage: strings.TrimPrefix(usage, "/langfuse "),
		Help: "See where the traces of your sessions go in Langfuse, turn them on or off, test and send them", Run: c.run}}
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
		return "Usage: " + usage + "\nWith nothing after it, /langfuse says where the traces of this profile go and how sending went. on starts " +
			"sending the content of its sessions to the Langfuse project of the keys set under Langfuse in the settings, off stops it, test " +
			"sends one trace of no content to see that Langfuse takes it, and flush sends what waits now.", nil
	}
	if len(words) > 1 {
		return slash.Answered("", slash.Wrong("langfuse", usage, verb+" takes nothing after it."))
	}
	profile := c.config.In(call.Config.Profile())
	if verb != "status" && verb != "show" && !access.Local(call.Platform) {
		return "", errors.New("Where the sessions of this profile go is decided at this computer. Turn Langfuse on or off, test it and send " +
			"what waits with /langfuse in icebath.")
	}
	switch verb {
	case "status", "show":
		return said(c.traces.Standing(profile)), nil
	case "on", "off":
		return traces.Switch(profile, verb == "on")
	case "test":
		took, err := c.traces.Test(ctx, profile)
		if err != nil {
			return "", err
		}
		return "Langfuse at " + traces.Of(profile).Shown + " took a test trace in " + strs.Span(took) + ". Look for icebath connection test " +
			"among the traces of the project.", nil
	case "flush", "send":
		ctx, cancel := context.WithTimeout(ctx, flushLimit)
		defer cancel()
		sent, err := c.traces.Send(ctx, profile.Profile())
		if err != nil {
			return "", err
		}
		if sent == 0 {
			return "Nothing waited to be sent.", nil
		}
		return "Langfuse took " + strs.Count(sent, "observation") + ".", nil
	}
	return slash.Answered("", slash.Wrong("langfuse", usage, "/langfuse does not know "+verb+"."))
}

// How the traces of the profile stand, as lines a session reads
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
		line := "Since icebath started: " + strs.Count(int(standing.Sent), "observation") + " taken"
		if standing.Refused > 0 {
			line += ", " + strs.Number(float64(standing.Refused)) + " refused"
		}
		if standing.Dropped > 0 {
			line += ", " + strs.Number(float64(standing.Dropped)) + " dropped unsent"
		}
		if !standing.Last.IsZero() {
			line += ", the last batch taken at " + standing.Last.Format(time.DateTime)
		}
		lines = append(lines, line+".")
	}
	if standing.Waiting+standing.Retrying+standing.Spooled > 0 {
		lines = append(lines, "Waiting to be sent: "+strs.Count(standing.Waiting+standing.Retrying, "observation")+", and "+
			strs.Count(standing.Spooled, "batch")+" kept on disk for the next start.")
	}
	if standing.Failure != "" {
		lines = append(lines, "The last try failed: "+strs.Full(standing.Failure))
	}
	if standing.On && !standing.Running {
		lines = append(lines, "The service that sends the traces does not run in this icebath. Bring it up with /services up langfuse.")
	}
	return strings.Join(lines, "\n")
}
