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

	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/sherpa"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// voice stores model paths and inference scale parameters for a Piper voice.
type voice struct {
	model, tokens, data             string
	noiseScale, noiseW, lengthScale float64
}

// description decodes metadata from a Piper .onnx.json voice file.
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

// scaled populates voice inference scales from d or applies engine defaults.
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

// fetch downloads and unpacks a listed Piper voice archive on first use.
func fetch(ctx context.Context, job *speech.Job, name string) (voice, error) {
	row, err := listed(ctx, job, name)
	if err != nil {
		return voice{}, fmt.Errorf("Failed to fetch Piper voice %q: %s Choose a listed voice or provide a path to an .onnx file.", name,
			strs.Sentence(err.Error()))
	}
	if row.Kind != speech.KindVoice {
		return voice{}, fmt.Errorf("%s is not a Piper voice. Choose a listed voice or provide a path to an .onnx file.", name)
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

// voiceFolder finds the directory in tree containing a single .onnx model file.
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
	return "", nil, errors.New("archive contains no .onnx model file")
}

// metadata encodes a single ONNX metadata key-value entry in protobuf wire format.
func metadata(key, value string) []byte {
	entry := append([]byte{0x0a}, binary.AppendUvarint(nil, uint64(len(key)))...)
	entry = append(entry, key...)
	entry = append(entry, 0x12)
	entry = binary.AppendUvarint(entry, uint64(len(value)))
	entry = append(entry, value...)
	return append(binary.AppendUvarint([]byte{0x72}, uint64(len(entry))), entry...)
}

// tokens builds a tokens.txt table sorted by token ID from d.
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

// convert writes a sherpa-compatible voice.onnx with embedded metadata and tokens.txt into dir.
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

// settleWait is the timeout for waiting on voice files to finish writing before conversion.
const settleWait = 10 * time.Second

// settledVersions waits until all given files stabilize and returns their combined version signature.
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
			return "", fmt.Errorf("%s is still being modified; try again once the file copy completes.", paths[0])
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// adopt loads a local .onnx voice file, converting standard Piper models with their .onnx.json metadata on demand.
func adopt(ctx context.Context, job *speech.Job, model string) (voice, error) {
	sp := job.Speech
	if _, err := os.Stat(model); err != nil {
		return voice{}, err
	}
	// Key converted outputs by the stable file version signatures read before conversion.
	versions, err := settledVersions(ctx, model, model+".json")
	if err != nil {
		return voice{}, err
	}
	dir := filepath.Dir(model)
	d, err := describe(model + ".json")
	if errors.Is(err, os.ErrNotExist) {
		table, data := filepath.Join(dir, "tokens.txt"), filepath.Join(dir, "espeak-ng-data")
		if !fsx.Exists(table) {
			return voice{}, fmt.Errorf("%s is missing %s; a Piper voice requires an .onnx file alongside its .onnx.json metadata", model, filepath.Base(model)+".json")
		}
		return voice{model: model, tokens: table, data: data}.scaled(nil), nil
	}
	if err != nil {
		return voice{}, err
	}
	if d.PhonemeType != "" && d.PhonemeType != "espeak" {
		return voice{}, fmt.Errorf("%s uses %s phonemes, but only espeak-based Piper voices are supported", model, d.PhonemeType)
	}
	if len(d.PhonemeIDMap) == 0 || d.Audio.SampleRate <= 0 || d.Espeak.Voice == "" {
		return voice{}, fmt.Errorf("%s.json is missing required phoneme_id_map, sample_rate, or espeak.voice fields", model)
	}
	data, err := listed(ctx, job, espeakAsset)
	if err != nil {
		return voice{}, fmt.Errorf("Failed to fetch phonemizer data for %s: %w", model, err)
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

// options builds sherpa VoiceOptions for this voice.
func (v voice) options(threads int) sherpa.VoiceOptions {
	return sherpa.VoiceOptions{Model: v.model, Tokens: v.tokens, DataDir: v.data, NoiseScale: float32(v.noiseScale), NoiseScaleW: float32(v.noiseW),
		LengthScale: float32(v.lengthScale), Threads: threads}
}
