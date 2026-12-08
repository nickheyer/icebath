package bedrock

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	bedrockcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{bedrockcredentials.ScanAWS, bedrockcredentials.CredentialsFile}
}
