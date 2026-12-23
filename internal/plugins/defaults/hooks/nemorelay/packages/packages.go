package packages

import (
	_ "embed"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
)

//go:embed extras.json
var extras []byte

// Register declares the pinned Python package set the NeMo Relay runtime runs in.
func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Sets: packages.Extras(extras, map[string]packages.Shown{
		nemorelayconfig.Extra: {Title: "NeMo Relay", About: "Runs NeMo Relay plugins on agent activity", Feature: "Plugins", Section: nemorelayconfig.Key},
	})})
}
