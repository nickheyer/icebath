// Package service implements local Piper text-to-speech via the sherpa-onnx engine.
package service

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/piper/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/speech/sherpa"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

func Register(registry *speech.Registry) {
	p := &piper{}
	registry.Register(speech.Services{Speakers: []speech.Voice{{
		Name: config.Name, Title: "Piper", Label: "Piper (local)", About: "Local offline voices, no API key required",
		Local:      true,
		Setup:      speech.Setup{Badge: "free"},
		Ready:      func(*speech.Job) bool { return sherpa.Supported() },
		Limit:      func(*speech.Job) int { return config.DefaultLimit },
		Synthesize: p.synthesize,
		Opus:       speech.TranscodedOpus,
		Warm: func(ctx context.Context, job *speech.Job) (speech.Warmth, error) {
			_, cached, release, err := p.acquire(ctx, job)
			if release != nil {
				release()
			}
			return speech.Cached(cached), err
		},
		Release: func(context.Context, *speech.Job) error {
			if n := p.voices.Clear(); n > 0 {
				log.Info().Msg("[TTS] released " + strs.Count(n, "resident local model"))
			}
			return nil
		},
		Resident: true,
		Choices: []speech.Choices{speech.Offered(config.Voice, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
			return job.Rows(ctx, voices(job.Config.Getenv), false)
		}, func(row speech.Row) bool { return row.Kind == speech.KindVoice })},
	}}})
}

type piper struct {
	voices speech.Resident[*sherpa.Voice]
}

// resolve locates a Piper voice from an explicit .onnx path, the custom voices folder, or the downloadable catalog.
func resolve(ctx context.Context, job *speech.Job, name string) (voice, error) {
	if candidate := fsx.ExpandHome(name); strings.EqualFold(filepath.Ext(candidate), ".onnx") && fsx.Exists(candidate) {
		return adopt(ctx, job, candidate)
	}
	folder := job.Config.GetPath(config.VoicesDir)
	if local := filepath.Join(folder, name+".onnx"); fsx.Exists(local) {
		return adopt(ctx, job, local)
	}
	log.Info().Msgf("[Piper] Preparing voice '%s' (first use downloads it)", name)
	return fetch(ctx, job, name)
}

// acquire resolves and loads the configured Piper voice into sherpa-onnx with any configured scale overrides, returning a release callback.
func (p *piper) acquire(ctx context.Context, job *speech.Job) (*sherpa.Voice, bool, func(), error) {
	if !sherpa.Supported() {
		return nil, false, nil, speech.Absent("Piper is unsupported on this platform. Choose another service in Settings › Voice › Text to speech.")
	}
	name, err := job.Choose(ctx, config.Voice, voices(job.Config.Getenv), fitting(job), "Piper voice")
	if err != nil {
		return nil, false, nil, err
	}
	files, err := resolve(ctx, job, name)
	if err != nil {
		return nil, false, nil, err
	}
	// Apply configured inference scale overrides when explicitly set.
	for key, scale := range map[string]*float64{config.LengthScale: &files.lengthScale, config.NoiseScale: &files.noiseScale, config.NoiseWScale: &files.noiseW} {
		if job.Config.Present(key) {
			*scale = job.Float(key)
		}
	}
	gpu := job.Config.GetBool(speechconfig.GPU)
	key := fmt.Sprintf("%s::cuda=%t::scales=%g,%g,%g", files.model, gpu, files.lengthScale, files.noiseScale, files.noiseW)
	return p.voices.Acquire(ctx, key, func(loadCtx context.Context) (*sherpa.Voice, error) {
		log.Info().Msg("[Piper] Loading voice: " + files.model)
		// One process loads the engine once. When something else loaded it for the other device, the voice speaks on that device.
		engine, err := sherpa.Load(loadCtx, job.Config.Getenv, job.Speech, gpu)
		if other, ok := errors.AsType[*sherpa.DeviceError](err); ok {
			log.Info().Bool("gpu", other.Loaded).Msg("[Piper] Local speech engine is already loaded on another device, reusing it")
			engine, err = sherpa.Load(loadCtx, job.Config.Getenv, job.Speech, other.Loaded)
		}
		if err != nil {
			return nil, err
		}
		v, err := engine.NewVoice(files.options(min(runtime.NumCPU(), 4)))
		if err == nil {
			log.Info().Msg("[Piper] Voice loaded")
		}
		return v, err
	})
}

// shape normalizes samples when requested, applies volume scaling, and clips to [-1, 1].
func shape(samples []float32, normalize bool, volume float64) []float32 {
	scale := float32(volume)
	if normalize {
		var peak float32
		for _, s := range samples {
			peak = max(peak, float32(math.Abs(float64(s))))
		}
		if peak < 1e-8 {
			scale = 0
		} else {
			scale /= peak
		}
	}
	out := make([]float32, len(samples))
	for i, s := range samples {
		out[i] = min(max(s*scale, -1), 1)
	}
	return out
}

// pcm16 encodes float32 audio samples as 16-bit little-endian PCM.
func pcm16(samples []float32) []byte {
	out := make([]byte, 2*len(samples))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(int16(math.Round(float64(min(max(s, -1), 1))*32767))))
	}
	return out
}

// synthesize writes speech audio to a WAV file and transcodes it to request.Path.
func (p *piper) synthesize(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
	v, _, release, err := p.acquire(ctx, job)
	if err != nil {
		return "", err
	}
	defer release()
	speed, _ := job.Speed(request, "")
	samples, rate, err := v.Speak(request.Text, job.Config.GetInt(config.SpeakerID), float32(speed))
	if err != nil {
		return "", err
	}
	samples = shape(samples, job.Config.GetBool(config.Normalize), job.Float(config.Volume))
	wav := speech.WAVPath(request.Path)
	if err := os.WriteFile(wav, speech.WAV(pcm16(samples), rate, 1, 2), 0o666); err != nil {
		return "", err
	}
	return job.FromWAV(ctx, wav, request.Path)
}
