package files

import (
	"context"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/acp"
	acpconfig "github.com/lotekrelay/icebath/v2/internal/acp/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Editor option ID for file edit approval policy.
const editsOption = "edit_approval_policy"

// registerAcp registers the ACP file edit approval option.
func registerAcp(registry *acp.Registry) {
	registry.Register(edits{host: registry.Host()})
}

type edits struct {
	host *acp.ACP
}

func (e edits) Options(cfg *config.Config, session *sessionsv1.Session) []acp.Option {
	// Pass raw configured values for the session's current and default modes.
	asking := acp.Option{ID: editsOption, Title: "Edits", Kind: acp.Mode,
		Value: cast.ToString(sessions.Settings(cfg, session).Written(toolsconfig.EditApproval)),
		Set: func(ctx context.Context, value string) (string, error) {
			return "", e.host.Keep(ctx, session.GetId(), map[string]any{toolsconfig.EditApproval: value})
		}}
	for _, way := range toolsconfig.Edits() {
		asking.Choices = append(asking.Choices, acp.Choice{Value: way.Value, Title: way.Title, About: way.About})
	}
	// Use the profile's starting mode unless the session has an explicit override.
	if own := sessions.OverridesOf(session); own == nil || own.Values[toolsconfig.EditApproval] == nil {
		asking.Starts = cast.ToString(cfg.Written(acpconfig.Edits))
	}
	return []acp.Option{asking}
}
