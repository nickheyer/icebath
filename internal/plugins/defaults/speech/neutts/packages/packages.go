// Package packages registers the Python environment for NeuTTS voice cloning.
package packages

import (
	_ "embed"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	neuttsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/neutts/config"
)

//go:embed extras.json
var extras []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Sets: packages.Extras(extras, map[string]packages.Shown{
		"neutts": {Title: "NeuTTS", About: "Reads replies aloud in a voice cloned from a sample", Feature: "Voice", Section: neuttsconfig.Key},
	})})
}
