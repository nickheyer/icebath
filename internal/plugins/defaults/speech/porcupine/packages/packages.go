// Package packages registers the Python environment for Picovoice Porcupine.
package packages

import (
	_ "embed"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	porcupineconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/porcupine/config"
)

//go:embed extras.json
var extras []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Sets: packages.Extras(extras, map[string]packages.Shown{
		"wake-porcupine": {Title: "Porcupine", About: "Detects the wake word locally", Feature: "Voice", Section: porcupineconfig.Key},
	})})
}
