package qwenoauth

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	qwencredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/qwenoauth/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

// SignIns returns the Qwen OAuth and Qwen CLI sign-in flows.
func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{qwencredentials.SignIn, qwencredentials.QwenCLI}
}
