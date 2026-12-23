package security

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	pipelineconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct{}

// Register adds security checks for Teams meeting transcript exposure and stored Graph tokens.
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "teams_pipeline.content", Title: "Teams meeting content", Run: content},
		{Name: "teams_pipeline.token", Title: "User Graph token", Run: token},
	}
}

// content flags that enabled Teams meeting transcripts are sent to a helper model.
func content(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(pipelineconfig.Enabled) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "Teams meeting transcripts are sent to a model",
		About: "Each subscribed meeting's transcript is sent to the meeting summaries helper model, and its summary to " +
			"the configured destinations.",
		Fix: "Set the meeting summaries helper model to a model you trust with meetings, such as a local model."}}, nil
}

// token flags a stored user-delegated Microsoft Graph access token.
func token(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if strings.TrimSpace(cfg.GetString(pipelineconfig.GraphToken)) == "" {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "User Microsoft Graph token is stored",
		About:   "It posts summaries as that user and grants any other permissions on the token until it expires.",
		Fix:     "Post summaries via the Teams chat app with teams:<chat> under Summary destination, and clear Graph token.",
		Repairs: "Clears Graph token under Teams meetings.", Repair: func(context.Context) (string, error) {
			if err := cfg.Set(pipelineconfig.GraphToken, ""); err != nil {
				return "", err
			}
			return "Graph token cleared.", nil
		}}}, nil
}
