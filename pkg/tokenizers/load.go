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

	"github.com/nickheyer/icebath/v2/pkg/tokenizers/sentencepiece"
	"github.com/nickheyer/icebath/v2/pkg/tokenizers/tiktoken"
)

// Reads the files of one tokenizer snapshot
type Source interface {
	Has(name string) bool
	Read(name string) ([]byte, error)
}

// A snapshot folder on disk
type Dir string

func (d Dir) Has(name string) bool {
	st, err := os.Stat(filepath.Join(string(d), filepath.FromSlash(name)))
	return err == nil && !st.IsDir()
}

func (d Dir) Read(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join(string(d), filepath.FromSlash(name)))
}

// The tokenizer files Load reads, in the order it looks for them
const Formats = "tokenizer.json, tekken.json, tiktoken.model, a SentencePiece model (tokenizer.model, spiece.model, sentencepiece.bpe.model, " +
	"spm.model or sentencepiece.model), vocab.json with merges.txt, or vocab.txt"

// Files a snapshot's tokenizer is read from, any of which may be absent: what Load reads, and what a download of a snapshot fetches
var Files = []string{"tokenizer.json", "tekken.json", "tiktoken.model", "tokenizer.model", "spiece.model", "sentencepiece.bpe.model",
	"spm.model", "sentencepiece.model", "vocab.json", "merges.txt", "vocab.txt", "tokenizer_config.json", "special_tokens_map.json",
	"added_tokens.json", "config.json", "chat_template.jinja", "chat_template.json"}

var sentencePieceFiles = []string{"tokenizer.model", "spiece.model", "sentencepiece.bpe.model", "spm.model", "sentencepiece.model"}

var roles = []string{"bos", "eos", "unk", "sep", "pad", "cls", "mask"}

// A snapshot's tokenizer with what its settings say beside it
type Snapshot struct {
	Tokenizer Tokenizer
	// Chat templates by name, "default" the one a conversation is rendered with when none is named
	Templates map[string]string
	// The tokenizer class the settings name, without its Fast
	Class string
	// The settings ask for a start token before a sequence, and an end token after it
	AddBOS, AddEOS bool
}

// The facts of tokenizer_config.json, special_tokens_map.json, added_tokens.json and config.json the loaders read
type settings struct {
	class        string
	role         map[string]string
	unset        map[string]bool
	extra        []string
	added        map[int]AddedToken
	addBOS       *bool
	addEOS       *bool
	prefixSpace  bool
	extraIDs     int
	offset       int
	lowerCase    *bool
	keepAccents  bool
	removeSpace  bool
	chineseChars bool
	stripAccents *bool
	templates    map[string]string
}

// The text of a special token entry: a plain string or an object with its content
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

// Chat templates of a tokenizer_config.json's chat_template: one template, or a list of named ones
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

func readSettings(src Source) (*settings, error) {
	cfg := &settings{role: map[string]string{}, unset: map[string]bool{}, added: map[int]AddedToken{}, chineseChars: true, removeSpace: true,
		offset: 103, templates: map[string]string{}}
	seen := map[string]bool{}
	offsets := map[string]json.RawMessage{}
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
		if !isNull(f["offset"]) {
			offsets["offset"] = f["offset"]
		}
		templatesOf(f["chat_template"], cfg.templates)
		var added map[string]AddedToken
		if err := firstErr(field(f, "tokenizer_class", &cfg.class), field(f, "added_tokens_decoder", &added), field(f, "add_bos_token", &cfg.addBOS),
			field(f, "add_eos_token", &cfg.addEOS), field(f, "add_prefix_space", &cfg.prefixSpace), field(f, "do_lower_case", &cfg.lowerCase),
			field(f, "extra_ids", &cfg.extraIDs), field(f, "tokenize_chinese_chars", &cfg.chineseChars), field(f, "strip_accents", &cfg.stripAccents),
			field(f, "keep_accents", &cfg.keepAccents), field(f, "remove_space", &cfg.removeSpace)); err != nil {
			return nil, fmt.Errorf("%w in %s", err, name)
		}
		for key, token := range added {
			id, err := strconv.Atoi(key)
			if err != nil {
				return nil, fmt.Errorf("tokenizers: %s has the invalid added token id %q", name, key)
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
	if cfg.class == "" && src.Has("config.json") {
		data, err := src.Read("config.json")
		if err != nil {
			return nil, err
		}
		var model struct {
			Class string `json:"tokenizer_class"`
			Type  string `json:"model_type"`
		}
		if err := json.Unmarshal(data, &model); err != nil {
			return nil, fmt.Errorf("tokenizers: config.json: %w", err)
		}
		if cfg.class = model.Class; cfg.class == "" {
			cfg.class = modelClasses[model.Type]
		}
	}
	cfg.class = strings.TrimSuffix(cfg.class, "Fast")
	if family, ok := families[cfg.class]; ok {
		cfg.class = family
	}
	if err := field(offsets, "offset", &cfg.offset); err != nil {
		return nil, err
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

// Names the special tokens of the tokenizer class for every role the settings neither name nor clear
func (cfg *settings) classDefaults() {
	for _, pair := range strings.Fields(classTokens[cfg.class]) {
		role, content, _ := strings.Cut(pair, "=")
		if cfg.role[role] == "" && !cfg.unset[role] {
			cfg.role[role] = content
		}
	}
}

// Whether the settings ask for lowercase text, the class's default when they do not say
func (cfg *settings) lower(byDefault bool) bool {
	if cfg.lowerCase != nil {
		return *cfg.lowerCase
	}
	return byDefault
}

// The added tokens the settings declare in id order, then the role and extra special tokens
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

// The snapshot of a tokenizer with the settings' templates, class and start and end switches
func (cfg *settings) snapshot(t Tokenizer) *Snapshot {
	s := &Snapshot{Tokenizer: t, Templates: cfg.templates, Class: cfg.class}
	if cfg.addBOS != nil {
		s.AddBOS = *cfg.addBOS
	}
	if cfg.addEOS != nil {
		s.AddEOS = *cfg.addEOS
	}
	return s
}

// Adds every declared token the pipeline lacks, under its vocabulary id or the next free one: transformers hands a config's
// added_tokens_decoder to the tokenizer's add_tokens, which numbers what it adds from the next free id whatever index the config gave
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

// The tokenizer class of each model type whose snapshot names none
var modelClasses = map[string]string{
	"bert": "BertTokenizer", "distilbert": "BertTokenizer", "electra": "BertTokenizer", "mobilebert": "BertTokenizer", "roberta": "RobertaTokenizer",
	"bart": "RobertaTokenizer", "longformer": "RobertaTokenizer", "led": "RobertaTokenizer", "mvp": "RobertaTokenizer", "xlm-roberta": "XLMRobertaTokenizer",
	"camembert": "CamembertTokenizer", "albert": "AlbertTokenizer", "deberta": "DebertaTokenizer", "deberta-v2": "DebertaV2Tokenizer",
	"big_bird": "DebertaV2Tokenizer", "clip": "CLIPTokenizer", "whisper": "WhisperTokenizer", "t5": "T5Tokenizer", "mt5": "T5Tokenizer",
	"umt5": "T5Tokenizer", "pegasus": "PegasusTokenizer", "xlnet": "XLNetTokenizer", "llama": "LlamaTokenizer", "mistral": "LlamaTokenizer",
	"gemma": "GemmaTokenizer", "gemma2": "GemmaTokenizer", "gpt2": "GPT2Tokenizer", "openai-gpt": "OpenAIGPTTokenizer", "qwen2": "Qwen2Tokenizer",
}

// Tokenizer classes that behave as another class does
var families = map[string]string{
	"DistilBertTokenizer": "BertTokenizer", "ElectraTokenizer": "BertTokenizer", "MobileBertTokenizer": "BertTokenizer", "BartTokenizer": "RobertaTokenizer",
	"LongformerTokenizer": "RobertaTokenizer", "LEDTokenizer": "RobertaTokenizer", "MvpTokenizer": "RobertaTokenizer", "BigBirdTokenizer": "DebertaV2Tokenizer",
	"MT5Tokenizer": "T5Tokenizer", "CodeLlamaTokenizer": "LlamaTokenizer",
}

// The special tokens of each tokenizer class, used for every role the settings leave unnamed
var classTokens = map[string]string{
	"BertTokenizer":       "unk=[UNK] sep=[SEP] pad=[PAD] cls=[CLS] mask=[MASK]",
	"RobertaTokenizer":    "bos=<s> eos=</s> unk=<unk> sep=</s> pad=<pad> cls=<s> mask=<mask>",
	"XLMRobertaTokenizer": "bos=<s> eos=</s> unk=<unk> sep=</s> pad=<pad> cls=<s> mask=<mask>",
	"CamembertTokenizer":  "bos=<s> eos=</s> unk=<unk> sep=</s> pad=<pad> cls=<s> mask=<mask>",
	"AlbertTokenizer":     "bos=[CLS] eos=[SEP] unk=<unk> sep=[SEP] pad=<pad> cls=[CLS] mask=[MASK]",
	"DebertaTokenizer":    "bos=[CLS] eos=[SEP] unk=[UNK] sep=[SEP] pad=[PAD] cls=[CLS] mask=[MASK]",
	"DebertaV2Tokenizer":  "bos=[CLS] eos=[SEP] unk=[UNK] sep=[SEP] pad=[PAD] cls=[CLS] mask=[MASK]",
	"XLNetTokenizer":      "bos=<s> eos=</s> unk=<unk> sep=<sep> pad=<pad> cls=<cls> mask=<mask>",
	"T5Tokenizer":         "eos=</s> unk=<unk> pad=<pad>",
	"PegasusTokenizer":    "eos=</s> unk=<unk> pad=<pad> mask=<mask_2>",
	"LlamaTokenizer":      "bos=<s> eos=</s> unk=<unk>",
	"GemmaTokenizer":      "bos=<bos> eos=<eos> unk=<unk> pad=<pad>",
	"GPT2Tokenizer":       "bos=<|endoftext|> eos=<|endoftext|> unk=<|endoftext|>",
	"WhisperTokenizer":    "bos=<|endoftext|> eos=<|endoftext|> unk=<|endoftext|>",
	"CLIPTokenizer":       "bos=<|startoftext|> eos=<|endoftext|> unk=<|endoftext|> pad=<|endoftext|>",
	"OpenAIGPTTokenizer":  "unk=<unk>",
}

// The special tokens a tokenizer class puts before and after a sequence, each a role with its usual text
type framing struct {
	before, after [][2]string
	switched      bool
}

var (
	frameCLS  = framing{before: [][2]string{{"cls", "[CLS]"}}, after: [][2]string{{"sep", "[SEP]"}}}
	frameBOS  = framing{before: [][2]string{{"cls", "<s>"}}, after: [][2]string{{"sep", "</s>"}}}
	frameEOS  = framing{after: [][2]string{{"eos", "</s>"}}}
	frameHead = framing{before: [][2]string{{"bos", "<s>"}}, switched: true}
	frames    = map[string]framing{
		"BertTokenizer": frameCLS, "AlbertTokenizer": frameCLS, "DebertaV2Tokenizer": frameCLS, "DebertaTokenizer": frameCLS,
		"RobertaTokenizer": frameBOS, "XLMRobertaTokenizer": frameBOS, "CamembertTokenizer": frameBOS,
		"CLIPTokenizer":    {before: [][2]string{{"bos", "<|startoftext|>"}}, after: [][2]string{{"eos", "<|endoftext|>"}}},
		"WhisperTokenizer": {before: [][2]string{{"", "<|startoftranscript|>"}, {"", "<|notimestamps|>"}}, after: [][2]string{{"eos", "<|endoftext|>"}}},
		"T5Tokenizer":      frameEOS, "BlenderbotTokenizer": frameEOS, "PegasusTokenizer": frameEOS,
		"XLNetTokenizer": {after: [][2]string{{"sep", "<sep>"}, {"cls", "<cls>"}}},
		"LlamaTokenizer": frameHead, "GemmaTokenizer": {before: [][2]string{{"bos", "<bos>"}}, switched: true},
	}
)

// Special ids before and after a sequence by tokenizer class, the start and end switches deciding where the class reads them
func (cfg *settings) frame(fallback framing, id func(string) (int, bool)) ([]int, []int, error) {
	f, ok := frames[cfg.class]
	if !ok {
		f = fallback
		f.switched = true
	}
	if f.switched {
		if cfg.addBOS != nil {
			f.before = nil
			if *cfg.addBOS {
				f.before = [][2]string{{"bos", "<s>"}}
			}
		}
		if cfg.addEOS != nil {
			f.after = nil
			if *cfg.addEOS {
				f.after = [][2]string{{"eos", "</s>"}}
			}
		}
	}
	resolve := func(parts [][2]string) ([]int, error) {
		var ids []int
		for _, part := range parts {
			content := cfg.role[part[0]]
			if content == "" {
				content = part[1]
			}
			got, ok := id(content)
			if !ok {
				return nil, fmt.Errorf("tokenizers: the special token %q has no id in the vocabulary", content)
			}
			ids = append(ids, got)
		}
		return ids, nil
	}
	before, err := resolve(f.before)
	if err != nil {
		return nil, nil, err
	}
	after, err := resolve(f.after)
	return before, after, err
}

// The roles of the settings with the ones the class gives
func (cfg *settings) roles() map[string]string {
	out := map[string]string{}
	for role, content := range cfg.role {
		if content != "" {
			out[role] = content
		}
	}
	return out
}

// Reads the tokenizer of a snapshot from whichever tokenizer file it ships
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
	cfg.classDefaults()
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
			return nil, fmt.Errorf("tokenizers: the snapshot ships none of the tokenizer files icebath reads, which are %s", Formats)
		}
	}
	if err != nil {
		return nil, err
	}
	return cfg.snapshot(t), nil
}

// The tokenizer.json pipeline with the tokens the settings declare added where the file lacks them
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

// A pipeline assembled from components written the way tokenizer.json writes them, framed by the class
func assemble(cfg *settings, fallback framing, vocab map[string]int, parts map[string]any) (*Pipeline, error) {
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
	before, after, err := cfg.frame(fallback, t.ID)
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

// The WordPiece tokenizer of a vocab.txt, one token a line, with the BERT text cleaning the settings select
func loadWordPiece(src Source, cfg *settings) (*Pipeline, error) {
	data, err := src.Read("vocab.txt")
	if err != nil {
		return nil, err
	}
	vocab := map[string]int{}
	for i, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		vocab[strings.TrimSuffix(line, "\r")] = i
	}
	for _, role := range [][2]string{{"unk", "[UNK]"}, {"sep", "[SEP]"}, {"pad", "[PAD]"}, {"cls", "[CLS]"}, {"mask", "[MASK]"}} {
		if cfg.role[role[0]] == "" {
			cfg.role[role[0]] = role[1]
		}
	}
	return assemble(cfg, frameCLS, vocab, part{
		"normalizer": part{"type": "BertNormalizer", "clean_text": true, "handle_chinese_chars": cfg.chineseChars, "strip_accents": cfg.stripAccents,
			"lowercase": cfg.lower(true)},
		"pre_tokenizer": part{"type": "BertPreTokenizer"},
		"model":         part{"type": "WordPiece", "vocab": vocab, "unk_token": cfg.role["unk"], "continuing_subword_prefix": "##", "max_input_chars_per_word": 100},
		"decoder":       part{"type": "WordPiece", "prefix": "##", "cleanup": true},
	})
}

const clipSplit = `<\|startoftext\|>|<\|endoftext\|>|'s|'t|'re|'ve|'m|'ll|'d|[\p{L}]+|[\p{N}]|[^\s\p{L}\p{N}]+`

const qwenSplit = `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?\p{L}+|\p{N}| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+|\s+(?!\S)|\s+`

// The byte pair tokenizer of a vocab.json and merges.txt: byte level unless the vocabulary marks word ends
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
			return nil, fmt.Errorf("tokenizers: merges.txt line %q is not two tokens", line)
		}
		wordEnds = wordEnds || strings.HasSuffix(right, "</w>")
		merges = append(merges, [2]string{left, strings.TrimSpace(right)})
	}
	model := part{"type": "BPE", "vocab": vocab, "merges": merges}
	byteLevel := part{"type": "ByteLevel", "add_prefix_space": cfg.prefixSpace, "use_regex": true}
	switch {
	case cfg.class == "CLIPTokenizer":
		if cfg.role["unk"] == "" {
			cfg.role["unk"] = "<|endoftext|>"
		}
		model["unk_token"], model["end_of_word_suffix"] = cfg.role["unk"], "</w>"
		return assemble(cfg, framing{}, vocab, part{
			"normalizer": part{"type": "Sequence", "normalizers": []part{{"type": "NFC"}, {"type": "Replace", "pattern": part{"Regex": `\s+`},
				"content": " "}, {"type": "Lowercase"}}},
			"pre_tokenizer": part{"type": "Sequence", "pretokenizers": []part{{"type": "Split", "pattern": part{"Regex": clipSplit},
				"behavior": "Removed", "invert": true}, {"type": "ByteLevel", "add_prefix_space": false, "use_regex": true}}},
			"model": model, "decoder": part{"type": "ByteLevel"},
		})
	case cfg.class == "Qwen2Tokenizer":
		return assemble(cfg, framing{}, vocab, part{
			"normalizer": part{"type": "NFC"},
			"pre_tokenizer": part{"type": "Sequence", "pretokenizers": []part{{"type": "Split", "pattern": part{"Regex": qwenSplit},
				"behavior": "Isolated", "invert": false}, {"type": "ByteLevel", "add_prefix_space": cfg.prefixSpace, "use_regex": false}}},
			"model": model, "decoder": part{"type": "ByteLevel"},
		})
	case wordEnds:
		if cfg.role["unk"] == "" {
			cfg.role["unk"] = "<unk>"
		}
		model["unk_token"], model["end_of_word_suffix"] = cfg.role["unk"], "</w>"
		return assemble(cfg, framing{}, vocab, part{
			"normalizer":    part{"type": "BertNormalizer", "clean_text": true, "handle_chinese_chars": true, "lowercase": true},
			"pre_tokenizer": part{"type": "BertPreTokenizer"},
			"model":         model, "decoder": part{"type": "BPEDecoder", "suffix": "</w>"},
		})
	}
	return assemble(cfg, framing{}, vocab, part{"pre_tokenizer": byteLevel, "model": model, "decoder": part{"type": "ByteLevel"}})
}

// Encodes with a SentencePiece model between the special tokens it cuts out of the text
type pieceTokenizer struct {
	model   *sentencepiece.Processor
	special *matcher
	before  []int
	after   []int
	offset  int
	unk     int
	clean   func(string) string
	fixed   map[string]int
	byID    map[int]string
	role    map[string]string
}

// The text cleaning ALBERT and XLNet apply before the model: spaces collapsed, quote pairs joined, accents dropped, case folded
func pieceCleaner(cfg *settings, lower bool) func(string) string {
	return func(s string) string {
		if cfg.removeSpace {
			s = strings.Join(strings.Fields(s), " ")
		}
		s = strings.ReplaceAll(strings.ReplaceAll(s, "``", `"`), "''", `"`)
		if !cfg.keepAccents {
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

// Id of a model piece moved by the class offset, the unknown piece taking its reserved id
func (t *pieceTokenizer) shifted(id int) int {
	if id == 0 && t.unk >= 0 {
		return t.unk
	}
	return id + t.offset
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
			add(t.shifted(sp.ID), where, false)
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
		if id == t.unk && t.unk >= 0 {
			run = append(run, 0)
			continue
		}
		run = append(run, id-t.offset)
	}
	flush()
	return out.String(), nil
}

func (t *pieceTokenizer) ID(token string) (int, bool) {
	if id, ok := t.fixed[token]; ok {
		return id, true
	}
	if id, ok := t.model.PieceID(token); ok {
		return t.shifted(id), true
	}
	return 0, false
}

func (t *pieceTokenizer) Token(id int) (string, bool) {
	if content, ok := t.byID[id]; ok {
		return content, true
	}
	if id == t.unk && t.unk >= 0 {
		id = 0
	} else {
		id -= t.offset
	}
	p, ok := t.model.Piece(id)
	return p.Text, ok
}

func (t *pieceTokenizer) Size() int {
	size := t.model.Size() + t.offset
	for id := range t.byID {
		size = max(size, id+1)
	}
	return size
}

func (t *pieceTokenizer) Roles() map[string]string { return t.role }

// The SentencePiece model of a snapshot. A file under that name in the tiktoken rank layout read as ranks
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
	t := &pieceTokenizer{model: model, special: newMatcher(), unk: -1, byID: map[int]string{}, role: cfg.roles()}
	fixed := map[string]int{}
	switch cfg.class {
	case "AlbertTokenizer":
		t.clean = pieceCleaner(cfg, cfg.lower(true))
	case "XLNetTokenizer":
		t.clean = pieceCleaner(cfg, cfg.lower(false))
	case "DebertaV2Tokenizer":
		if cfg.lower(false) {
			t.clean = cases.Lower(language.Und).String
		}
	case "XLMRobertaTokenizer":
		t.offset, t.unk = 1, 3
		fixed = map[string]int{"<s>": 0, "<pad>": 1, "</s>": 2, "<unk>": 3, "<mask>": model.Size() + 1}
	case "CamembertTokenizer":
		t.offset, t.unk = 4, 3
		fixed = map[string]int{"<s>NOTUSED": 0, "<pad>": 1, "</s>NOTUSED": 2, "<unk>": 3, "<unk>NOTUSED": 4, "<mask>": model.Size() + 4}
		cfg.extra = append(cfg.extra, "<s>NOTUSED", "</s>NOTUSED", "<unk>NOTUSED")
	case "PegasusTokenizer":
		t.offset = cfg.offset
		fixed = map[string]int{"<pad>": 0, "</s>": 1, "<mask_1>": 2, "<mask_2>": 3}
		cfg.extra = append(cfg.extra, "<mask_1>")
		for i := 2; i < cfg.offset; i++ {
			content := fmt.Sprintf("<unk_%d>", i)
			fixed[content] = i + 2
			cfg.extra = append(cfg.extra, content)
		}
	}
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
			return t.shifted(id), true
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
	t.before, t.after, err = cfg.frame(framing{}, id)
	return t, err
}

const (
	// The split pattern of Moonshot's tiktoken tokenizer, Han runs first
	moonshotSplit = `[\p{Han}]+` +
		`|[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}&&[^\p{Han}]]*[\p{Ll}\p{Lm}\p{Lo}\p{M}&&[^\p{Han}]]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?` +
		`|[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}&&[^\p{Han}]]+[\p{Ll}\p{Lm}\p{Lo}\p{M}&&[^\p{Han}]]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?` +
		`|\p{N}{1,3}` +
		`| ?[^\s\p{L}\p{N}]+[\r\n]*` +
		`|\s*[\r\n]+` +
		`|\s+(?!\S)` +
		`|\s+`
	// The split pattern of every other tiktoken rank file a snapshot ships
	rankSplit = `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?\p{L}+|\p{N}{1,3}| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+|\s+(?!\S)|\s+`

	moonshotReserved = 256
	moonshotChunk    = 400_000
	moonshotRun      = 25_000
)

// Encodes with a tiktoken rank file a snapshot ships, cutting the text first when its class bounds chunk and run lengths
type rankTokenizer struct {
	enc     *tiktoken.Encoding
	bounded bool
	before  []int
	after   []int
	role    map[string]string
}

func rankSpace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1C && r <= 0x1F }

// Byte ranges of s holding no run of whitespace or of anything else longer than limit runes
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
	if !t.bounded {
		ids, spans := t.enc.Spans(s, opts.Specials)
		add(ids, spans, 0)
	} else {
		runes, chunkStart := 0, 0
		for i := range s {
			if runes == moonshotChunk {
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

// Encodes one chunk run by run, as Moonshot's tokenizer does past its bounds
func (t *rankTokenizer) encodeRuns(chunk string, shift int, opts Options, add func([]int, [][2]int, int)) {
	for _, run := range boundRuns(chunk, moonshotRun) {
		ids, spans := t.enc.Spans(chunk[run[0]:run[1]], opts.Specials)
		add(ids, spans, shift+run[0])
	}
}

func (t *rankTokenizer) Count(s string, opts Options) (int, error) {
	if !t.bounded && !opts.Frame {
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

// A tokenizer of a tiktoken encoding as OpenAI's models read text: nothing put around a sequence
func FromEncoding(enc *tiktoken.Encoding) Tokenizer {
	return &rankTokenizer{enc: enc, role: map[string]string{"eos": tiktoken.EndOfText}}
}

func (t *rankTokenizer) ID(token string) (int, bool) { return t.enc.ID(token) }
func (t *rankTokenizer) Token(id int) (string, bool) { return t.enc.Token(id) }
func (t *rankTokenizer) Size() int                   { return t.enc.Size() }
func (t *rankTokenizer) Roles() map[string]string    { return t.role }

// The tiktoken rank file of a snapshot with the special tokens the settings place after its ranks
func loadRanks(src Source, name string, cfg *settings) (Tokenizer, error) {
	data, err := src.Read(name)
	if err != nil {
		return nil, err
	}
	ranks, err := tiktoken.ParseRanks(data)
	if err != nil {
		return nil, fmt.Errorf("%w in %s", err, name)
	}
	moonshot := cfg.class == "TikTokenTokenizer"
	last := len(ranks) - 1
	split := rankSplit
	if moonshot {
		last, split = len(ranks)+moonshotReserved-1, moonshotSplit
	} else {
		for id := range cfg.added {
			last = max(last, id)
		}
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
		if _, ok := special[token.Content]; ok || token.ID >= 0 || moonshot {
			continue
		}
		last++
		special[token.Content] = last
	}
	enc, err := tiktoken.New(name, split, ranks, special)
	if err != nil {
		return nil, err
	}
	t := &rankTokenizer{enc: enc, bounded: moonshot, role: cfg.roles()}
	t.before, t.after, err = cfg.frame(framing{}, enc.ID)
	return t, err
}
