package prompt

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/prompt"
)

// Registers the agent's prompt-injection hearer without adding prompt sections.
type hearing struct {
	prompt.Hearer
}

func (hearing) Sections(context.Context, *prompt.Env) ([]prompt.Section, error) { return nil, nil }
