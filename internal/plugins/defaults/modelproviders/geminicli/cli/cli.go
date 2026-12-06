package cli

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	geminiclicredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func Register(registry *providercli.Registry) {
	registry.Register(signins{})
}

// The Google sign-in auth add runs for a Gemini CLI account, and the one Gemini CLI keeps on this computer
func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{geminiclicredentials.SignIn, geminiclicredentials.Borrowed}
}
