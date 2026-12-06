package anthropic

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	anthropiccredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

// Sign-ins auth add runs for Anthropic: the subscription, claude setup-token, or Claude Code's own sign-in
func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{anthropiccredentials.Subscription, anthropiccredentials.SetupToken, anthropiccredentials.ClaudeCode}
}
