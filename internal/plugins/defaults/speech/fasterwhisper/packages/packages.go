// Package packages declares the Python dependencies for faster-whisper.
package packages

import (
	_ "embed"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	fasterwhisperconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/fasterwhisper/config"
)

//go:embed extras.json
var extras []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Sets: packages.Extras(extras, map[string]packages.Shown{
		"stt-whisper": {Title: "faster-whisper", About: "Turns speech into text on this computer", Feature: "Voice", Section: fasterwhisperconfig.Key},
	})})
}
