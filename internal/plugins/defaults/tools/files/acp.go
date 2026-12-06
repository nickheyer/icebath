package files

import (
	"context"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/acp"
	acpconfig "github.com/nickheyer/icebath/v2/internal/acp/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Id editors know the option by that says when the agent asks before it changes a file
const editsOption = "edit_approval_policy"

// Register registers the editor option for file edit approval: the user's editor choice of the session's mode, which the session saves
// with its own settings.
func registerAcp(registry *acp.Registry) {
	registry.Register(edits{host: registry.Host()})
}

type edits struct {
	host *acp.ACP
}

func (e edits) Options(cfg *config.Config, session *sessionsv1.Session) []acp.Option {
	// The editor receives the session's current and starting values in their written form
	asking := acp.Option{ID: editsOption, Title: "Edits", Kind: acp.Mode,
		Value: cast.ToString(sessions.Settings(cfg, session).Written(toolsconfig.EditApproval)),
		Set: func(ctx context.Context, value string) (string, error) {
			return "", e.host.Keep(ctx, session.GetId(), map[string]any{toolsconfig.EditApproval: value})
		}}
	for _, way := range toolsconfig.Edits() {
		asking.Choices = append(asking.Choices, acp.Choice{Value: way.Value, Title: way.Title, About: way.About})
	}
	// An editor's session asks with the profile's starting mode, unless the session saved its own mode
	if own := sessions.OverridesOf(session); own == nil || own.Values[toolsconfig.EditApproval] == nil {
		asking.Starts = cast.ToString(cfg.Written(acpconfig.Edits))
	}
	return []acp.Option{asking}
}
