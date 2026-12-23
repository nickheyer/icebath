// Package packages registers the whisper.cpp CLI binary for ARM64 Windows.
package packages

import (
	_ "embed"
	"fmt"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	whispercppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/whispercpp/config"
)

// WhisperCpp is the package ID for the whisper.cpp CLI.
const WhisperCpp = "whispercpp-cpu"

//go:embed lock.json
var lock []byte

func Register(registry *packages.Registry) {
	gaps := map[string]string{}
	for _, target := range packages.Targets {
		if target != "win32-arm64" {
			gaps[target] = "faster-whisper turns speech into text here, so whisper.cpp is not needed."
		}
	}
	registry.Register(packages.Declared{Tools: []packages.Package{{
		Name: WhisperCpp, About: "Turns speech into text on this computer", Feature: "Voice", Section: whispercppconfig.Key, Pin: packages.Pins(lock)[WhisperCpp],
		Optional: true, Gaps: gaps,
		Binary: map[string]string{"win32-arm64": "whisper-cli.exe"},
		Probe:  []string{"--help"},
		URLs: func(version, target string) ([]string, error) {
			if target != "win32-arm64" {
				return nil, fmt.Errorf("whisper.cpp is not available for %s", target)
			}
			return []string{"https://github.com/ggml-org/whisper.cpp/releases/download/" + version + "/whisper-bin-win-cpu-arm64.zip"}, nil
		},
		// Pinned manually because upstream ARM64 Windows archive tags differ from release tags.
	}}})
}
