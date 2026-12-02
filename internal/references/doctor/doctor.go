package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/references"
	referencesconfig "github.com/nickheyer/icebath/v2/internal/references/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	references *references.References
}

func Register(host *doctor.Doctor, rf *references.References) {
	host.Register(checks{references: rf})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "references.prefixes", Title: "References", Area: doctor.AreaTools, Order: 80, Run: c.prefixes},
	}
}

// The prefixes plugins bring that a message does not read, as another took the name first or the name is no word, and the prefixes a
// message reads whose references attach nothing on this computer, such as @diff without git
func (c checks) prefixes(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(referencesconfig.Enabled) {
		return nil, nil
	}
	var out []doctor.Finding
	for _, why := range c.references.Conflicts(cfg) {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "A prefix a plugin brings is not read", Detail: why,
			Fix: "Turn off one of the extensions or plugins that bring the same prefix, or ask its maker for a prefix of its own.", Key: why})
	}
	known := c.references.Known(cfg)
	for _, prefix := range known {
		if prefix.Lacks == nil {
			continue
		}
		if lacks := prefix.Lacks(cfg); lacks != "" {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: prefix.Written() + " attaches nothing on this computer",
				Fix: strs.Full(lacks), Key: "lacks:" + prefix.Name})
		}
	}
	if len(out) > 0 {
		return out, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Every prefix a message reads attaches what it names",
		Detail: strs.Count(len(known), "prefix")}}, nil
}
