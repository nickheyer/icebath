// openWakeWord: a classifier model file trained for one phrase, run over the shared mel and embedding models on the TensorFlow Lite
// library that its Python set's pyopen-wakeword package ships
package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/rs/zerolog/log"

	settings "github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/openwakeword/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Where openWakeWord is installed
const place = "Settings › Voice › Wake word › Listener › openWakeWord"

func Register(registry *speech.Registry) {
	registry.Register(speech.Services{Waking: []speech.Engine{{
		Name: config.Name, Aliases: []string{"oww", "local"}, Title: "openWakeWord", About: "Hears its model file's trained phrase",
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

// Bundled lists the wake models that the installed openWakeWord bundles, for the Model setting: each by its path on this computer, titled
// by its file name. The list is empty while openWakeWord is not installed.
func Bundled(host *packages.Packages) func(values *settings.Config) []settings.Option {
	return func(*settings.Config) []settings.Option {
		dir, ok := host.ExtraModule(config.Extra, "pyopen_wakeword")
		if !ok {
			return nil
		}
		t, err := library(dir)
		if err != nil {
			log.Debug().Err(err).Msg("openWakeWord's library could not be loaded to list its bundled models")
			return nil
		}
		found, err := classify(t, filepath.Join(dir, "models"))
		if err != nil {
			log.Debug().Err(err).Msg("openWakeWord's bundled models could not be listed")
			return nil
		}
		options := make([]settings.Option, 0, len(found.wake))
		for _, path := range found.wake {
			options = append(options, settings.Option{Value: path, Title: stem(path), About: "Bundled with openWakeWord"})
		}
		return options
	}
}

// resolve returns the setting's wake model file: a file on this computer, otherwise the bundled model with the same file name, for a value
// listed on another computer.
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
		return "", fmt.Errorf("There is no openWakeWord model file at %s.", model)
	}
	return "", fmt.Errorf("There is no openWakeWord model file at %s. The bundled models are %s.", model, strings.Join(names, ", "))
}

// open builds the engine on the model the setting gives, a refusal naming the setting when none is set.
func open(_ context.Context, wake *speech.Wake) (speech.Hotword, error) {
	model := wake.Setting(config.Model)
	if model == "" {
		return nil, fmt.Errorf("openWakeWord has no model file for “%s”. Give it one on its page under Listener, or pick Automatic there.", wake.Phrase)
	}
	if _, ok := wake.Speech.Packages().ExtraPython(config.Extra); !ok {
		return nil, errors.New("openWakeWord is not installed. Its page under Listener installs it.")
	}
	dir, ok := wake.Speech.Packages().ExtraModule(config.Extra, "pyopen_wakeword")
	if !ok {
		return nil, errors.New("openWakeWord is missing its Python package pyopen_wakeword. Install it again in " + place + ".")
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
	return &engine{features: f, classifier: c, threshold: wake.Sensitivity, needed: max(1, wake.Frames)}, nil
}

// Scores frames against the sensitivity as the raw threshold, firing after the confirmation frames in a row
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

// Clears the rolling buffers so audio from before a pause cannot fire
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
