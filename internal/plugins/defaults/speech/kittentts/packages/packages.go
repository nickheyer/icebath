// Package packages declares the Python dependencies for KittenTTS.
package packages

import (
	_ "embed"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	kittenttsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/kittentts/config"
)

//go:embed extras.json
var extras []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Sets: packages.Extras(extras, map[string]packages.Shown{
		"kittentts": {Title: "KittenTTS", About: "Reads replies aloud on this computer", Feature: "Voice", Section: kittenttsconfig.Key},
	})})
}
