// Package packages registers the Python environment for openWakeWord.
package packages

import (
	_ "embed"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	openwakewordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/openwakeword/config"
)

//go:embed extras.json
var extras []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Sets: packages.Extras(extras, map[string]packages.Shown{
		"wake-openwakeword": {Title: "openWakeWord", About: "Detects the wake word locally", Feature: "Voice", Section: openwakewordconfig.Key},
	})})
}
