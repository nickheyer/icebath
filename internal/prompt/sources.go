package prompt

import (
	"context"
	"fmt"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What became of a context file the prompt looks for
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

// Mark shown before the file in a list of context files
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

// What the status means for the prompt, "" for a file loaded whole or a status not known
func (s SourceStatus) Note() string {
	switch s {
	case SourceTruncated:
		return "cut, over the project file limit"
	case SourceFlagged:
		return "loaded, it looks like a prompt injection: check the file"
	case SourceShadowed:
		return "not loaded, a file of a higher kind wins"
	case SourceBlocked:
		return "not loaded, it looks like a prompt injection"
	case SourceEmpty:
		return "not loaded, the file is empty"
	case SourceUnreadable:
		return "not loaded, it could not be read"
	case SourceSkipped:
		return "not loaded, it points outside the project or to a protected file"
	}
	return ""
}

// One context file the prompt looks for: its size in characters and estimated tokens, and what became of it
type Source struct {
	Label, Path   string
	Chars, Tokens int
	Status        SourceStatus
}

// Whether the file's text went into the prompt
func (s Source) Loaded() bool {
	switch s.Status {
	case SourceLoaded, SourceTruncated, SourceFlagged:
		return true
	}
	return false
}

// A registrant that can say which context files the prompt it builds looks for, in the order it looks, without building the prompt
type Lister interface {
	Sources(ctx context.Context, env *Env) ([]Source, error)
}

// Context files of every registrant that lists them, nested registries too, in the order registered
func (r *Registry) Sources(ctx context.Context, env *Env) ([]Source, error) {
	var sources []Source
	for _, registrant := range r.registrants {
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

// The "Context files" block of /context, one line per file, nothing when there are no files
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
