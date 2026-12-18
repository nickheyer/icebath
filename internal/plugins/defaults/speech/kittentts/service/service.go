// Package service runs local KittenTTS synthesis in a managed Python worker.
package service

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/kittentts/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// script is the Python worker that loads KittenTTS and renders 24 kHz WAV files.
const script = `import json, os, sys
proto = os.fdopen(os.dup(1), "w", encoding="utf-8")
os.dup2(2, 1)
sys.stdout = sys.stderr
def reply(obj):
    proto.write(json.dumps(obj) + "\n")
    proto.flush()
spec = json.loads(sys.stdin.readline())
try:
    from kittentts import KittenTTS
    import espeakng_loader
    from phonemizer.backend.espeak.wrapper import EspeakWrapper
    EspeakWrapper.set_data_path(short_espeak_data(espeakng_loader.get_data_path()))
    model = KittenTTS(spec["model_name"])
except BaseException as exc:
    reply({"error": str(exc), "type": type(exc).__name__})
    sys.exit(0)
voices = getattr(model, "available_voices", None)
reply({"ok": True, "voices": [str(v) for v in voices] if isinstance(voices, (list, tuple)) else None})
for line in sys.stdin:
    req = json.loads(line)
    try:
        audio = model.generate(req["text"], voice=req["voice"], speed=req["speed"], clean_text=req["clean_text"])
        import soundfile as sf
        sf.write(req["wav_path"], audio, 24000)
        reply({"ok": True})
    except BaseException as exc:
        reply({"error": str(exc), "type": type(exc).__name__})
`

func Register(registry *speech.Registry) {
	k := &kitten{}
	registry.Register(speech.Services{Speakers: []speech.Voice{{
		Name: config.Name, Title: "KittenTTS", Label: "KittenTTS (local)", About: "A small voice model on this computer, no API key needed",
		Local:      true,
		Ready:      func(job *speech.Job) bool { return job.Provisioned(config.Extra) },
		Limit:      func(*speech.Job) int { return config.DefaultLimit },
		Synthesize: k.synthesize,
		Opus:       speech.TranscodedOpus,
		Warm: func(ctx context.Context, job *speech.Job) (speech.Warmth, error) {
			_, _, cached, release, err := k.acquire(ctx, job)
			if release != nil {
				release()
			}
			return speech.Cached(cached), err
		},
		Release: func(context.Context, *speech.Job) error {
			if n := k.models.Clear(); n > 0 {
				log.Info().Msg("[TTS] released " + strs.Count(n, "resident local model"))
			}
			return nil
		},
		Resident: true,
		Setup:    speech.Setup{Extra: config.Extra, Badge: "free"},
		Choices: []speech.Choices{
			speech.Offered(config.Model, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
				return job.Rows(ctx, models(job.Config.Getenv), false)
			}, nil),
			speech.Offered(config.Voice, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
				name, err := model(ctx, job)
				if err != nil {
					return nil, err
				}
				return voices(ctx, job, name)
			}, nil),
		},
	}}})
}

type kitten struct {
	models speech.Resident[*speech.Worker]
}

// answer represents a response from the KittenTTS Python worker.
type answer struct {
	OK     bool     `json:"ok"`
	Error  string   `json:"error"`
	Type   string   `json:"type"`
	Voices []string `json:"voices"`
}

func (a answer) err() error {
	if a.Error == "" {
		return nil
	}
	return speech.Raised(a.Type, a.Error)
}

// acquire returns the active Python worker, model name, cache hit status, and a release callback keeping the worker alive during use.
func (k *kitten) acquire(ctx context.Context, job *speech.Job) (*speech.Worker, string, bool, func(), error) {
	if !job.Provisioned(config.Extra) {
		return nil, "", false, nil, speech.Absent("KittenTTS is not installed. Install it in Settings › Voice › Text to speech › KittenTTS.")
	}
	name, err := model(ctx, job)
	if err != nil {
		return nil, "", false, nil, err
	}
	w, cached, release, err := k.models.Acquire(ctx, name, func(loadCtx context.Context) (*speech.Worker, error) {
		log.Info().Msg("[KittenTTS] Loading model: " + name)
		w, err := job.Worker(config.Extra, "import os\n"+speech.ShortEspeak+script, nil)
		if err != nil {
			return nil, err
		}
		var verdict answer
		if err := w.Ask(loadCtx, map[string]any{"model_name": name}, &verdict); err != nil {
			w.Close()
			return nil, err
		}
		if err := verdict.err(); err != nil {
			w.Close()
			return nil, err
		}
		if len(verdict.Voices) > 0 {
			job.Learn(config.Name, name, func(learned *speech.Row) { learned.Voices = verdict.Voices })
		}
		log.Info().Msg("[KittenTTS] Model loaded successfully")
		return w, nil
	})
	return w, name, cached, release, err
}

// synthesize renders speech to a 24 kHz WAV file and converts it to request.Path.
func (k *kitten) synthesize(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
	w, name, _, release, err := k.acquire(ctx, job)
	if err != nil {
		return "", err
	}
	defer release()
	spoken, err := voice(ctx, job, request, name)
	if err != nil {
		return "", err
	}
	speed, _ := job.Speed(request, config.Speed)
	wav := speech.WAVPath(request.Path)
	var reply answer
	if err := w.Ask(ctx, map[string]any{"text": request.Text, "wav_path": wav, "voice": spoken, "speed": speed,
		"clean_text": job.Config.GetBool(config.CleanText)}, &reply); err != nil {
		k.models.Evict(name, w)
		return "", err
	}
	if err := reply.err(); err != nil {
		return "", err
	}
	return job.FromWAV(ctx, wav, request.Path)
}
