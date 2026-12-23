// Package service implements local wake-word detection using openWakeWord TFLite models from pyopen-wakeword.
package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/rs/zerolog/log"

	settings "github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/openwakeword/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// reinstall is the slash command that installs openWakeWord again.
const reinstall = "/wake install " + config.Name

func Register(registry *speech.Registry) {
	registry.Register(speech.Services{Waking: []speech.Engine{{
		Name: config.Name, Aliases: []string{"oww", "local"}, Title: "openWakeWord", About: "Detects a trained wake phrase locally",
		Rank: 1, Extra: config.Extra, Model: config.Model,
		Supported: func(sp *speech.Speech) bool {
			reason, known := sp.Packages().ExtraUnsupported(config.Extra)
			return known && reason == ""
		},
		Installed: func(sp *speech.Speech, _ map[string]string) bool {
			_, ok := sp.Packages().ExtraModule(config.Extra, "pyopen_wakeword")
			return ok
		},
		New: open,
	}}})
}

// Bundled returns config options for wake models included in the installed openWakeWord package.
func Bundled(host *packages.Packages) func(values *settings.Config) []settings.Option {
	return func(*settings.Config) []settings.Option {
		dir, ok := host.ExtraModule(config.Extra, "pyopen_wakeword")
		if !ok {
			return nil
		}
		t, err := library(dir)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to load openWakeWord library while listing bundled models")
			return nil
		}
		found, err := classify(t, filepath.Join(dir, "models"))
		if err != nil {
			log.Debug().Err(err).Msg("Failed to list bundled openWakeWord models")
			return nil
		}
		options := make([]settings.Option, 0, len(found.wake))
		for _, path := range found.wake {
			options = append(options, settings.Option{Value: path, Title: stem(path), About: "Bundled with openWakeWord"})
		}
		return options
	}
}

// resolve locates the configured wake model file on disk or by matching a bundled model name.
func resolve(model string, found bundle) (string, error) {
	if path := fsx.ExpandHome(model); fsx.IsFile(path) {
		return path, nil
	}
	var names []string
	for _, path := range found.wake {
		if filepath.Base(path) == filepath.Base(model) || stem(path) == model {
			return path, nil
		}
		names = append(names, stem(path))
	}
	if len(names) == 0 {
		return "", fmt.Errorf("openWakeWord model file not found at %s.", model)
	}
	return "", fmt.Errorf("openWakeWord model file not found at %s. Bundled models: %s.", model, strings.Join(names, ", "))
}

// open initializes the openWakeWord engine using the configured model file.
func open(_ context.Context, wake *speech.Wake) (speech.Hotword, error) {
	model := wake.Setting(config.Model)
	if model == "" {
		return nil, fmt.Errorf("No openWakeWord model file is configured for %q. Set %s in /settings, or pick the wake engine "+
			"automatically with /wake provider auto.", wake.Phrase, config.Model)
	}
	if _, ok := wake.Speech.Packages().ExtraPython(config.Extra); !ok {
		return nil, errors.New("openWakeWord is not installed. Install it with " + reinstall + ".")
	}
	dir, ok := wake.Speech.Packages().ExtraModule(config.Extra, "pyopen_wakeword")
	if !ok {
		return nil, errors.New("openWakeWord is missing the pyopen_wakeword package. Reinstall it with " + reinstall + ".")
	}
	t, err := library(dir)
	if err != nil {
		return nil, err
	}
	found, err := classify(t, filepath.Join(dir, "models"))
	if err != nil {
		return nil, err
	}
	path, err := resolve(model, found)
	if err != nil {
		return nil, err
	}
	f, err := newFeatures(t, found.mel, found.embedding)
	if err != nil {
		return nil, err
	}
	c, err := newClassifier(t, path, f.embValues)
	if err != nil {
		f.close()
		return nil, err
	}
	clamped := min(1.0, max(0.0, wake.Sensitivity))
	threshold := 0.95 - 0.90*clamped
	return &engine{features: f, classifier: c, threshold: threshold, needed: max(1, wake.Frames)}, nil
}

// engine runs openWakeWord feature extraction and classification against a score threshold and frame streak.
type engine struct {
	features   *features
	classifier *classifier
	threshold  float64
	needed     int
	streak     int
}

func (e *engine) FrameLength() int { return chunk }

func (e *engine) Process(frame []int16) (bool, error) {
	over := false
	err := e.features.process(frame, func(embedding []float32) error {
		return e.classifier.process(embedding, func(score float32) {
			if float64(score) >= e.threshold {
				over = true
			}
		})
	})
	if err != nil {
		return false, err
	}
	if !over {
		e.streak = 0
		return false, nil
	}
	if e.streak++; e.streak >= e.needed {
		e.streak = 0
		return true, nil
	}
	return false, nil
}

// Reset clears the rolling audio and embedding buffers.
func (e *engine) Reset() error {
	e.streak = 0
	e.features.reset()
	e.classifier.reset()
	return nil
}

func (e *engine) Close() {
	e.Reset()
	e.features.close()
	e.classifier.close()
}
