package doctor

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	redaction *redact.Redaction
}

func Register(host *doctor.Doctor, r *redact.Redaction) {
	host.Register(checks{redaction: r})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "redaction.patterns", Title: "Log and egress redaction", Area: doctor.AreaSafety,
		Order: 30, Run: c.patterns}}
}

// patterns reports any rejected extension redaction patterns, or summarizes active built-in and extension patterns.
func (c checks) patterns(context.Context, *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	added := 0
	for _, listed := range c.redaction.Listed() {
		switch {
		case listed.Builtin:
		case listed.Declared:
			// A token shape a plugin of this build declares is not the person's to fix.
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "A built-in redaction pattern is disabled",
				Detail: listed.Title + ": " + listed.Expr + ". " + listed.Refused, Fix: "This is a defect in this build of icebath, so " +
					"report it. Tokens of that shape are masked only where a profile holds them. Every other pattern remains active.",
				Key: "undeclared:" + listed.Expr})
		case listed.Refused != "":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Redaction pattern from " + listed.Source + " is disabled",
				Detail: listed.Title + ": " + listed.Expr + ". " + listed.Refused, Fix: "Ask the author of " + listed.Source + " to simplify it, " +
					"or remove it in /extensions. Built-in icebath patterns remain active.",
				Key: "refused:" + listed.Source + ":" + listed.Expr})
		default:
			added++
		}
	}
	if len(out) > 0 {
		return out, nil
	}
	text := "Logs, debug reports, and outbound text use built-in icebath redaction patterns"
	if added > 0 {
		text += ", plus " + strs.Count(added, "pattern") + " from extensions"
	}
	return []doctor.Finding{{Status: doctor.Good, Text: text, Key: "masked"}}, nil
}
