// Python set faster-whisper runs in: faster-whisper and av, which decodes the recordings
package packages

import (
	_ "embed"

	"github.com/nickheyer/icebath/v2/internal/packages"
)

//go:embed extras.json
var extras []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Sets: packages.Extras(extras, map[string]packages.Shown{
		"stt-whisper": {Title: "faster-whisper", About: "Turns speech into text on this computer", Feature: "Voice"},
	})})
}
