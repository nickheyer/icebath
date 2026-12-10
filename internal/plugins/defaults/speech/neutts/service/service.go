// Package service runs NeuTTS voice cloning in a short-lived Python helper process so the model unloads after each synthesis.
package service

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/neutts/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// samples embeds the default reference audio and transcript used when no custom sample is configured.
//
//go:embed samples/sample.wav samples/sample.txt
var samples embed.FS

// script runs NeuTTS synthesis in Python and writes a 24 kHz WAV file.
const script = `import argparse
import struct
import sys
from pathlib import Path


def _write_wav(path, samples, sample_rate=24000):
    import numpy as np
    if not isinstance(samples, np.ndarray):
        samples = np.array(samples, dtype=np.float32)
    pcm = (np.clip(samples.flatten(), -1.0, 1.0) * 32767).astype(np.int16)
    data_size = len(pcm) * 2
    with open(path, "wb") as f:
        f.write(b"RIFF" + struct.pack("<I", 36 + data_size) + b"WAVEfmt ")
        f.write(struct.pack("<IHHIIHH", 16, 1, 1, sample_rate, sample_rate * 2, 2, 16))
        f.write(b"data" + struct.pack("<I", data_size) + pcm.tobytes())


def main():
    parser = argparse.ArgumentParser(description="NeuTTS synthesis helper")
    parser.add_argument("--text", required=True, help="Text to synthesize")
    parser.add_argument("--out", required=True, help="Output WAV path")
    parser.add_argument("--ref-audio", required=True, help="Reference voice audio path")
    parser.add_argument("--ref-text", required=True, help="Reference voice transcript path")
    parser.add_argument("--model", required=True, help="HuggingFace backbone model repo")
    parser.add_argument("--device", default="cpu", help="Device (cpu/cuda/mps)")
    args = parser.parse_args()
    ref_audio = Path(args.ref_audio).expanduser()
    ref_text_path = Path(args.ref_text).expanduser()
    if not ref_audio.exists():
        print(f"Error: reference audio not found: {ref_audio}", file=sys.stderr)
        sys.exit(1)
    if not ref_text_path.exists():
        print(f"Error: reference text not found: {ref_text_path}", file=sys.stderr)
        sys.exit(1)
    ref_text = ref_text_path.read_text(encoding="utf-8-sig").strip()
    try:
        from neutts import NeuTTS
    except ImportError:
        print("Error: NeuTTS is not installed. Install it in Settings › Voice › Text to speech › NeuTTS.", file=sys.stderr)
        sys.exit(1)
    if os.environ.get("ESPEAK_DATA_PATH"):
        os.environ["ESPEAK_DATA_PATH"] = short_espeak_data(os.environ["ESPEAK_DATA_PATH"])
        from phonemizer.backend.espeak.wrapper import EspeakWrapper
        if hasattr(EspeakWrapper, "set_data_path"):
            EspeakWrapper.set_data_path(os.environ["ESPEAK_DATA_PATH"])
    try:
        tts = NeuTTS(
            backbone_repo=args.model,
            backbone_device="gpu" if args.device == "cuda" else args.device,
            codec_device=args.device)
    except Exception as exc:
        if type(exc).__name__ != "GatedRepoError":
            raise
        import inspect
        codec = inspect.signature(NeuTTS.__init__).parameters.get("codec_repo")
        repos = [args.model]
        if codec is not None and isinstance(codec.default, str) and codec.default:
            repos.append(codec.default)
        pages = " and ".join(f"https://huggingface.co/{repo}" for repo in repos)
        print(f"Error: Hugging Face serves {' and '.join(repos)} only to signed in accounts. Accept their terms at {pages}, then set HF_TOKEN "
              f"to a token from that account.", file=sys.stderr)
        sys.exit(1)
    wav = tts.infer(args.text, tts.encode_reference(str(ref_audio)), ref_text)
    out_path = Path(args.out)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    try:
        import soundfile as sf
        sf.write(str(out_path), wav, 24000)
    except ImportError:
        _write_wav(str(out_path), wav, 24000)
    print(f"OK: {out_path}", file=sys.stderr)


main()
`

// deadline is the timeout for a single synthesis run.
const deadline = 120 * time.Second

func Register(registry *speech.Registry) {
	registry.Register(speech.Services{Speakers: []speech.Voice{{
		Name: config.Name, Title: "NeuTTS", Label: "NeuTTS (local)", About: "Clones a voice from an audio sample locally",
		Local:      true,
		Ready:      func(job *speech.Job) bool { return job.Provisioned(config.Extra) },
		Limit:      func(*speech.Job) int { return config.DefaultLimit },
		Synthesize: synthesize,
		Opus:       speech.TranscodedOpus,
		Setup:      speech.Setup{Extra: config.Extra, Programs: []string{"espeak-ng"}},
		Choices: []speech.Choices{speech.Offered(config.Model, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
			return job.Rows(ctx, models(job), false)
		}, nil)},
	}}})
}

// writeSample copies the bundled reference sample to the profile cache if missing or outdated.
func writeSample(job *speech.Job) error {
	dir := filepath.Join(job.Config.ProfileDir(job.Config.Profile()), config.SampleFolder)
	for _, name := range []string{"sample.wav", "sample.txt"} {
		data, err := samples.ReadFile("samples/" + name)
		if err != nil {
			return err
		}
		target := filepath.Join(dir, name)
		if existing, err := os.ReadFile(target); err == nil && bytes.Equal(existing, data) {
			continue
		}
		if err := fsx.Write(target, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func synthesize(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
	if !job.Provisioned(config.Extra) {
		return "", speech.Absent("NeuTTS is not installed. Install it in Settings › Voice › Text to speech › NeuTTS. Also requires espeak-ng.")
	}
	if err := writeSample(job); err != nil {
		return "", err
	}
	backbone, err := model(ctx, job)
	if err != nil {
		return "", err
	}
	wav := speech.WAVPath(request.Path)
	args := []string{"-c", "import os\n" + speech.ShortEspeak + script, "--text", request.Text, "--out", wav,
		"--ref-audio", job.Config.GetPath(config.RefAudio), "--ref-text", job.Config.GetPath(config.RefText),
		"--model", backbone, "--device", job.Text(config.Device, config.DefaultDevice)}
	_, stderr, code, err := job.Helper(ctx, config.Extra, args, deadline)
	if err != nil {
		return "", err
	}
	if code != 0 {
		var lines []string
		for _, line := range strings.Split(strings.ReplaceAll(strings.TrimSpace(stderr), "\r\n", "\n"), "\n") {
			if !strings.HasPrefix(line, "OK:") {
				lines = append(lines, line)
			}
		}
		detail := strings.Join(lines, "\n")
		if detail == "" {
			detail = "unknown error"
		}
		return "", errors.New("NeuTTS synthesis failed: " + detail)
	}
	return job.FromWAV(ctx, wav, request.Path)
}
