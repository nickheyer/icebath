// Python set the NeMo Relay runtime runs in: the nemo_relay wheel pinned for each target, built from its source where no wheel serves
package packages

import (
	_ "embed"

	"github.com/nickheyer/icebath/v2/internal/packages"
	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
)

//go:embed extras.json
var extras []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Sets: packages.Extras(extras, map[string]packages.Shown{
		nemorelayconfig.Extra: {Title: "NeMo Relay", About: "Runs your NeMo Relay plugins on what the agent does", Feature: "Plugins"},
	})})
}
