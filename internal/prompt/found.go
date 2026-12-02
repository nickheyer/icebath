package prompt

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kinds of text the scanner of attacks on the agent reads: the result of a tool, a file of instructions loaded into the prompt, a note the
// agent keeps for itself, the prompt of a scheduled job, and a file a project or a skill brings
const (
	SourceTool     = "tool"
	SourceContext  = "context"
	SourceMemory   = "memory"
	SourceSchedule = "schedule"
	SourceProject  = "project"
)

// What icebath did with text the scanner found an attack in: gave it to the model fenced off as data, left it out, refused to keep it, or
// loaded it all the same, as with the person's own file
const (
	DidFence  = "fenced"
	DidRemove = "removed"
	DidRefuse = "refused"
	DidKeep   = "kept"
)

// A finding of the scanner in text the agent read: the profile and the session it was read in, the kind of text and what it came from as a
// person reads it, the ids of the patterns it matched, what icebath did with it, and how the person reads the text themselves
type Found struct {
	Profile, Session string
	Source           string
	From             string
	Threats          []string
	Did              string
	See              string
}

// Registrant that hears every finding of the scanner reported to the host, such as the agent telling the session it was read in, the
// report of the install counting them and monitoring telling of them
type Hearer interface {
	Heard(ctx context.Context, found Found)
}

// Tells every registrant of the host that hears findings, those of registries nested in it among them, of a finding of the scanner
func (r *Registry) Report(ctx context.Context, found Found) {
	root := r
	if r.host != nil {
		root = &r.host.Registry
	}
	root.hear(ctx, found)
}

// Tells the hearers among the registrants, and those of the registries nested in this one, of the finding
func (r *Registry) hear(ctx context.Context, found Found) {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			nested.hear(ctx, found)
			continue
		}
		if hearer, ok := registrant.(Hearer); ok {
			hearer.Heard(ctx, found)
		}
	}
}

// What the person is told of the finding, alpha's notice made whole: what the text came from flagged as high risk with what was found in
// it, what icebath did with it, and how to read it
func (f Found) Notice() string {
	said := "⚠ " + strs.Capital(f.From) + " was flagged as high risk"
	if len(f.Threats) > 0 {
		said += ": " + strings.Join(f.Threats, ", ")
	}
	said += ". It holds text that looks like instructions slipped in by someone else"
	switch f.Did {
	case DidFence:
		said += ", so the agent was given it fenced off as data only."
	case DidRemove:
		said += ", so it was left out."
	case DidRefuse:
		said += ", so it was not kept."
	case DidKeep:
		said += ". It was loaded all the same, since it is your own."
	default:
		said += "."
	}
	if f.See != "" {
		said += " " + f.See
	}
	return said
}
