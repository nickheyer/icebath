// Package service implements open-vocabulary local wake-word detection using sherpa-onnx.
package service

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/sherpa/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/sherpa/models"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/sherpa"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/tokenizers/sentencepiece"
)

// frame is the number of 16 kHz samples per 80 ms frame.
const frame = 1280

func Register(registry *speech.Registry) {
	registry.Register(speech.Services{Waking: []speech.Engine{{
		Name: config.Name, Aliases: []string{"sherpa-onnx", "kws", "open"}, Title: "Sherpa",
		About: "Detects any custom wake phrase locally", Rank: 2, Open: true,
		Supported: func(*speech.Speech) bool { return sherpa.Supported() },
		Installed: installed,
		Fetch:     fetch,
		New:       open,
	}}})
}

// installed reports whether the sherpa-onnx library and a compatible keyword model are available locally.
func installed(sp *speech.Speech, settings map[string]string) bool {
	if !sherpa.Supported() || !sherpa.Fetched(sp) {
		return false
	}
	if own := strings.TrimSpace(settings[config.ModelDir]); own != "" {
		return fsx.IsFile(filepath.Join(own, "tokens.txt"))
	}
	rows := models.Kept(sp, nil)
	if set := strings.TrimSpace(settings[config.Model]); set != "" {
		row, ok := speech.Find(rows, set)
		return ok && sp.Fetched(row.Asset())
	}
	return slices.ContainsFunc(rows, func(row speech.Row) bool { return sp.Fetched(row.Asset()) })
}

// fetch downloads the sherpa-onnx native library and configured keyword model archive.
func fetch(ctx context.Context, wake *speech.Wake, say func(string)) error {
	if !sherpa.Fetched(wake.Speech) {
		say("Downloading local speech engine (" + strs.Size(float64(sherpa.LibrarySize(cuda(wake)))) + ")...")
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

// cuda reports whether the profile runs the shared local speech engine on the GPU.
func cuda(wake *speech.Wake) bool {
	if cfg, err := wake.Speech.Profile(wake.Profile); err == nil {
		return cfg.GetBool(speechconfig.GPU)
	}
	return false
}

// job creates a speech.Job scoped to the wake profile for model list caching.
func job(wake *speech.Wake) (*speech.Job, error) {
	cfg, err := wake.Speech.Profile(wake.Profile)
	if err != nil {
		return nil, err
	}
	return wake.Speech.Job(cfg), nil
}

// pick resolves the keyword model directory and vocabulary from ModelDir, Model, or the first listed archive covering the wake phrase.
func pick(ctx context.Context, wake *speech.Wake, say func(string)) (string, *vocabulary, error) {
	if own := wake.Setting(config.ModelDir); own != "" {
		if !fsx.IsFile(filepath.Join(own, "tokens.txt")) {
			return "", nil, fmt.Errorf("%s is not a valid Sherpa keyword model folder (missing tokens.txt). Change %s in /settings.", own,
				config.ModelDir)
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
				return "", nil, fmt.Errorf("Keyword model %s not found because the model list could not be fetched: %w", set, err)
			}
			return "", nil, fmt.Errorf("Release %s in %s does not contain keyword model %s. Set %s in /settings to a model it lists.",
				models.Release, models.Repository, set, config.Model)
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
			return "", nil, fmt.Errorf("No keyword model is configured and the model list could not be fetched: %w", err)
		}
		return "", nil, fmt.Errorf("No keyword model is configured and release %s in %s has no models.", models.Release, models.Repository)
	}
	for _, row := range rows {
		dir, err := unpack(ctx, wake, row, say)
		if err != nil {
			return "", nil, err
		}
		words, err := read(dir)
		if err != nil {
			log.Debug().Err(err).Str("model", row.ID).Msg("Skipping unreadable keyword model")
			continue
		}
		if _, _, ok, err := words.spell(wake.Phrase); err == nil && ok {
			return dir, words, nil
		}
	}
	return "", nil, fmt.Errorf("No keyword model in release %s of %s can tokenize %q. Choose another wake phrase with /wake phrase <text>, "+
		"or set %s or %s in /settings.", models.Release, models.Repository, wake.Phrase, config.Model, config.ModelDir)
}

// unpack downloads and extracts a keyword model archive on first use and returns its model directory.
func unpack(ctx context.Context, wake *speech.Wake, row speech.Row, say func(string)) (string, error) {
	asset := row.Asset()
	if !wake.Speech.Fetched(asset) {
		step := fmt.Sprintf("Downloading keyword model %s (%s)...", row.ID, strs.Size(float64(row.Size)))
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

// modelFolder locates the directory in tree containing tokens.txt.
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
	return "", fmt.Errorf("Unpacked keyword model in %s is missing tokens.txt.", tree)
}

// part locates the .onnx file for a transducer component (name-*.onnx), preferring non-quantized weights.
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
		return "", fmt.Errorf("Sherpa keyword model in %s is missing %s.", dir, name+"-*.onnx")
	}
	slices.SortFunc(hits, func(a, b string) int { return strings.Compare(fold(a), fold(b)) })
	for _, hit := range hits {
		stated, err := sherpa.ReadModel(hit)
		if err != nil {
			log.Debug().Err(err).Str("file", hit).Msg("Failed to inspect keyword model file")
			continue
		}
		if !stated.Quantized {
			return hit, nil
		}
	}
	return hits[0], nil
}

// vocabulary tokenizes wake phrases into SentencePiece units present in tokens.txt.
type vocabulary struct {
	pieces *sentencepiece.Processor
	known  map[string]bool
	fold   func(string) string
}

// read loads bpe.model and tokens.txt from dir, inferring token casing from tokens.txt.
func read(dir string) (*vocabulary, error) {
	pieces, err := sentencepiece.Load(filepath.Join(dir, "bpe.model"))
	if err != nil {
		return nil, fmt.Errorf("Failed to load Sherpa bpe.model in %s: %w", dir, err)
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

// cleanPhrase strips leading and trailing punctuation or symbols from each word in phrase.
func cleanPhrase(phrase string) string {
	var words []string
	for _, word := range strings.Fields(phrase) {
		cleaned := strings.TrimFunc(word, func(r rune) bool {
			return unicode.IsPunct(r) || unicode.IsSymbol(r)
		})
		if cleaned != "" {
			words = append(words, cleaned)
		}
	}
	return strings.Join(words, " ")
}

// stripAllPunct removes any remaining internal punctuation or symbols, turning ASCII punctuation into word breaks.
func stripAllPunct(phrase string) string {
	var b strings.Builder
	for _, r := range phrase {
		switch {
		case unicode.IsPunct(r) || unicode.IsSymbol(r):
			if r < 128 {
				b.WriteByte(' ')
			}
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// spell tokenizes phrase and verifies every piece exists in tokens.txt, returning the first missing piece if not.
func (v *vocabulary) spell(phrase string) (pieces []string, spelled string, ok bool, err error) {
	try := func(candidate string) ([]string, string, int, error) {
		folded := v.fold(strings.TrimSpace(candidate))
		if folded == "" {
			return nil, "", -1, nil
		}
		pcs, err := v.pieces.Pieces(folded)
		if err != nil {
			return nil, folded, -1, err
		}
		missing := slices.IndexFunc(pcs, func(p string) bool { return !v.known[p] })
		return pcs, folded, missing, nil
	}
	cleaned := cleanPhrase(phrase)
	pieces, spelled, missing, err := try(cleaned)
	if err != nil {
		return nil, spelled, false, err
	}
	if len(pieces) == 0 {
		return nil, spelled, false, nil
	}
	if missing >= 0 {
		if stripped := stripAllPunct(cleaned); stripped != "" && stripped != cleaned {
			if pcs2, spelled2, missing2, err2 := try(stripped); err2 == nil && len(pcs2) > 0 && missing2 < 0 {
				return pcs2, spelled2, true, nil
			}
		}
		return []string{pieces[missing]}, spelled, false, nil
	}
	return pieces, spelled, true, nil
}

// writeKeywords tokenizes phrases into a temporary sherpa-onnx keywords file and returns its path and display-to-profile mapping.
func writeKeywords(dir, scratch string, words *vocabulary, phrases []speech.Phrase) (string, map[string]string, error) {
	temp, err := os.CreateTemp(scratch, "icebath-kws-*.txt")
	if err != nil {
		return "", nil, err
	}
	keywordsPath := temp.Name()
	cleanup := func() {
		temp.Close()
		os.Remove(keywordsPath)
	}
	newline := "\n"
	if runtime.GOOS == "windows" {
		newline = "\r\n"
	}
	owners := map[string]string{}
	seen := map[string]string{}
	var skipped []string
	for _, entry := range phrases {
		phrase := strings.TrimSpace(entry.Phrase)
		if phrase == "" {
			continue
		}
		pieces, spelled, ok, err := words.spell(phrase)
		if err != nil {
			cleanup()
			return "", nil, fmt.Errorf("Failed to tokenize wake phrase %q: %w", phrase, err)
		}
		if !ok {
			missing := ""
			if len(pieces) > 0 {
				missing = pieces[0]
			}
			log.Warn().Msgf("Keyword model in %s is missing token %q; skipping phrase %q", dir, missing, phrase)
			if missing != "" {
				skipped = append(skipped, fmt.Sprintf("%q (missing token %q)", phrase, missing))
			} else {
				skipped = append(skipped, fmt.Sprintf("%q", phrase))
			}
			continue
		}
		display := strings.ReplaceAll(spelled, " ", "_")
		if first, dup := seen[display]; dup {
			if owners[display] != entry.Profile {
				cleanup()
				return "", nil, fmt.Errorf("Wake phrases %q and %q sound the same to the keyword model. Give the profiles different wake phrases.", first, phrase)
			}
			continue
		}
		seen[display] = phrase
		owners[display] = entry.Profile
		if _, err := temp.WriteString(strings.Join(pieces, " ") + " @" + display + newline); err != nil {
			cleanup()
			return "", nil, err
		}
	}
	if err := temp.Close(); err != nil {
		os.Remove(keywordsPath)
		return "", nil, err
	}
	if len(owners) == 0 {
		os.Remove(keywordsPath)
		if len(skipped) > 0 {
			return "", nil, fmt.Errorf("Keyword model in %s cannot tokenize wake phrase %s. Choose another wake phrase with /wake phrase "+
				"<text>, or another keyword model with %s in /settings.", dir, strings.Join(skipped, ", "), config.Model)
		}
		return "", nil, fmt.Errorf("No wake phrase is configured for Sherpa. Set a wake phrase under Wake word.")
	}
	return keywordsPath, owners, nil
}

// open initializes a sherpa-onnx keyword spotter with tokenized wake phrases and configured sensitivity.
func open(ctx context.Context, wake *speech.Wake) (speech.Hotword, error) {
	// Load sherpa-onnx for the configured GPU setting, falling back to the already-loaded variant if another plugin initialized it.
	gpu := cuda(wake)
	module, err := sherpa.Load(ctx, wake.Getenv, wake.Speech, gpu)
	if other, ok := errors.AsType[*sherpa.DeviceError](err); ok {
		log.Info().Bool("gpu", other.Loaded).Msg("[Sherpa] Local speech engine is already loaded on another device, reusing it")
		module, err = sherpa.Load(ctx, wake.Getenv, wake.Speech, other.Loaded)
	}
	if err != nil {
		return nil, err
	}
	dir, words, err := pick(ctx, wake, nil)
	if err != nil {
		return nil, err
	}
	phrases := []speech.Phrase{{Profile: wake.Profile, Phrase: wake.Phrase}}
	if wake.Routing {
		phrases = append(phrases, wake.Profiles...)
	}
	keywordsPath, owners, err := writeKeywords(dir, wake.Scratch(), words, phrases)
	if err != nil {
		return nil, err
	}
	e := &engine{owners: owners, keywords: keywordsPath}
	clamped := min(1.0, max(0.0, wake.Sensitivity))
	options := sherpa.SpotterOptions{Tokens: filepath.Join(dir, "tokens.txt"), KeywordsFile: e.keywords, Threshold: 0.05 + 0.4*(1.0-clamped), Threads: 1}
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

// engine tracks matched profiles for a sherpa-onnx keyword spotter stream.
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

// Process feeds one audio frame, decodes ready results, and resets the stream on each keyword match.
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

// Reset replaces the active stream so prior audio and decoder state are cleared.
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
