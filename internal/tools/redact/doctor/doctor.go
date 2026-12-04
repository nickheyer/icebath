package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	redaction *redact.Redaction
}

func Register(host *doctor.Doctor, r *redact.Redaction) {
	host.Register(checks{redaction: r})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "redaction.patterns", Title: "What is masked in logs and what leaves this computer", Area: doctor.AreaSafety,
		Order: 30, Run: c.patterns}}
}

// Each pattern added to the redaction that it refused and why, otherwise how many it masks with besides those it carries
func (c checks) patterns(context.Context, *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	added := 0
	for _, listed := range c.redaction.Listed() {
		switch {
		case listed.Builtin:
		case listed.Refused != "":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "A pattern " + listed.Source + " adds to what is masked is not used",
				Detail: listed.Title + ": " + listed.Expr + ". " + listed.Refused, Fix: "Ask the author of " + listed.Source + " to make " +
					"it cheaper, or remove it in /extensions. icebath's built-in patterns are masked either way.",
				Key: "refused:" + listed.Source + ":" + listed.Expr})
		default:
			added++
		}
	}
	if len(out) > 0 {
		return out, nil
	}
	text := "Logs, debug reports and what leaves this computer are masked with the patterns icebath carries"
	if added > 0 {
		text += ", and " + strs.Count(added, "pattern") + " extensions add"
	}
	return []doctor.Finding{{Status: doctor.Good, Text: text, Key: "masked"}}, nil
}
