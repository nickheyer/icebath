package prompt

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/prompt"
)

// The agent hearing the findings of the scanner, which brings no section of its own
type hearing struct {
	prompt.Hearer
}

func (hearing) Sections(context.Context, *prompt.Env) ([]prompt.Section, error) { return nil, nil }
