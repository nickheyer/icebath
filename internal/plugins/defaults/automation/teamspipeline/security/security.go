package security

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	pipelineconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct{}

// What the summaries of Teams meetings expose: the meetings' transcripts sent to a model, and a user's Graph token kept for posting.
// Where Microsoft posts and the secrets its posts carry are Microsoft Graph's to audit, msgraph.files and msgraph.secret
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "teams_pipeline.content", Title: "What Teams meetings send", Run: content},
		{Name: "teams_pipeline.token", Title: "A user's Graph token", Run: token},
	}
}

// Every Teams meeting's transcript leaves Microsoft for a model
func content(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(pipelineconfig.Enabled) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "Transcripts of Teams meetings go to a model",
		About: "Each subscribed meeting's transcript is sent to the meeting summaries helper model, and its summary to " +
			"the configured destinations.",
		Fix: "Set the meeting summaries helper model to a model you trust with meetings, such as a local model."}}, nil
}

// A user's token kept for posting summaries through Graph
func token(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if strings.TrimSpace(cfg.GetString(pipelineconfig.GraphToken)) == "" {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "A user's Microsoft Graph token is kept",
		About:   "It posts summaries as that person, and reaches whatever else its permissions let it until it ends.",
		Fix:     "Post summaries through the Teams chat app with teams:<chat> under Summary destination, and remove Graph token.",
		Repairs: "Removes Graph token under Teams meetings.", Repair: func(context.Context) (string, error) {
			if err := cfg.Set(pipelineconfig.GraphToken, ""); err != nil {
				return "", err
			}
			return "The Graph token is removed.", nil
		}}}, nil
}
