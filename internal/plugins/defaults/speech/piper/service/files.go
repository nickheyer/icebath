package service

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/sherpa"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// voice has one voice's model files and synthesis scales
type voice struct {
	model, tokens, data             string
	noiseScale, noiseW, lengthScale float64
}

// description has the fields that this plugin reads in a Piper voice description
type description struct {
	Audio struct {
		SampleRate int `json:"sample_rate"`
	} `json:"audio"`
	Espeak struct {
		Voice string `json:"voice"`
	} `json:"espeak"`
	Inference struct {
		NoiseScale  *float64 `json:"noise_scale"`
		LengthScale *float64 `json:"length_scale"`
		NoiseW      *float64 `json:"noise_w"`
	} `json:"inference"`
	PhonemeType  string           `json:"phoneme_type"`
	PhonemeIDMap map[string][]int `json:"phoneme_id_map"`
	NumSpeakers  int              `json:"num_speakers"`
	Language     struct {
		NameNative string `json:"name_native"`
	} `json:"language"`
}

func describe(path string) (*description, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var d description
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, fmt.Errorf("%s is not a Piper voice description: %w", path, err)
	}
	return &d, nil
}

// scaled returns the voice with the scales that its description recommends, the engine's defaults where the description does not state one
func (v voice) scaled(d *description) voice {
	v.noiseScale, v.noiseW, v.lengthScale = 0.667, 0.8, 1.0
	if d == nil {
		return v
	}
	if d.Inference.NoiseScale != nil {
		v.noiseScale = *d.Inference.NoiseScale
	}
	if d.Inference.NoiseW != nil {
		v.noiseW = *d.Inference.NoiseW
	}
	if d.Inference.LengthScale != nil {
		v.lengthScale = *d.Inference.LengthScale
	}
	return v
}

// fetch returns a listed voice's files, downloaded on first use through the job profile's proxy and authorities. The voice's folder is the
// unpacked archive's folder with the single model file.
func fetch(ctx context.Context, job *speech.Job, name string) (voice, error) {
	row, err := listed(ctx, job, name)
	if err != nil {
		return voice{}, fmt.Errorf("Piper voice %q can't be fetched: %s Pick a listed voice, or give an .onnx voice file's path.", name,
			strs.Sentence(err.Error()))
	}
	if row.Kind != speech.KindVoice {
		return voice{}, fmt.Errorf("%s is not a Piper voice. Pick a listed voice, or give an .onnx voice file's path.", name)
	}
	archive := asset(row)
	tree, err := job.Speech.Tree(ctx, job.Config.Getenv, archive)
	if err != nil {
		return voice{}, err
	}
	dir, models, err := voiceFolder(tree)
	if err != nil {
		return voice{}, fmt.Errorf("voice archive %s: %w", archive.Name, err)
	}
	v := voice{model: models[0], tokens: filepath.Join(dir, "tokens.txt"), data: filepath.Join(dir, "espeak-ng-data")}
	d, err := describe(models[0] + ".json")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return voice{}, err
	}
	return v.scaled(d), nil
}

// voiceFolder returns the unpacked voice archive's folder with the single model file: the tree itself, otherwise its first such folder in
// name order.
func voiceFolder(tree string) (string, []string, error) {
	candidates := []string{tree}
	if entries, err := os.ReadDir(tree); err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				candidates = append(candidates, filepath.Join(tree, entry.Name()))
			}
		}
	}
	for _, dir := range candidates {
		models, _ := filepath.Glob(filepath.Join(dir, "*.onnx"))
		switch len(models) {
		case 0:
			continue
		case 1:
			return dir, models, nil
		default:
			return "", nil, fmt.Errorf("%s has %d model files, expected one", dir, len(models))
		}
	}
	return "", nil, errors.New("it has no model file")
}

// metadata returns one ONNX model metadata entry in protobuf wire form
func metadata(key, value string) []byte {
	entry := append([]byte{0x0a}, binary.AppendUvarint(nil, uint64(len(key)))...)
	entry = append(entry, key...)
	entry = append(entry, 0x12)
	entry = binary.AppendUvarint(entry, uint64(len(value)))
	entry = append(entry, value...)
	return append(binary.AppendUvarint([]byte{0x72}, uint64(len(entry))), entry...)
}

// tokens returns a voice's token table, one symbol and its first id per line in id order
func tokens(d *description) []byte {
	type row struct {
		symbol string
		id     int
	}
	rows := make([]row, 0, len(d.PhonemeIDMap))
	for symbol, ids := range d.PhonemeIDMap {
		if len(ids) > 0 {
			rows = append(rows, row{symbol, ids[0]})
		}
	}
	slices.SortFunc(rows, func(a, b row) int { return a.id - b.id })
	var out strings.Builder
	for _, r := range rows {
		out.WriteString(r.symbol + " " + strconv.Itoa(r.id) + "\n")
	}
	return []byte(out.String())
}

// Writes the engine's form of a voice Piper published as a model with a description beside it
func convert(model string, d *description, dir string) error {
	src, err := os.Open(model)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.Create(filepath.Join(dir, "voice.onnx"))
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if err == nil {
		for _, kv := range [][2]string{{"model_type", sherpa.VoiceType}, {"comment", "piper"}, {"language", d.Language.NameNative}, {"voice", d.Espeak.Voice},
			{"has_espeak", "1"}, {"n_speakers", strconv.Itoa(max(d.NumSpeakers, 1))}, {"sample_rate", strconv.Itoa(d.Audio.SampleRate)}} {
			if _, err = dst.Write(metadata(kv[0], kv[1])); err != nil {
				break
			}
		}
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "tokens.txt"), tokens(d), 0o644)
}

// settleWait is the time limit for a voice's files to settle before it is converted
const settleWait = 10 * time.Second

// settledVersions returns the files' versions at the paths (fsx.Settled), joined, after all files are settled: a file changed a moment ago
// can change again without a new version, so data saved under its version is read only after it settled. It returns an error when the
// files keep changing or the context ends
func settledVersions(ctx context.Context, paths ...string) (string, error) {
	deadline := time.Now().Add(settleWait)
	for {
		joined, settled := "", true
		for _, path := range paths {
			version, still := fsx.Settled(path)
			joined, settled = joined+version+"|", settled && still
		}
		if settled {
			return joined, nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("%s keeps changing, so the voice is not converted yet. Try again once it is in place.", paths[0])
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// adopt returns the voice for a model file you already have: a Piper voice with its .onnx.json, or a voice already converted for the
// engine. The phonemizer data is fetched through the job profile's proxy and authorities
func adopt(ctx context.Context, job *speech.Job, model string) (voice, error) {
	sp := job.Speech
	if _, err := os.Stat(model); err != nil {
		return voice{}, err
	}
	// The voice converted from them is kept under the versions of the model and its description, taken before either is read
	versions, err := settledVersions(ctx, model, model+".json")
	if err != nil {
		return voice{}, err
	}
	dir := filepath.Dir(model)
	d, err := describe(model + ".json")
	if errors.Is(err, os.ErrNotExist) {
		table, data := filepath.Join(dir, "tokens.txt"), filepath.Join(dir, "espeak-ng-data")
		if !fsx.Exists(table) {
			return voice{}, fmt.Errorf("%s has no %s beside it, a Piper voice is an .onnx file with its .onnx.json", model, filepath.Base(model)+".json")
		}
		return voice{model: model, tokens: table, data: data}.scaled(nil), nil
	}
	if err != nil {
		return voice{}, err
	}
	if d.PhonemeType != "" && d.PhonemeType != "espeak" {
		return voice{}, fmt.Errorf("%s uses %s phonemes, the speech engine runs Piper voices built on espeak phonemes", model, d.PhonemeType)
	}
	if len(d.PhonemeIDMap) == 0 || d.Audio.SampleRate <= 0 || d.Espeak.Voice == "" {
		return voice{}, fmt.Errorf("%s.json lacks a Piper voice's phoneme table, sample rate or espeak voice", model)
	}
	data, err := listed(ctx, job, espeakAsset)
	if err != nil {
		return voice{}, fmt.Errorf("The phonemizer data for %s can't be fetched: %w", model, err)
	}
	espeak, err := sp.Tree(ctx, job.Config.Getenv, asset(data))
	if err != nil {
		return voice{}, err
	}
	abs, err := filepath.Abs(model)
	if err != nil {
		return voice{}, err
	}
	sum := sha256.Sum256([]byte(abs + "|" + versions))
	converted := filepath.Join(sp.Assets(), "piper-voices", hex.EncodeToString(sum[:12]))
	v := voice{model: filepath.Join(converted, "voice.onnx"), tokens: filepath.Join(converted, "tokens.txt"), data: filepath.Join(espeak, "espeak-ng-data")}
	if fsx.Exists(v.tokens) {
		return v.scaled(d), nil
	}
	if err := os.MkdirAll(filepath.Dir(converted), 0o755); err != nil {
		return voice{}, err
	}
	staging, err := os.MkdirTemp(filepath.Dir(converted), "convert.*.part")
	if err != nil {
		return voice{}, err
	}
	defer os.RemoveAll(staging)
	if err := convert(model, d, staging); err != nil {
		return voice{}, err
	}
	if err := os.Rename(staging, converted); err != nil {
		if !fsx.Exists(v.tokens) {
			return voice{}, err
		}
	}
	return v.scaled(d), nil
}

// options returns the voice's engine options at its scales
func (v voice) options(threads int) sherpa.VoiceOptions {
	return sherpa.VoiceOptions{Model: v.model, Tokens: v.tokens, DataDir: v.data, NoiseScale: float32(v.noiseScale), NoiseScaleW: float32(v.noiseW),
		LengthScale: float32(v.lengthScale), Threads: threads}
}
