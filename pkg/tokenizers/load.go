package tokenizers

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"

	"github.com/lotekrelay/icebath/v2/pkg/tokenizers/sentencepiece"
	"github.com/lotekrelay/icebath/v2/pkg/tokenizers/tiktoken"
)

// Source reads one tokenizer snapshot's files.
type Source interface {
	Has(name string) bool
	Read(name string) ([]byte, error)
}

// Dir is a snapshot folder on disk.
type Dir string

func (d Dir) Has(name string) bool {
	st, err := os.Stat(filepath.Join(string(d), filepath.FromSlash(name)))
	return err == nil && !st.IsDir()
}

func (d Dir) Read(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join(string(d), filepath.FromSlash(name)))
}

// Formats lists the tokenizer files Load reads, in the order it looks for them.
const Formats = "tokenizer.json, tekken.json, tiktoken.model, a SentencePiece model (tokenizer.model, spiece.model, sentencepiece.bpe.model, " +
	"spm.model or sentencepiece.model), vocab.json with merges.txt, or vocab.txt"

// Files lists all snapshot files read by Load (any may be absent). Snapshot downloads also fetch Python modules matched by Wanted.
var Files = []string{"tokenizer.json", "tekken.json", "tiktoken.model", "tokenizer.model", "spiece.model", "sentencepiece.bpe.model",
	"spm.model", "sentencepiece.model", "vocab.json", "merges.txt", "vocab.txt", "tokenizer_config.json", "special_tokens_map.json",
	"added_tokens.json", "chat_template.jinja", "chat_template.json"}

var sentencePieceFiles = []string{"tokenizer.model", "spiece.model", "sentencepiece.bpe.model", "spm.model", "sentencepiece.model"}

// Wanted reports whether name is a tokenizer snapshot file or a top-level Python tokenizer module (tokenization*.py).
func Wanted(name string) bool {
	if slices.Contains(Files, name) {
		return true
	}
	return !strings.ContainsAny(name, `/\:`) && strings.HasPrefix(name, "tokenization") && strings.HasSuffix(name, ".py")
}

// Readable reports whether names includes a primary tokenizer file supported by Load.
func Readable(names []string) bool {
	has := func(name string) bool { return slices.Contains(names, name) }
	for _, name := range append([]string{"tokenizer.json", "tekken.json", "tiktoken.model", "vocab.txt"}, sentencePieceFiles...) {
		if has(name) {
			return true
		}
	}
	return has("vocab.json") && has("merges.txt")
}

var roles = []string{"bos", "eos", "unk", "sep", "pad", "cls", "mask"}

// Snapshot bundles a loaded tokenizer with its chat templates and BOS/EOS framing flags.
type Snapshot struct {
	Tokenizer Tokenizer
	// Templates maps template names to source text; "default" is used when no template name is specified.
	Templates map[string]string
	// AddBOS and AddEOS indicate whether framing adds start and end tokens around sequences.
	AddBOS, AddEOS bool
}

// settings stores configuration extracted from tokenizer_config.json, special_tokens_map.json, and added_tokens.json.
// Pointer fields are nil when omitted from config.
type settings struct {
	role         map[string]string
	unset        map[string]bool
	extra        []string
	added        map[int]AddedToken
	addBOS       *bool
	addEOS       *bool
	prefixSpace  bool
	extraIDs     int
	lowerCase    *bool
	keepAccents  *bool
	removeSpace  *bool
	chineseChars bool
	stripAccents *bool
	templates    map[string]string
	// module is the local Python tokenizer module path from auto_map, or "" if absent.
	module string
}

// tokenContent extracts the text string from a string or AddedToken JSON entry.
func tokenContent(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var token AddedToken
	if json.Unmarshal(raw, &token) == nil {
		return token.Content
	}
	return ""
}

// templatesOf parses chat_template (either a single string or a named list) into into.
func templatesOf(raw json.RawMessage, into map[string]string) {
	if isNull(raw) {
		return
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		into["default"] = one
		return
	}
	var named []struct {
		Name     string `json:"name"`
		Template string `json:"template"`
	}
	if json.Unmarshal(raw, &named) == nil {
		for _, t := range named {
			into[t.Name] = t.Template
		}
	}
}

// moduleOf returns the local Python module filename from auto_map.AutoTokenizer, ignoring external repo--module references.
func moduleOf(raw json.RawMessage) string {
	if isNull(raw) {
		return ""
	}
	var entries map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return ""
	}
	var refs []string
	var pair []*string
	var one string
	switch tokenizer := entries["AutoTokenizer"]; {
	case json.Unmarshal(tokenizer, &pair) == nil:
		for _, ref := range pair {
			if ref != nil {
				refs = append(refs, *ref)
			}
		}
	case json.Unmarshal(tokenizer, &one) == nil:
		refs = append(refs, one)
	}
	for _, ref := range refs {
		if strings.Contains(ref, "--") {
			continue
		}
		if module, _, ok := strings.Cut(ref, "."); ok && module != "" {
			if name := module + ".py"; Wanted(name) {
				return name
			}
		}
	}
	return ""
}

func readSettings(src Source) (*settings, error) {
	cfg := &settings{role: map[string]string{}, unset: map[string]bool{}, added: map[int]AddedToken{}, chineseChars: true,
		templates: map[string]string{}}
	seen := map[string]bool{}
	extra := func(raw json.RawMessage) {
		var list []json.RawMessage
		var named map[string]json.RawMessage
		if json.Unmarshal(raw, &list) != nil && json.Unmarshal(raw, &named) == nil {
			for _, key := range slices.Sorted(maps.Keys(named)) {
				list = append(list, named[key])
			}
		}
		for _, item := range list {
			if content := tokenContent(item); content != "" && !seen[content] {
				seen[content] = true
				cfg.extra = append(cfg.extra, content)
			}
		}
	}
	for _, name := range []string{"special_tokens_map.json", "tokenizer_config.json"} {
		if !src.Has(name) {
			continue
		}
		data, err := src.Read(name)
		if err != nil {
			return nil, err
		}
		var f map[string]json.RawMessage
		if err := json.Unmarshal(data, &f); err != nil {
			return nil, fmt.Errorf("tokenizers: %s: %w", name, err)
		}
		for _, role := range roles {
			raw, stated := f[role+"_token"]
			if content := tokenContent(raw); content != "" {
				cfg.role[role] = content
				delete(cfg.unset, role)
			} else if stated {
				delete(cfg.role, role)
				cfg.unset[role] = true
			}
		}
		extra(f["additional_special_tokens"])
		extra(f["extra_special_tokens"])
		templatesOf(f["chat_template"], cfg.templates)
		if module := moduleOf(f["auto_map"]); module != "" && src.Has(module) {
			cfg.module = module
		}
		var added map[string]AddedToken
		if err := firstErr(field(f, "added_tokens_decoder", &added), field(f, "add_bos_token", &cfg.addBOS), field(f, "add_eos_token", &cfg.addEOS),
			field(f, "add_prefix_space", &cfg.prefixSpace), field(f, "do_lower_case", &cfg.lowerCase), field(f, "extra_ids", &cfg.extraIDs),
			field(f, "tokenize_chinese_chars", &cfg.chineseChars), field(f, "strip_accents", &cfg.stripAccents),
			field(f, "keep_accents", &cfg.keepAccents), field(f, "remove_space", &cfg.removeSpace)); err != nil {
			return nil, fmt.Errorf("%w in %s", err, name)
		}
		for key, token := range added {
			id, err := strconv.Atoi(key)
			if err != nil {
				return nil, fmt.Errorf("tokenizers: %s has invalid added token ID %q", name, key)
			}
			token.ID = id
			cfg.added[id] = token
		}
	}
	if src.Has("chat_template.json") {
		data, err := src.Read("chat_template.json")
		if err != nil {
			return nil, err
		}
		var f map[string]json.RawMessage
		if err := json.Unmarshal(data, &f); err != nil {
			return nil, fmt.Errorf("tokenizers: chat_template.json: %w", err)
		}
		templatesOf(f["chat_template"], cfg.templates)
	}
	if src.Has("chat_template.jinja") {
		data, err := src.Read("chat_template.jinja")
		if err != nil {
			return nil, err
		}
		cfg.templates["default"] = string(data)
	}
	if src.Has("added_tokens.json") {
		data, err := src.Read("added_tokens.json")
		if err != nil {
			return nil, err
		}
		var ids map[string]int
		if err := json.Unmarshal(data, &ids); err != nil {
			return nil, fmt.Errorf("tokenizers: added_tokens.json: %w", err)
		}
		for content, id := range ids {
			if _, ok := cfg.added[id]; !ok {
				cfg.added[id] = AddedToken{ID: id, Content: content, Normalized: true}
			}
		}
	}
	return cfg, nil
}

// lower returns the configured lowercase flag, or byDefault when unset.
func (cfg *settings) lower(byDefault bool) bool {
	if cfg.lowerCase != nil {
		return *cfg.lowerCase
	}
	return byDefault
}

// declared returns all added tokens from settings in ID order, followed by role and extra special tokens.
func (cfg *settings) declared() []AddedToken {
	out := make([]AddedToken, 0, len(cfg.added)+len(roles)+len(cfg.extra))
	for _, id := range slices.Sorted(maps.Keys(cfg.added)) {
		out = append(out, cfg.added[id])
	}
	for _, role := range roles {
		if content := cfg.role[role]; content != "" {
			out = append(out, AddedToken{ID: -1, Content: content, Special: true})
		}
	}
	for _, content := range cfg.extra {
		out = append(out, AddedToken{ID: -1, Content: content, Special: true})
	}
	return out
}

// snapshot wraps t with templates and BOS/EOS settings.
func (cfg *settings) snapshot(t Tokenizer) *Snapshot {
	s := &Snapshot{Tokenizer: t, Templates: cfg.templates}
	if cfg.addBOS != nil {
		s.AddBOS = *cfg.addBOS
	}
	if cfg.addEOS != nil {
		s.AddEOS = *cfg.addEOS
	}
	return s
}

// declare adds tokens missing from the pipeline using their model IDs or sequential IDs starting at t.Size().
func (t *Pipeline) declare(tokens []AddedToken) error {
	var fresh []AddedToken
	known := map[string]bool{}
	next := -1
	for _, token := range tokens {
		if _, ok := t.added.byContent[token.Content]; ok || known[token.Content] || token.Content == "" {
			continue
		}
		known[token.Content] = true
		if id, ok := t.model.id(token.Content); ok {
			token.ID = id
		} else {
			if next < 0 {
				next = t.Size()
			}
			token.ID = next
			next++
		}
		fresh = append(fresh, token)
	}
	return t.added.add(fresh, t.normalizer)
}

// frame resolves BOS and EOS token IDs when add_bos_token or add_eos_token is enabled in settings.
func (cfg *settings) frame(id func(string) (int, bool)) ([]int, []int, error) {
	resolve := func(asked *bool, role string) []int {
		content := cfg.role[role]
		if asked == nil || !*asked || content == "" {
			return nil
		}
		if got, ok := id(content); ok {
			return []int{got}
		}
		return nil
	}
	return resolve(cfg.addBOS, "bos"), resolve(cfg.addEOS, "eos"), nil
}

// roles returns non-empty special token mappings by role name.
func (cfg *settings) roles() map[string]string {
	out := map[string]string{}
	for role, content := range cfg.role {
		if content != "" {
			out[role] = content
		}
	}
	return out
}

// Load reads a snapshot's tokenizer from the available tokenizer files in priority order.
func Load(src Source) (*Snapshot, error) {
	cfg, err := readSettings(src)
	if err != nil {
		return nil, err
	}
	if src.Has("tokenizer.json") {
		t, err := loadJSON(src, cfg)
		if err != nil {
			return nil, err
		}
		return cfg.snapshot(t), nil
	}
	var t Tokenizer
	switch {
	case src.Has("tekken.json"):
		t, err = loadTekken(src, cfg)
	case src.Has("tiktoken.model"):
		t, err = loadRanks(src, "tiktoken.model", cfg)
	default:
		name := ""
		for _, candidate := range sentencePieceFiles {
			if src.Has(candidate) {
				name = candidate
				break
			}
		}
		switch {
		case name != "":
			t, err = loadSentencePiece(src, name, cfg)
		case src.Has("vocab.json") && src.Has("merges.txt"):
			t, err = loadMerges(src, cfg)
		case src.Has("vocab.txt"):
			t, err = loadWordPiece(src, cfg)
		default:
			return nil, fmt.Errorf("tokenizers: snapshot has none of the supported tokenizer files (%s)", Formats)
		}
	}
	if err != nil {
		return nil, err
	}
	return cfg.snapshot(t), nil
}

// loadJSON loads tokenizer.json and merges declared tokens from settings.
func loadJSON(src Source, cfg *settings) (*Pipeline, error) {
	data, err := src.Read("tokenizer.json")
	if err != nil {
		return nil, err
	}
	t, err := FromJSON(data)
	if err != nil {
		return nil, err
	}
	t.roles = cfg.roles()
	return t, t.declare(cfg.declared())
}

// assemble builds a Pipeline from synthesized tokenizer.json parts and applies settings framing.
func assemble(cfg *settings, vocab map[string]int, parts map[string]any) (*Pipeline, error) {
	data, err := json.Marshal(parts)
	if err != nil {
		return nil, err
	}
	t, err := FromJSON(data)
	if err != nil {
		return nil, err
	}
	var present []AddedToken
	for _, token := range cfg.declared() {
		if _, ok := vocab[token.Content]; ok || token.ID >= 0 {
			present = append(present, token)
		}
	}
	if err := t.declare(present); err != nil {
		return nil, err
	}
	before, after, err := cfg.frame(t.ID)
	if err != nil {
		return nil, err
	}
	single := []templatePiece{{seq: -1, ids: before}, {seq: 0}, {seq: -1, ids: after}}
	pair := []templatePiece{{seq: -1, ids: before}, {seq: 0}, {seq: -1, ids: after}, {seq: 1, typeID: 1}, {seq: -1, ids: after, typeID: 1}}
	t.post = &postProcessor{single: single, pair: pair}
	t.roles = cfg.roles()
	return t, nil
}

type part = map[string]any

// loadWordPiece builds a WordPiece pipeline from vocab.txt and settings.
func loadWordPiece(src Source, cfg *settings) (*Pipeline, error) {
	data, err := src.Read("vocab.txt")
	if err != nil {
		return nil, err
	}
	vocab := map[string]int{}
	for i, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		vocab[strings.TrimSuffix(line, "\r")] = i
	}
	// Fall back to "[UNK]" when settings do not specify an unknown token.
	unk := cfg.role["unk"]
	if unk == "" {
		unk = "[UNK]"
	}
	return assemble(cfg, vocab, part{
		"normalizer": part{"type": "BertNormalizer", "clean_text": true, "handle_chinese_chars": cfg.chineseChars, "strip_accents": cfg.stripAccents,
			"lowercase": cfg.lower(true)},
		"pre_tokenizer": part{"type": "BertPreTokenizer"},
		"model":         part{"type": "WordPiece", "vocab": vocab, "unk_token": unk, "continuing_subword_prefix": "##", "max_input_chars_per_word": 100},
		"decoder":       part{"type": "WordPiece", "prefix": "##", "cleanup": true},
	})
}

// loadMerges builds a byte-level or character-level BPE pipeline from vocab.json and merges.txt.
func loadMerges(src Source, cfg *settings) (*Pipeline, error) {
	data, err := src.Read("vocab.json")
	if err != nil {
		return nil, err
	}
	vocab := map[string]int{}
	if err := json.Unmarshal(data, &vocab); err != nil {
		return nil, fmt.Errorf("tokenizers: vocab.json: %w", err)
	}
	if data, err = src.Read("merges.txt"); err != nil {
		return nil, err
	}
	var merges [][2]string
	wordEnds := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, "#version") {
			continue
		}
		left, right, ok := strings.Cut(line, " ")
		if !ok {
			return nil, fmt.Errorf("tokenizers: merges.txt line %q must contain two tokens", line)
		}
		wordEnds = wordEnds || strings.HasSuffix(right, "</w>")
		merges = append(merges, [2]string{left, strings.TrimSpace(right)})
	}
	model := part{"type": "BPE", "vocab": vocab, "merges": merges}
	if wordEnds {
		unk := cfg.role["unk"]
		if unk == "" {
			unk = "<unk>"
		}
		model["unk_token"], model["end_of_word_suffix"] = unk, "</w>"
		return assemble(cfg, vocab, part{
			"normalizer": part{"type": "BertNormalizer", "clean_text": true, "handle_chinese_chars": cfg.chineseChars, "strip_accents": cfg.stripAccents,
				"lowercase": cfg.lower(false)},
			"pre_tokenizer": part{"type": "BertPreTokenizer"},
			"model":         model, "decoder": part{"type": "BPEDecoder", "suffix": "</w>"},
		})
	}
	return assemble(cfg, vocab, part{"pre_tokenizer": part{"type": "ByteLevel", "add_prefix_space": cfg.prefixSpace, "use_regex": true},
		"model": model, "decoder": part{"type": "ByteLevel"}})
}

// pieceTokenizer encodes text using a SentencePiece model and an added-token matcher.
type pieceTokenizer struct {
	model   *sentencepiece.Processor
	special *matcher
	before  []int
	after   []int
	clean   func(string) string
	fixed   map[string]int
	byID    map[int]string
	role    map[string]string
}

// pieceCleaner builds a pre-normalization function from remove_space, keep_accents, and do_lower_case settings, or nil if all are unset.
func pieceCleaner(cfg *settings) func(string) string {
	if cfg.removeSpace == nil && cfg.keepAccents == nil && cfg.lowerCase == nil {
		return nil
	}
	collapse := cfg.removeSpace != nil && *cfg.removeSpace
	strip := cfg.keepAccents != nil && !*cfg.keepAccents
	lower := cfg.lower(false)
	if !collapse && !strip && !lower {
		return nil
	}
	return func(s string) string {
		if collapse {
			s = strings.Join(strings.Fields(s), " ")
			s = strings.ReplaceAll(strings.ReplaceAll(s, "``", `"`), "''", `"`)
		}
		if strip {
			s = strings.Map(func(r rune) rune {
				if norm.NFD.PropertiesString(string(r)).CCC() != 0 {
					return -1
				}
				return r
			}, norm.NFKD.String(s))
		}
		if lower {
			s = cases.Lower(language.Und).String(s)
		}
		return s
	}
}

func (t *pieceTokenizer) Encode(s string, opts Options) (*Encoding, error) {
	s = strings.ToValidUTF8(s, "�")
	out := &Encoding{}
	add := func(id int, at [2]int, special bool) {
		out.IDs, out.Offsets, out.Special = append(out.IDs, id), append(out.Offsets, at), append(out.Special, special)
	}
	if opts.Frame {
		for _, id := range t.before {
			add(id, [2]int{0, 0}, true)
		}
	}
	for _, p := range t.special.cut(newText(s), !opts.Specials) {
		at := p.spanOf(0, len(p.s))
		if p.fixed {
			add(p.id, [2]int{at.a, at.b}, p.special)
			continue
		}
		chunk := p.s
		cleaned := t.clean != nil
		if cleaned {
			chunk = t.clean(chunk)
		}
		spans, err := t.model.Encode(chunk)
		if err != nil {
			return nil, err
		}
		for _, sp := range spans {
			where := [2]int{at.a, at.b}
			if !cleaned {
				where = [2]int{at.a + sp.Start, at.a + sp.End}
			}
			add(sp.ID, where, false)
		}
	}
	if opts.Frame {
		for _, id := range t.after {
			add(id, [2]int{len(s), len(s)}, true)
		}
	}
	out.TypeIDs = make([]int, len(out.IDs))
	return out, nil
}

func (t *pieceTokenizer) Count(s string, opts Options) (int, error) {
	e, err := t.Encode(s, opts)
	if err != nil {
		return 0, err
	}
	return e.Len(), nil
}

func (t *pieceTokenizer) Decode(ids []int, skip bool) (string, error) {
	var out strings.Builder
	var run []int
	flush := func() {
		out.WriteString(t.model.Decode(run))
		run = run[:0]
	}
	for _, id := range ids {
		if content, ok := t.byID[id]; ok {
			flush()
			if !skip {
				out.WriteString(content)
			}
			continue
		}
		run = append(run, id)
	}
	flush()
	return out.String(), nil
}

func (t *pieceTokenizer) ID(token string) (int, bool) {
	if id, ok := t.fixed[token]; ok {
		return id, true
	}
	return t.model.PieceID(token)
}

func (t *pieceTokenizer) Token(id int) (string, bool) {
	if content, ok := t.byID[id]; ok {
		return content, true
	}
	p, ok := t.model.Piece(id)
	return p.Text, ok
}

func (t *pieceTokenizer) Size() int {
	size := t.model.Size()
	for id := range t.byID {
		size = max(size, id+1)
	}
	return size
}

func (t *pieceTokenizer) Roles() map[string]string { return t.role }

// loadSentencePiece loads a SentencePiece model (or falls back to tiktoken ranks if the file is rank-formatted).
func loadSentencePiece(src Source, name string, cfg *settings) (Tokenizer, error) {
	data, err := src.Read(name)
	if err != nil {
		return nil, err
	}
	model, err := sentencepiece.New(data)
	if err != nil {
		if _, rankErr := tiktoken.ParseRanks(data); rankErr == nil {
			return loadRanks(src, name, cfg)
		}
		return nil, fmt.Errorf("tokenizers: %s: %w", name, err)
	}
	t := &pieceTokenizer{model: model, special: newMatcher(), byID: map[int]string{}, role: cfg.roles(), clean: pieceCleaner(cfg)}
	fixed := map[string]int{}
	for i := 0; i < cfg.extraIDs; i++ {
		content := fmt.Sprintf("<extra_id_%d>", i)
		fixed[content] = model.Size() + cfg.extraIDs - 1 - i
		cfg.extra = append(cfg.extra, content)
	}
	t.fixed = fixed
	id := func(content string) (int, bool) {
		if id, ok := fixed[content]; ok {
			return id, true
		}
		if id, ok := model.PieceID(content); ok {
			return id, true
		}
		for _, token := range cfg.added {
			if token.Content == content {
				return token.ID, true
			}
		}
		return 0, false
	}
	for _, token := range cfg.declared() {
		if got, ok := id(token.Content); ok {
			token.ID = got
			t.special.add(token.Content, token)
			if _, piece := model.PieceID(token.Content); !piece {
				t.byID[got] = token.Content
			}
		}
	}
	for content, got := range fixed {
		t.byID[got] = content
	}
	t.before, t.after, err = cfg.frame(id)
	return t, err
}

// rankTokenizer encodes text with a tiktoken encoding, optionally chunking long character or whitespace runs.
type rankTokenizer struct {
	enc    *tiktoken.Encoding
	chunk  int
	run    int
	before []int
	after  []int
	role   map[string]string
}

// rankSpace reports whether r is whitespace according to Python's str.isspace.
func rankSpace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1C && r <= 0x1F }

// boundRuns splits s into byte ranges so no whitespace or non-whitespace run exceeds limit runes.
func boundRuns(s string, limit int) [][2]int {
	var out [][2]int
	run, start := 0, 0
	space := false
	first := true
	for i, r := range s {
		now := rankSpace(r)
		if first {
			space, first = now, false
		}
		if now != space {
			run, space = 1, now
			continue
		}
		run++
		if run > limit {
			out = append(out, [2]int{start, i})
			start, run = i, 1
		}
	}
	return append(out, [2]int{start, len(s)})
}

func (t *rankTokenizer) Encode(s string, opts Options) (*Encoding, error) {
	s = strings.ToValidUTF8(s, "�")
	out := &Encoding{}
	add := func(ids []int, spans [][2]int, shift int) {
		for i, id := range ids {
			out.IDs = append(out.IDs, id)
			out.Offsets = append(out.Offsets, [2]int{spans[i][0] + shift, spans[i][1] + shift})
			out.Special = append(out.Special, t.enc.Special(id) && opts.Specials)
		}
	}
	if opts.Frame {
		add(t.before, make([][2]int, len(t.before)), 0)
	}
	if t.chunk <= 0 && t.run <= 0 {
		ids, spans := t.enc.Spans(s, opts.Specials)
		add(ids, spans, 0)
	} else {
		runes, chunkStart := 0, 0
		for i := range s {
			if t.chunk > 0 && runes == t.chunk {
				t.encodeRuns(s[chunkStart:i], chunkStart, opts, add)
				chunkStart, runes = i, 0
			}
			runes++
		}
		t.encodeRuns(s[chunkStart:], chunkStart, opts, add)
	}
	if opts.Frame {
		spans := make([][2]int, len(t.after))
		for i := range spans {
			spans[i] = [2]int{len(s), len(s)}
		}
		add(t.after, spans, 0)
	}
	out.TypeIDs = make([]int, len(out.IDs))
	return out, nil
}

// encodeRuns encodes chunk in bounded whitespace/non-whitespace runs when t.run is positive.
func (t *rankTokenizer) encodeRuns(chunk string, shift int, opts Options, add func([]int, [][2]int, int)) {
	if t.run <= 0 {
		ids, spans := t.enc.Spans(chunk, opts.Specials)
		add(ids, spans, shift)
		return
	}
	for _, run := range boundRuns(chunk, t.run) {
		ids, spans := t.enc.Spans(chunk[run[0]:run[1]], opts.Specials)
		add(ids, spans, shift+run[0])
	}
}

func (t *rankTokenizer) Count(s string, opts Options) (int, error) {
	if t.chunk <= 0 && t.run <= 0 && !opts.Frame {
		return t.enc.Count(s, opts.Specials), nil
	}
	e, err := t.Encode(s, opts)
	if err != nil {
		return 0, err
	}
	return e.Len(), nil
}

func (t *rankTokenizer) Decode(ids []int, skip bool) (string, error) {
	if skip {
		ids = slices.DeleteFunc(slices.Clone(ids), t.enc.Special)
	}
	return t.enc.Decode(ids), nil
}

// FromEncoding wraps a tiktoken encoding as a Tokenizer without sequence framing.
func FromEncoding(enc *tiktoken.Encoding) Tokenizer {
	return &rankTokenizer{enc: enc, role: map[string]string{"eos": tiktoken.EndOfText}}
}

func (t *rankTokenizer) ID(token string) (int, bool) { return t.enc.ID(token) }
func (t *rankTokenizer) Token(id int) (string, bool) { return t.enc.Token(id) }
func (t *rankTokenizer) Size() int                   { return t.enc.Size() }
func (t *rankTokenizer) Roles() map[string]string    { return t.role }

// loadRanks loads a tiktoken rank file using the split pattern and reserved token config from the Python tokenizer module.
func loadRanks(src Source, name string, cfg *settings) (Tokenizer, error) {
	data, err := src.Read(name)
	if err != nil {
		return nil, err
	}
	ranks, err := tiktoken.ParseRanks(data)
	if err != nil {
		return nil, fmt.Errorf("%w in %s", err, name)
	}
	def, err := cfg.definition(src, name)
	if err != nil {
		return nil, err
	}
	last := len(ranks) - 1
	if def.reserved > 0 {
		last = len(ranks) + def.reserved - 1
	}
	for id := range cfg.added {
		last = max(last, id)
	}
	special := map[string]int{}
	for id := len(ranks); id <= last; id++ {
		content := fmt.Sprintf("<|reserved_token_%d|>", id)
		if token, ok := cfg.added[id]; ok {
			content = token.Content
		}
		special[content] = id
	}
	for _, token := range cfg.declared() {
		if _, ok := special[token.Content]; ok || token.ID >= 0 || def.reserved > 0 {
			continue
		}
		last++
		special[token.Content] = last
	}
	enc, err := tiktoken.New(name, def.pattern, ranks, special)
	if err != nil {
		return nil, err
	}
	t := &rankTokenizer{enc: enc, chunk: def.chunk, run: def.run, role: cfg.roles()}
	t.before, t.after, err = cfg.frame(enc.ID)
	return t, err
}
