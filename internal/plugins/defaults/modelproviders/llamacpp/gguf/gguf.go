// What a model file in the GGUF format says of itself: its metadata and the sizes of its tensors, read from its header alone and summed
// across the parts of a split model, and the facts the local models are priced and launched by
package gguf

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Magic bytes every GGUF file starts with
var magic = []byte("GGUF")

var (
	// Suffix of a part of a split model, such as -00001-of-00003.gguf, with its number and the count of parts
	SplitPart  = regexp.MustCompile(`-([0-9]{5})-of-([0-9]{5})\.gguf$`)
	partSuffix = regexp.MustCompile(`-[0-9]{5}-of-[0-9]{5}$`)
	ffnWeight  = regexp.MustCompile(`^blk\.([0-9]+)\.ffn_.*\.weight`)
	ssmConv    = regexp.MustCompile(`^blk\.([0-9]+)\.ssm_conv1d\.weight`)
	quantName  = regexp.MustCompile(`(?i)(?:^|[-_.])((?:UD-)?(?:I?Q[0-9]+_[0-9A-Z_]+|Q[0-9]+_[0-9]|BF16|F16|F32|MXFP4(?:_MOE)?|TQ[0-9]_[0-9]))(?:$|[-.])`)
)

// Tensors each architecture reads row by row from the file as it needs them rather than loading, and the size past which that pays
var lazyTensors = map[string][]string{"qwen4exp": {"per_layer_token_embd.weight"}, "gemma4": {"per_layer_token_embd.weight"}}

const lazyFloor = int64(4) << 30

// Bytes and elements of one block of each ggml tensor type, by its id
var typeSizes = map[uint32][2]int64{
	0: {4, 1}, 1: {2, 1}, 2: {18, 32}, 3: {20, 32}, 6: {22, 32}, 7: {24, 32},
	8: {34, 32}, 9: {36, 32}, 10: {84, 256}, 11: {110, 256}, 12: {144, 256},
	13: {176, 256}, 14: {210, 256}, 15: {292, 256}, 16: {66, 256},
	17: {74, 256}, 18: {98, 256}, 19: {50, 256}, 20: {18, 32},
	21: {110, 256}, 22: {82, 256}, 23: {136, 256}, 24: {1, 1}, 25: {2, 1},
	26: {4, 1}, 27: {8, 1}, 28: {8, 1}, 29: {56, 256}, 30: {2, 1},
	39: {17, 32}, 40: {36, 64}, 41: {18, 128}, 42: {18, 64},
}

// Value types of the metadata
const (
	typeString = 8
	typeArray  = 9
)

// Count of the items of a long array of the metadata, such as the tokens of the vocabulary, which are read past rather than kept
type Many int64

// Arrays longer than this keep their count alone
const keptItems = 4096

// Model id of a file's stem, the suffix of a split part taken off
func ModelID(stem string) string {
	return partSuffix.ReplaceAllString(stem, "")
}

// Model id of a model file
func ModelOf(path string) string {
	return ModelID(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
}

// What the header of a model holds: its metadata in file order and the totals of its tensor table, a split's from every part that reads
type Header struct {
	Path     string
	Version  uint32
	Metadata map[string]any
	Keys     []string
	Tensors  int64
	// Bytes of every tensor, of the token embedding table, of the feed forward weights of each block, of each tensor read on demand where the
	// architecture does, and the blocks that keep a recurrent state
	TensorBytes, EmbeddingBytes int64
	FFN                         map[int]int64
	Lazy                        map[string]int64
	Recurrent                   map[int]bool
}

// Reads a model's header, summed across the parts of a split from the first part's metadata. A part past the first that does not read is
// left out
func Read(path string) (*Header, error) {
	parts := Parts(path)
	if parts == nil {
		return readPart(path)
	}
	first, err := readPart(parts[0])
	if err != nil {
		return nil, err
	}
	out := &Header{Path: path, Version: first.Version, Metadata: first.Metadata, Keys: first.Keys, FFN: map[int]int64{},
		Lazy: map[string]int64{}, Recurrent: map[int]bool{}}
	add := func(h *Header) {
		out.Tensors = satAdd(out.Tensors, h.Tensors)
		out.TensorBytes = satAdd(out.TensorBytes, h.TensorBytes)
		out.EmbeddingBytes = satAdd(out.EmbeddingBytes, h.EmbeddingBytes)
		for block, n := range h.FFN {
			out.FFN[block] = satAdd(out.FFN[block], n)
		}
		for name, n := range h.Lazy {
			out.Lazy[name] = n
		}
		for block := range h.Recurrent {
			out.Recurrent[block] = true
		}
	}
	add(first)
	for _, part := range parts[1:] {
		if h, err := readPart(part); err == nil {
			add(h)
		}
	}
	return out, nil
}

// Every part on disk of the split the path is a part of, the first first. nil unless the path is a part and another is there
func Parts(path string) []string {
	name := filepath.Base(path)
	m := SplitPart.FindStringSubmatchIndex(name)
	if m == nil {
		return nil
	}
	stem := name[:m[0]]
	total, err := strconv.Atoi(name[m[4]:m[5]])
	if err != nil {
		return nil
	}
	dir := filepath.Dir(path)
	var parts []string
	for i := 1; i <= total; i++ {
		part := filepath.Join(dir, fmt.Sprintf("%s-%05d-of-%05d.gguf", stem, i, total))
		if info, err := os.Stat(part); err == nil && info.Mode().IsRegular() {
			parts = append(parts, part)
		}
	}
	if len(parts) > 1 {
		return parts
	}
	return nil
}

// Every part a split needs, whether on disk or not, the first first. The path alone for a model of one file
func Wanted(path string) []string {
	name := filepath.Base(path)
	m := SplitPart.FindStringSubmatchIndex(name)
	if m == nil {
		return []string{path}
	}
	total, err := strconv.Atoi(name[m[4]:m[5]])
	if err != nil || total < 1 {
		return []string{path}
	}
	out := make([]string, total)
	for i := range out {
		out[i] = filepath.Join(filepath.Dir(path), fmt.Sprintf("%s-%05d-of-%05d.gguf", name[:m[0]], i+1, total))
	}
	return out
}

// A file that is no GGUF model or stops before its header ends
var ErrNotModel = errors.New("not a whole GGUF model")

// Sequential reader of one file, failing as a header cut short
type reader struct {
	r    *bufio.Reader
	path string
}

func (g *reader) exact(n int64) ([]byte, error) {
	if n < 0 || n > 1<<30 {
		return nil, fmt.Errorf("%s: %w: a value of %d bytes", filepath.Base(g.path), ErrNotModel, n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(g.r, b); err != nil {
		return nil, fmt.Errorf("%s: %w: it ends inside its header", filepath.Base(g.path), ErrNotModel)
	}
	return b, nil
}

func (g *reader) u32() (uint32, error) {
	b, err := g.exact(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

func (g *reader) u64() (uint64, error) {
	b, err := g.exact(8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b), nil
}

func (g *reader) text() (string, error) {
	n, err := g.u64()
	if err != nil {
		return "", err
	}
	b, err := g.exact(int64(min(n, math.MaxInt64)))
	if err != nil {
		return "", err
	}
	return strings.ToValidUTF8(string(b), "�"), nil
}

// Bytes of a scalar of each type id
var scalarSizes = map[uint32]int64{0: 1, 1: 1, 2: 2, 3: 2, 4: 4, 5: 4, 6: 4, 7: 1, 10: 8, 11: 8, 12: 8}

// One value of the type, ints as int64, an unsigned one past int64 as uint64, floats as float64; a long array as its count
func (g *reader) value(kind uint32) (any, error) {
	switch kind {
	case typeString:
		return g.text()
	case typeArray:
		item, err := g.u32()
		if err != nil {
			return nil, err
		}
		n, err := g.u64()
		if err != nil {
			return nil, err
		}
		if n > keptItems {
			for i := uint64(0); i < n; i++ {
				if err := g.skip(item); err != nil {
					return nil, err
				}
			}
			return Many(min(n, math.MaxInt64)), nil
		}
		out := make([]any, 0, n)
		for i := uint64(0); i < n; i++ {
			v, err := g.value(item)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
	size, ok := scalarSizes[kind]
	if !ok {
		return nil, fmt.Errorf("%s: %w: a value of unknown type %d", filepath.Base(g.path), ErrNotModel, kind)
	}
	b, err := g.exact(size)
	if err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	switch kind {
	case 0:
		return int64(b[0]), nil
	case 1:
		return int64(int8(b[0])), nil
	case 2:
		return int64(le.Uint16(b)), nil
	case 3:
		return int64(int16(le.Uint16(b))), nil
	case 4:
		return int64(le.Uint32(b)), nil
	case 5:
		return int64(int32(le.Uint32(b))), nil
	case 6:
		return float64(math.Float32frombits(le.Uint32(b))), nil
	case 7:
		return b[0] != 0, nil
	case 10:
		if u := le.Uint64(b); u > math.MaxInt64 {
			return u, nil
		}
		return int64(le.Uint64(b)), nil
	case 11:
		return int64(le.Uint64(b)), nil
	}
	return math.Float64frombits(le.Uint64(b)), nil
}

// Reads past one value of the type
func (g *reader) skip(kind uint32) error {
	switch kind {
	case typeString:
		n, err := g.u64()
		if err != nil {
			return err
		}
		if _, err := g.r.Discard(int(min(n, math.MaxInt32))); err != nil {
			return fmt.Errorf("%s: %w: it ends inside its header", filepath.Base(g.path), ErrNotModel)
		}
		return nil
	case typeArray:
		item, err := g.u32()
		if err != nil {
			return err
		}
		n, err := g.u64()
		if err != nil {
			return err
		}
		for i := uint64(0); i < n; i++ {
			if err := g.skip(item); err != nil {
				return err
			}
		}
		return nil
	}
	size, ok := scalarSizes[kind]
	if !ok {
		return fmt.Errorf("%s: %w: a value of unknown type %d", filepath.Base(g.path), ErrNotModel, kind)
	}
	_, err := g.exact(size)
	return err
}

// The header of one file: its metadata and its own tensor table
func readPart(path string) (*Header, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	g := &reader{r: bufio.NewReaderSize(f, 1<<20), path: path}
	head, err := g.exact(4)
	if err != nil || !bytes.Equal(head, magic) {
		return nil, fmt.Errorf("%s: %w: it does not start as one", filepath.Base(path), ErrNotModel)
	}
	version, err := g.u32()
	if err != nil {
		return nil, err
	}
	tensors, err := g.u64()
	if err != nil {
		return nil, err
	}
	pairs, err := g.u64()
	if err != nil {
		return nil, err
	}
	h := &Header{Path: path, Version: version, Metadata: map[string]any{}, Tensors: int64(min(tensors, math.MaxInt64)), FFN: map[int]int64{},
		Lazy: map[string]int64{}, Recurrent: map[int]bool{}}
	for i := uint64(0); i < pairs; i++ {
		key, err := g.text()
		if err != nil {
			return nil, err
		}
		kind, err := g.u32()
		if err != nil {
			return nil, err
		}
		v, err := g.value(kind)
		if err != nil {
			return nil, err
		}
		if _, seen := h.Metadata[key]; !seen {
			h.Keys = append(h.Keys, key)
		}
		h.Metadata[key] = v
	}
	lazy := map[string]bool{}
	for _, names := range lazyTensors {
		for _, name := range names {
			lazy[name] = true
		}
	}
	for i := uint64(0); i < tensors; i++ {
		name, err := g.text()
		if err != nil {
			return nil, err
		}
		dims, err := g.u32()
		if err != nil {
			return nil, err
		}
		raw, err := g.exact(8 * int64(dims))
		if err != nil {
			return nil, err
		}
		kind, err := g.u32()
		if err != nil {
			return nil, err
		}
		if _, err := g.exact(8); err != nil {
			return nil, err
		}
		size, ok := typeSizes[kind]
		if !ok {
			return nil, fmt.Errorf("%s: %w: a tensor of unknown type %d", filepath.Base(path), ErrNotModel, kind)
		}
		elems := int64(1)
		for d := range int(dims) {
			elems = satMul(elems, int64(min(binary.LittleEndian.Uint64(raw[8*d:]), math.MaxInt64)))
		}
		n := satMul(elems/size[1], size[0])
		h.TensorBytes = satAdd(h.TensorBytes, n)
		switch {
		case name == "token_embd.weight":
			h.EmbeddingBytes = n
		case ffnWeight.MatchString(name):
			block := blockOf(ffnWeight.FindStringSubmatch(name)[1])
			h.FFN[block] = satAdd(h.FFN[block], n)
		case lazy[name]:
			h.Lazy[name] = n
		case ssmConv.MatchString(name):
			h.Recurrent[blockOf(ssmConv.FindStringSubmatch(name)[1])] = true
		}
	}
	return h, nil
}

func blockOf(digits string) int {
	n, err := strconv.Atoi(digits)
	if err != nil {
		return math.MaxInt
	}
	return n
}

// Sum and product held at the largest int64, so a damaged table prices huge rather than wrapping
func satAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func satMul(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

// Whole number of a metadata value, 0 when it is none
func whole(v any) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case uint64:
		return math.MaxInt64
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return 0
		}
		return int64(t)
	case bool:
		if t {
			return 1
		}
	case Many:
		return int64(t)
	}
	return 0
}

// The kind of network the model is, such as llama or qwen3
func (h *Header) Architecture() string {
	s, _ := h.Metadata["general.architecture"].(string)
	return s
}

// The string a metadata key holds, empty when it is none
func (h *Header) Text(key string) string {
	s, _ := h.Metadata[key].(string)
	return s
}

func (h *Header) arch(suffix string) any {
	return h.Metadata[h.Architecture()+"."+suffix]
}

// Blocks, trained context, width, sliding window and experts of the model, 0 where its metadata says none
func (h *Header) Layers() int64        { return whole(h.arch("block_count")) }
func (h *Header) Trained() int64       { return whole(h.arch("context_length")) }
func (h *Header) Width() int64         { return whole(h.arch("embedding_length")) }
func (h *Header) SlidingWindow() int64 { return whole(h.arch("attention.sliding_window")) }
func (h *Header) Experts() int64       { return whole(h.arch("expert_count")) }

// Every Nth layer is full attention in hybrid models, 0 when the model says none
func (h *Header) FullAttentionInterval() int64 { return whole(h.arch("full_attention_interval")) }

// Key and value sizes of the sliding window layers when they differ from the others, 0 when the model says none
func (h *Header) KeyLengthSWA() int64   { return whole(h.arch("attention.key_length_swa")) }
func (h *Header) ValueLengthSWA() int64 { return whole(h.arch("attention.value_length_swa")) }

// Bytes the model reads on demand rather than loading, where its architecture does
func (h *Header) LazyBytes() int64 {
	var total int64
	for name, n := range h.Lazy {
		if slices.Contains(lazyTensors[h.Architecture()], name) && n > lazyFloor {
			total = satAdd(total, n)
		}
	}
	return total
}

// RecurrentStateBytes returns the bytes of one sequence's recurrent state across the blocks with recurrent state. It returns 0 when the
// model has no state space layers.
func (h *Header) RecurrentStateBytes() int64 {
	inner, state := whole(h.arch("ssm.inner_size")), whole(h.arch("ssm.state_size"))
	if len(h.Recurrent) == 0 || inner == 0 || state == 0 {
		return 0
	}
	groups, kernel := whole(h.arch("ssm.group_count")), whole(h.arch("ssm.conv_kernel"))
	conv := inner + 2*groups*state
	return int64(len(h.Recurrent)) * 4 * (inner*state + max(0, kernel-1)*conv)
}

// Per layer sliding window flags the model lists, nil when it lists none
func (h *Header) SlidingWindowPattern() []int64 {
	list, ok := h.arch("attention.sliding_window_pattern").([]any)
	if !ok {
		return nil
	}
	out := make([]int64, len(list))
	for i, v := range list {
		out[i] = whole(v)
	}
	return out
}

// Period of the sliding window layers the model gives as one number, 0 when it gives none
func (h *Header) SlidingWindowPeriod() int64 {
	if n, ok := h.arch("attention.sliding_window_pattern").(int64); ok {
		return n
	}
	return 0
}

// Attention heads, the most of any layer where the model lists one for each
func (h *Header) Heads() int64 {
	if list, ok := h.arch("attention.head_count").([]any); ok {
		var most int64
		for _, v := range list {
			most = max(most, whole(v))
		}
		return most
	}
	return whole(h.arch("attention.head_count"))
}

// Key and value heads of each layer, 0 marking a recurrent or linear one
func (h *Header) KVHeads() []int64 {
	if list, ok := h.arch("attention.head_count_kv").([]any); ok {
		out := make([]int64, len(list))
		for i, v := range list {
			out[i] = whole(v)
		}
		return out
	}
	scalar, interval := whole(h.arch("attention.head_count_kv")), h.FullAttentionInterval()
	out := make([]int64, max(0, h.Layers()))
	for i := range out {
		if interval <= 1 || int64(i+1)%interval == 0 {
			out[i] = scalar
		}
	}
	return out
}

// Size of one key of a head, otherwise the width over the heads. Of one value, otherwise the key's
func (h *Header) KeyLength() int64 {
	if n := whole(h.arch("attention.key_length")); n > 0 {
		return n
	}
	if heads := h.Heads(); heads > 0 {
		return h.Width() / heads
	}
	return 0
}

func (h *Header) ValueLength() int64 {
	if n := whole(h.arch("attention.value_length")); n > 0 {
		return n
	}
	return h.KeyLength()
}

// Tokens of the vocabulary: its size where the model says it, otherwise the count of its tokens
func (h *Header) Vocab() int64 {
	if n := whole(h.arch("vocab_size")); n > 0 {
		return n
	}
	switch tokens := h.Metadata["tokenizer.ggml.tokens"].(type) {
	case Many:
		return int64(tokens)
	case []any:
		return int64(len(tokens))
	}
	return 0
}

// Keys of the server's presets the sampling metadata of a model sets
var samplingKeys = map[string]string{"temp": "temp", "temperature": "temp", "top_p": "top-p", "top_k": "top-k", "min_p": "min-p",
	"repeat_penalty": "repeat-penalty", "presence_penalty": "presence-penalty"}

// One sampling default the model's makers recommend
type Setting struct {
	Key, Value string
}

// The defaults of sampling the model's makers recommend, from its general.sampling keys in file order, as the server's preset keys
func (h *Header) Sampling() []Setting {
	var out []Setting
	for _, key := range h.Keys {
		rest, ok := strings.CutPrefix(key, "general.sampling.")
		if !ok {
			continue
		}
		name, known := samplingKeys[rest]
		if !known || slices.ContainsFunc(out, func(s Setting) bool { return s.Key == name }) {
			continue
		}
		var f float64
		switch t := h.Metadata[key].(type) {
		case int64:
			f = float64(t)
		case float64:
			f = t
		case bool:
			if t {
				f = 1
			}
		default:
			continue
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			continue
		}
		f = math.Round(f*10000) / 10000
		out = append(out, Setting{Key: name, Value: strconv.FormatFloat(f, 'f', -1, 64)})
	}
	return out
}

// What a model file says of itself, as the screens and the provider show it
type Facts struct {
	ID           string
	Name         string
	Architecture string
	// Quantization its file name gives, such as Q4_K_M, empty when it gives none
	Quant string
	// Tokens it was trained to take in at once, its blocks, experts and vocabulary
	Trained, Layers, Experts, Vocab int64
	// Bytes of its weights
	Weights int64
	// Its chat template, and whether that template takes tools and lets the model think before it answers
	Template      string
	Tools, Thinks bool
	// A projector of images for it, so it sees them, read from a file of the projector beside it
	Projector bool
}

// What the header says of the model
func (h *Header) Facts() Facts {
	id := ModelOf(h.Path)
	template := h.Text("tokenizer.chat_template")
	f := Facts{ID: id, Name: h.Text("general.name"), Architecture: h.Architecture(), Trained: h.Trained(), Layers: h.Layers(),
		Experts: h.Experts(), Vocab: h.Vocab(), Weights: h.TensorBytes, Template: template}
	if m := quantName.FindStringSubmatch(filepath.Base(h.Path)); m != nil {
		f.Quant = strings.ToUpper(m[1])
	}
	f.Tools, f.Thinks = TakesTools(template), Thinks(template)
	return f
}

// Whether a chat template hands the model the tools it may call
func TakesTools(template string) bool {
	return strings.Contains(template, "tools") || strings.Contains(template, "tool_call")
}

// Whether a chat template lets the model think before it answers: a block of thought, a switch of thinking, a field of reasoning, an effort,
// or the channels of gpt-oss
func Thinks(template string) bool {
	return strings.Contains(template, "<think>") || strings.Contains(template, "enable_thinking") ||
		strings.Contains(template, "reasoning_content") || strings.Contains(template, "reasoning_effort") ||
		strings.Contains(template, "<|channel|>")
}

// The efforts a chat template that reads reasoning_effort takes, as gpt-oss's does. None for one that reads no effort
func Efforts(template string) []string {
	if !strings.Contains(template, "reasoning_effort") {
		return nil
	}
	return []string{"low", "medium", "high"}
}

// Whether a chat template turns thinking on and off by the enable_thinking switch
func Switched(template string) bool {
	return strings.Contains(template, "enable_thinking")
}

// Whether the file is a projector of images rather than a model of its own, as its architecture says
func (h *Header) Projector() bool {
	return h.Architecture() == "clip" || h.Text("general.type") == "mmproj"
}
