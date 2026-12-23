package prompt

import (
	"context"
	"fmt"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// SourceStatus describes the outcome of loading a context file.
type SourceStatus string

const (
	SourceLoaded     SourceStatus = "loaded"
	SourceTruncated  SourceStatus = "truncated"
	SourceFlagged    SourceStatus = "flagged"
	SourceShadowed   SourceStatus = "shadowed"
	SourceBlocked    SourceStatus = "blocked"
	SourceEmpty      SourceStatus = "empty"
	SourceUnreadable SourceStatus = "unreadable"
	SourceSkipped    SourceStatus = "skipped"
)

// Glyph returns a status icon for the context file.
func (s SourceStatus) Glyph() string {
	switch s {
	case SourceLoaded:
		return "✓"
	case SourceTruncated:
		return "◐"
	case SourceFlagged:
		return "⚠"
	case SourceShadowed, SourceEmpty:
		return "○"
	case SourceBlocked, SourceUnreadable, SourceSkipped:
		return "✗"
	}
	return "•"
}

// Note returns a short explanation of the status, or empty if loaded normally.
func (s SourceStatus) Note() string {
	switch s {
	case SourceTruncated:
		return "truncated, exceeds project file limit"
	case SourceFlagged:
		return "loaded, possible prompt injection: inspect the file"
	case SourceShadowed:
		return "skipped, overridden by higher-priority file"
	case SourceBlocked:
		return "blocked, possible prompt injection"
	case SourceEmpty:
		return "skipped, file is empty"
	case SourceUnreadable:
		return "skipped, could not read file"
	case SourceSkipped:
		return "skipped, points outside the project or to a protected file"
	}
	return ""
}

// Source describes a context file evaluated while building a prompt.
type Source struct {
	Label, Path   string
	Chars, Tokens int
	Status        SourceStatus
}

// Loaded reports whether the file contents were included in the prompt.
func (s Source) Loaded() bool {
	switch s.Status {
	case SourceLoaded, SourceTruncated, SourceFlagged:
		return true
	}
	return false
}

// Lister enumerates context files inspected for a prompt without building it.
type Lister interface {
	Sources(ctx context.Context, env *Env) ([]Source, error)
}

// Sources collects context files from all registered Listers in order.
func (r *Registry) Sources(ctx context.Context, env *Env) ([]Source, error) {
	r.stamp(env)
	var sources []Source
	for _, registrant := range r.registrants.All() {
		if nested, ok := registrant.(*Registry); ok {
			more, err := nested.Sources(ctx, env)
			if err != nil {
				return nil, err
			}
			sources = append(sources, more...)
			continue
		}
		lister, ok := registrant.(Lister)
		if !ok {
			continue
		}
		more, err := lister.Sources(ctx, env)
		if err != nil {
			return nil, err
		}
		sources = append(sources, more...)
	}
	return sources, nil
}

// SourceLines formats the context files summary block for /context.
func SourceLines(sources []Source) []string {
	if len(sources) == 0 {
		return nil
	}
	width := 0
	for _, source := range sources {
		width = max(width, utf8.RuneCountInString(source.Label))
	}
	lines := []string{"Context files"}
	for _, source := range sources {
		line := fmt.Sprintf("%s %-*s ~%9s tokens", source.Status.Glyph(), width, source.Label, strs.Thousands(source.Tokens))
		if note := source.Status.Note(); note != "" {
			line += "  (" + note + ")"
		}
		lines = append(lines, line)
	}
	return lines
}
