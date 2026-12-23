package prompt

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Scanner source categories for tool outputs, context files, memory notes, scheduled prompts, and project/skill files.
const (
	SourceTool     = "tool"
	SourceContext  = "context"
	SourceMemory   = "memory"
	SourceSchedule = "schedule"
	SourceProject  = "project"
)

// Actions taken when the scanner detects a threat.
const (
	DidFence  = "fenced"
	DidRemove = "removed"
	DidRefuse = "refused"
	DidKeep   = "kept"
)

// Found describes a prompt-injection scan match and how icebath handled it.
type Found struct {
	Profile, Session string
	Source           string
	From             string
	Threats          []string
	Did              string
	See              string
}

// Hearer receives threat scan findings reported to the prompt registry.
type Hearer interface {
	Heard(ctx context.Context, found Found)
}

// Report broadcasts a scan finding to all registered hearers on the root registry.
func (r *Registry) Report(ctx context.Context, found Found) {
	root := r
	if host := r.host.Load(); host != nil {
		root = &host.Registry
	}
	root.hear(ctx, found)
}

// hear recursively dispatches a scan finding to hearers in this registry and nested registries.
func (r *Registry) hear(ctx context.Context, found Found) {
	for _, registrant := range r.registrants.All() {
		if nested, ok := registrant.(*Registry); ok {
			nested.hear(ctx, found)
			continue
		}
		if hearer, ok := registrant.(Hearer); ok {
			hearer.Heard(ctx, found)
		}
	}
}

// Notice formats a user-facing warning describing the flagged source, matched patterns, and action taken.
func (f Found) Notice() string {
	said := "⚠ " + strs.Capital(f.From) + " was flagged as high risk"
	if len(f.Threats) > 0 {
		said += ": " + strings.Join(f.Threats, ", ")
	}
	said += ". It contains text that looks like injected instructions"
	switch f.Did {
	case DidFence:
		said += ", so it was passed to the agent fenced as data only."
	case DidRemove:
		said += ", so it was omitted."
	case DidRefuse:
		said += ", so it was rejected."
	case DidKeep:
		said += ". It was still loaded because you own it."
	default:
		said += "."
	}
	if f.See != "" {
		said += " " + f.See
	}
	return said
}
