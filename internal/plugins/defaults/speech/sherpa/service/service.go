// The open vocabulary wake engine: the native speech engine's keyword spotter, listening for every enrolled profile's wake phrase
package service

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/rs/zerolog/log"

	piperconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/piper/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/sherpa/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/sherpa/models"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/sherpa"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tokenizers/sentencepiece"
)

// Samples of one frame the engine scores, 80 ms at 16 kHz
const frame = 1280

func Register(registry *speech.Registry) {
	registry.Register(speech.Services{Waking: []speech.Engine{{
		Name: config.Name, Aliases: []string{"sherpa-onnx", "kws", "open"}, Title: "Sherpa",
		About: "Hears any phrase you choose, on this computer", Rank: 2, Open: true,
		Supported: func(*speech.Speech) bool { return sherpa.Supported() },
		Installed: installed,
		Fetch:     fetch,
		New:       open,
	}}})
}

// installed reports whether the engine's library and a keyword model are on this computer: the model folder set, otherwise the model
// archive set, otherwise any archive of the kept model list.
func installed(sp *speech.Speech, settings map[string]string) bool {
	if !sherpa.Supported() || !sherpa.Fetched(sp) {
		return false
	}
	if own := strings.TrimSpace(settings[config.ModelDir]); own != "" {
		return fsx.IsFile(filepath.Join(own, "tokens.txt"))
	}
	rows := models.Kept(sp.Local())
	if set := strings.TrimSpace(settings[config.Model]); set != "" {
		row, ok := speech.Find(rows, set)
		return ok && sp.Fetched(row.Asset())
	}
	return slices.ContainsFunc(rows, func(row speech.Row) bool { return sp.Fetched(row.Asset()) })
}

// fetch downloads the engine's library for the device in the profile's Piper setting, the same build that listening loads. Then
// it downloads the keyword model that the settings pick, unless a model folder is set.
func fetch(ctx context.Context, wake *speech.Wake, say func(string)) error {
	if !sherpa.Fetched(wake.Speech) {
		say("Downloading this computer's speech engine, " + strs.Size(float64(sherpa.LibrarySize(cuda(wake)))) + "...")
		if err := sherpa.Fetch(ctx, wake.Getenv, wake.Speech, cuda(wake)); err != nil {
			return err
		}
	}
	if wake.Setting(config.ModelDir) != "" {
		return nil
	}
	_, _, err := pick(ctx, wake, say)
	return err
}

// cuda reports whether the profile's Piper setting runs the speech engine on the GPU, which every user of the engine follows.
func cuda(wake *speech.Wake) bool {
	if cfg, err := wake.Speech.Profile(wake.Profile); err == nil {
		return cfg.GetBool(piperconfig.CUDA)
	}
	return false
}

// job returns a speech job for the wake settings' profile, so the model list is saved in that profile's cache folder.
func job(wake *speech.Wake) (*speech.Job, error) {
	cfg, err := wake.Speech.Profile(wake.Profile)
	if err != nil {
		return nil, err
	}
	return wake.Speech.Job(cfg), nil
}

// pick returns the settings' keyword model folder with its vocabulary, fetched on first use: the folder set, otherwise the archive set,
// otherwise the first archive in the release's list with a vocabulary that spells the wake phrase.
func pick(ctx context.Context, wake *speech.Wake, say func(string)) (string, *vocabulary, error) {
	if own := wake.Setting(config.ModelDir); own != "" {
		if !fsx.IsFile(filepath.Join(own, "tokens.txt")) {
			return "", nil, fmt.Errorf("%s is not a Sherpa keyword model folder, because it has no tokens.txt. Fix Folder on Sherpa's page under Listener.", own)
		}
		words, err := read(own)
		return own, words, err
	}
	j, err := job(wake)
	if err != nil {
		return "", nil, err
	}
	rows, err := j.Rows(ctx, models.List(wake.Getenv), false)
	if set := wake.Setting(config.Model); set != "" {
		row, ok := speech.Find(rows, set)
		if !ok {
			if err != nil {
				return "", nil, fmt.Errorf("The keyword model %s could not be found, because the list of keyword models could not be read: %w", set, err)
			}
			return "", nil, fmt.Errorf("The %s release of %s does not list the keyword model %s. Pick a listed model in Model on Sherpa's page under Listener.",
				models.Release, models.Repository, set)
		}
		dir, err := unpack(ctx, wake, row, say)
		if err != nil {
			return "", nil, err
		}
		words, err := read(dir)
		return dir, words, err
	}
	if len(rows) == 0 {
		if err != nil {
			return "", nil, fmt.Errorf("No keyword model is set, and the list of keyword models could not be read: %w", err)
		}
		return "", nil, fmt.Errorf("No keyword model is set, and the %s release of %s does not list any.", models.Release, models.Repository)
	}
	for _, row := range rows {
		dir, err := unpack(ctx, wake, row, say)
		if err != nil {
			return "", nil, err
		}
		words, err := read(dir)
		if err != nil {
			log.Debug().Err(err).Str("model", row.ID).Msg("A keyword model was skipped because its files could not be read")
			continue
		}
		if _, _, ok, err := words.spell(wake.Phrase); err == nil && ok {
			return dir, words, nil
		}
	}
	return "", nil, fmt.Errorf("None of the keyword models that the %s release of %s lists can spell “%s”. Pick another wake phrase, or set Model "+
		"or Folder on Sherpa's page under Listener.", models.Release, models.Repository, wake.Phrase)
}

// unpack returns a listed archive's model folder. The archive is downloaded and unpacked on first use.
func unpack(ctx context.Context, wake *speech.Wake, row speech.Row, say func(string)) (string, error) {
	asset := row.Asset()
	if !wake.Speech.Fetched(asset) {
		step := fmt.Sprintf("Downloading the keyword model %s, %s...", row.ID, strs.Size(float64(row.Size)))
		if say != nil {
			say(step)
		} else {
			log.Info().Msg(step)
		}
	}
	tree, err := wake.Speech.Tree(ctx, wake.Getenv, asset)
	if err != nil {
		return "", err
	}
	return modelFolder(tree)
}

// modelFolder returns the unpacked model archive's folder with the model's token table: the tree itself, otherwise its first such folder in
// name order.
func modelFolder(tree string) (string, error) {
	if fsx.IsFile(filepath.Join(tree, "tokens.txt")) {
		return tree, nil
	}
	entries, err := os.ReadDir(tree)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if dir := filepath.Join(tree, entry.Name()); entry.IsDir() && fsx.IsFile(filepath.Join(dir, "tokens.txt")) {
			return dir, nil
		}
	}
	return "", fmt.Errorf("The keyword model unpacked in %s has no tokens.txt.", tree)
}

// part returns a transducer part's file, using the archive's file names for its parts: the first name-*.onnx in name order with weights
// that are not stored as 8 bit integers, otherwise the first such file. Names are folded on Windows.
func part(dir, name string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	fold := func(s string) string { return s }
	if runtime.GOOS == "windows" {
		fold = strings.ToLower
	}
	prefix, suffix := fold(name+"-"), fold(".onnx")
	var hits []string
	for _, entry := range entries {
		if n := fold(entry.Name()); len(n) > len(prefix)+len(suffix) && strings.HasPrefix(n, prefix) && strings.HasSuffix(n, suffix) {
			hits = append(hits, filepath.Join(dir, entry.Name()))
		}
	}
	if len(hits) == 0 {
		return "", fmt.Errorf("The Sherpa keyword model in %s has no %s file.", dir, name+"-*.onnx")
	}
	slices.SortFunc(hits, func(a, b string) int { return strings.Compare(fold(a), fold(b)) })
	for _, hit := range hits {
		stated, err := sherpa.ReadModel(hit)
		if err != nil {
			log.Debug().Err(err).Str("file", hit).Msg("A keyword model file could not be read")
			continue
		}
		if !stated.Quantized {
			return hit, nil
		}
	}
	return hits[0], nil
}

// vocabulary spells phrases in a keyword model's pieces.
type vocabulary struct {
	pieces *sentencepiece.Processor
	known  map[string]bool
	fold   func(string) string
}

// read loads a model folder's spelling model and token table. The token table decides the case that phrases are spelled in: upper case
// when more of its tokens have upper case letters than lower case ones, lower case when the reverse, otherwise as written.
func read(dir string) (*vocabulary, error) {
	pieces, err := sentencepiece.Load(filepath.Join(dir, "bpe.model"))
	if err != nil {
		return nil, fmt.Errorf("Sherpa's spelling model in %s can't be read: %w", dir, err)
	}
	f, err := os.Open(filepath.Join(dir, "tokens.txt"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	words := &vocabulary{pieces: pieces, known: map[string]bool{}, fold: func(s string) string { return s }}
	upper, lower := 0, 0
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) != 2 {
			continue
		}
		words.known[fields[0]] = true
		switch {
		case strings.IndexFunc(fields[0], unicode.IsUpper) >= 0:
			upper++
		case strings.IndexFunc(fields[0], unicode.IsLower) >= 0:
			lower++
		}
	}
	if err := lines.Err(); err != nil {
		return nil, err
	}
	switch {
	case upper > lower:
		words.fold = strings.ToUpper
	case lower > upper:
		words.fold = strings.ToLower
	}
	return words, nil
}

// spell returns the phrase in the model's pieces and the phrase as spelled, ok false with the first piece the token table lacks.
func (v *vocabulary) spell(phrase string) (pieces []string, spelled string, ok bool, err error) {
	spelled = v.fold(strings.TrimSpace(phrase))
	pieces, err = v.pieces.Pieces(spelled)
	if err != nil {
		return nil, spelled, false, err
	}
	if missing := slices.IndexFunc(pieces, func(p string) bool { return !v.known[p] }); missing >= 0 {
		return []string{pieces[missing]}, spelled, false, nil
	}
	return pieces, spelled, true, nil
}

// open builds the spotter: each phrase spelled in the model's pieces into a keywords file under its display name, the threshold from the
// sensitivity.
func open(ctx context.Context, wake *speech.Wake) (speech.Hotword, error) {
	// This process's engine for the device in the profile's Piper setting, because every engine user follows that setting. When
	// Piper already loaded the other build here, this process keeps that build
	gpu := cuda(wake)
	module, err := sherpa.Load(ctx, wake.Getenv, wake.Speech, gpu)
	if err != nil && strings.Contains(err.Error(), "already runs on the") {
		module, err = sherpa.Load(ctx, wake.Getenv, wake.Speech, !gpu)
	}
	if err != nil {
		return nil, err
	}
	dir, words, err := pick(ctx, wake, nil)
	if err != nil {
		return nil, err
	}
	var phrases []string
	owners := map[string]string{}
	add := func(phrase, profile string) {
		if phrase = strings.TrimSpace(phrase); phrase != "" {
			if _, ok := owners[phrase]; !ok {
				owners[phrase] = profile
				phrases = append(phrases, phrase)
			}
		}
	}
	add(wake.Phrase, wake.Profile)
	if wake.Routing {
		for _, enrolled := range wake.Profiles {
			add(enrolled.Phrase, enrolled.Profile)
		}
	}
	temp, err := os.CreateTemp(wake.Scratch(), "icebath-kws-*.txt")
	if err != nil {
		return nil, err
	}
	newline := "\n"
	if runtime.GOOS == "windows" {
		newline = "\r\n"
	}
	e := &engine{owners: map[string]string{}, keywords: temp.Name()}
	for _, phrase := range phrases {
		pieces, spelled, ok, err := words.spell(phrase)
		if err != nil {
			temp.Close()
			os.Remove(e.keywords)
			return nil, fmt.Errorf("Sherpa can't spell the phrase “%s”: %w", phrase, err)
		}
		if !ok {
			log.Warn().Msgf("The keyword model in %s has no token %s, so the phrase “%s” is skipped", dir, pieces[0], phrase)
			continue
		}
		display := strings.ReplaceAll(spelled, " ", "_")
		e.owners[display] = owners[phrase]
		if _, err := temp.WriteString(strings.Join(pieces, " ") + " @" + display + newline); err != nil {
			temp.Close()
			os.Remove(e.keywords)
			return nil, err
		}
	}
	if err := temp.Close(); err != nil {
		os.Remove(e.keywords)
		return nil, err
	}
	options := sherpa.SpotterOptions{Tokens: filepath.Join(dir, "tokens.txt"), KeywordsFile: e.keywords, Threshold: 0.05 + 0.4*wake.Sensitivity, Threads: 1}
	for name, into := range map[string]*string{"encoder": &options.Encoder, "decoder": &options.Decoder, "joiner": &options.Joiner} {
		if *into, err = part(dir, name); err != nil {
			os.Remove(e.keywords)
			return nil, err
		}
	}
	if e.spotter, err = module.NewSpotter(options); err != nil {
		os.Remove(e.keywords)
		return nil, err
	}
	e.stream = e.spotter.Stream()
	return e, nil
}

// engine runs the spotter over one stream and knows each phrase's profile
type engine struct {
	spotter  *sherpa.Spotter
	stream   *sherpa.Stream
	owners   map[string]string
	keywords string
	mu       sync.Mutex
	matched  bool
	phrase   string
	profile  string
}

func (e *engine) FrameLength() int { return frame }

// Feeds one frame and drains every ready decode, the stream reset after each keyword so one utterance fires once
func (e *engine) Process(samples []int16) (bool, error) {
	floats := make([]float32, len(samples))
	for i, v := range samples {
		floats[i] = float32(v) / 32768
	}
	e.stream.Accept(speech.WakeRate, floats)
	fired := false
	for e.spotter.Ready(e.stream) {
		e.spotter.Decode(e.stream)
		if display := e.spotter.Keyword(e.stream); display != "" {
			fired = true
			e.mu.Lock()
			e.matched, e.phrase, e.profile = true, strings.ToLower(strings.ReplaceAll(display, "_", " ")), e.owners[display]
			e.mu.Unlock()
			e.spotter.Reset(e.stream)
		}
	}
	return fired, nil
}

func (e *engine) LastMatch() (string, string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.phrase, e.profile, e.matched
}

// A new stream, so audio and decoder state from before a pause cannot fire
func (e *engine) Reset() error {
	e.stream.Close()
	e.stream = e.spotter.Stream()
	return nil
}

func (e *engine) Close() {
	e.stream.Close()
	e.spotter.Close()
	os.Remove(e.keywords)
}
