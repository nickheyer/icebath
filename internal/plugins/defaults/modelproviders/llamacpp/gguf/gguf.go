// Package gguf reads what a model file in the GGUF format says of itself: its metadata and the sizes of its tensors, read from its header
// alone and summed across the parts of a split model, from a file on disk or from any stream of its first bytes, such as ranged reads of a
// file on Hugging Face.
package gguf

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// magic is the four bytes every GGUF file starts with.
var magic = []byte("GGUF")

var (
	// SplitPart matches the suffix of a split model's part, such as -00001-of-00003.gguf, with its number and the count of parts.
	SplitPart  = regexp.MustCompile(`(?i)-([0-9]{5})-of-([0-9]{5})\.gguf$`)
	partSuffix = regexp.MustCompile(`(?i)-[0-9]{5}-of-[0-9]{5}$`)
	ffnWeight  = regexp.MustCompile(`^blk\.([0-9]+)\.ffn_.*\.weight`)
	expertsOf  = regexp.MustCompile(`^blk\.[0-9]+\.ffn_.*_exps\.weight`)
	ssmConv    = regexp.MustCompile(`^blk\.([0-9]+)\.ssm_conv1d\.weight`)
	quantName  = regexp.MustCompile(`(?i)(?:^|[-_.])((?:UD-)?(?:I?Q[0-9]+_[0-9A-Z_]+|Q[0-9]+_[0-9]|BF16|F16|F32|MXFP4(?:_MOE)?|TQ[0-9]_[0-9]))(?:$|[-.])`)
)

// LazyTensor is the tensor that llama.cpp reads row by row as it needs it rather than loading it, where its build reads tensors on demand:
// the per-layer token embedding table of the GGUF tensor names.
const LazyTensor = "per_layer_token_embd.weight"

// lazyFloor is the size past which reading the lazy tensor on demand pays.
const lazyFloor = int64(4) << 30

// typeSizes maps each ggml tensor type id to the bytes and elements of one of its blocks.
var typeSizes = map[uint32][2]int64{
	0: {4, 1}, 1: {2, 1}, 2: {18, 32}, 3: {20, 32}, 6: {22, 32}, 7: {24, 32},
	8: {34, 32}, 9: {36, 32}, 10: {84, 256}, 11: {110, 256}, 12: {144, 256},
	13: {176, 256}, 14: {210, 256}, 15: {292, 256}, 16: {66, 256},
	17: {74, 256}, 18: {98, 256}, 19: {50, 256}, 20: {18, 32},
	21: {110, 256}, 22: {82, 256}, 23: {136, 256}, 24: {1, 1}, 25: {2, 1},
	26: {4, 1}, 27: {8, 1}, 28: {8, 1}, 29: {56, 256}, 30: {2, 1},
	39: {17, 32}, 40: {36, 64}, 41: {18, 128}, 42: {18, 64},
}

// fileTypes maps the values of general.file_type, the llama.cpp file type enum of the GGUF format, to the quantization they are.
var fileTypes = map[int64]string{
	0: "F32", 1: "F16", 2: "Q4_0", 3: "Q4_1", 7: "Q8_0", 8: "Q5_0", 9: "Q5_1", 10: "Q2_K", 11: "Q3_K_S", 12: "Q3_K_M", 13: "Q3_K_L",
	14: "Q4_K_S", 15: "Q4_K_M", 16: "Q5_K_S", 17: "Q5_K_M", 18: "Q6_K", 19: "IQ2_XXS", 20: "IQ2_XS", 21: "Q2_K_S", 22: "IQ3_XS",
	23: "IQ3_XXS", 24: "IQ1_S", 25: "IQ4_NL", 26: "IQ3_S", 27: "IQ3_M", 28: "IQ2_S", 29: "IQ2_M", 30: "IQ4_XS", 31: "IQ1_M", 32: "BF16",
	36: "TQ1_0", 37: "TQ2_0", 38: "MXFP4_MOE",
}

// Value types of the metadata.
const (
	typeString = 8
	typeArray  = 9
)

// Many is the count of the items of a long metadata array, such as the vocabulary's tokens, which are read past rather than kept.
type Many int64

// keptItems is the longest array whose items are kept. A longer one keeps its count and the digest of its items.
const keptItems = 4096

// vocabKey is the metadata key of the vocabulary's tokens.
const vocabKey = "tokenizer.ggml.tokens"

// ModelID returns the model id of a file's stem: the stem with the suffix of a split part taken off.
func ModelID(stem string) string {
	return partSuffix.ReplaceAllString(stem, "")
}

// ModelOf returns the model id of a model file.
func ModelOf(file string) string {
	return ModelID(strings.TrimSuffix(filepath.Base(file), filepath.Ext(file)))
}

// Header is what the header of a model holds: its metadata in file order and the totals of its tensor table, a split's from every part
// that reads.
type Header struct {
	Path     string
	Version  uint32
	Metadata map[string]any
	Keys     []string
	// Digests maps each long array's key to the sha256 of its items as the file encodes them.
	Digests map[string]string
	Tensors int64
	// Partial reports that the read stopped at the first tokenizer key, so the vocabulary and the tensor table are not in the header.
	Partial bool
	// TensorBytes, EmbeddingBytes, ExpertBytes and LazyTensorBytes are the bytes of every tensor, of the token embedding table, of the
	// experts' feed forward weights and of the lazy tensor. FFN has the feed forward bytes of each block and Recurrent the blocks with a
	// recurrent state.
	TensorBytes, EmbeddingBytes, ExpertBytes, LazyTensorBytes int64
	FFN                                                       map[int]int64
	Recurrent                                                 map[int]bool
}

// newHeader returns an empty header of the file.
func newHeader(name string) *Header {
	return &Header{Path: name, Metadata: map[string]any{}, Digests: map[string]string{}, FFN: map[int]int64{}, Recurrent: map[int]bool{}}
}

// Read reads a model's header, summed across the parts of a split from the first part's metadata. A part past the first that does not
// read is left out.
func Read(file string) (*Header, error) {
	parts := Parts(file)
	if parts == nil {
		return readPart(file)
	}
	var headers []*Header
	for i, part := range parts {
		h, err := readPart(part)
		if err != nil {
			if i == 0 {
				return nil, err
			}
			continue
		}
		headers = append(headers, h)
	}
	joined := Join(headers)
	joined.Path = file
	return joined, nil
}

// Join returns the header of a split model from the headers of its parts, the first part first: the first part's metadata with the tensor
// tables of every part summed.
func Join(parts []*Header) *Header {
	if len(parts) == 0 {
		return newHeader("")
	}
	first := parts[0]
	out := newHeader(first.Path)
	out.Version, out.Metadata, out.Keys, out.Digests, out.Partial = first.Version, first.Metadata, first.Keys, first.Digests, first.Partial
	for _, h := range parts {
		out.Tensors = satAdd(out.Tensors, h.Tensors)
		out.TensorBytes = satAdd(out.TensorBytes, h.TensorBytes)
		out.EmbeddingBytes = satAdd(out.EmbeddingBytes, h.EmbeddingBytes)
		out.ExpertBytes = satAdd(out.ExpertBytes, h.ExpertBytes)
		out.LazyTensorBytes = satAdd(out.LazyTensorBytes, h.LazyTensorBytes)
		for block, n := range h.FFN {
			out.FFN[block] = satAdd(out.FFN[block], n)
		}
		for block := range h.Recurrent {
			out.Recurrent[block] = true
		}
	}
	return out
}

// Parts returns every part on disk of the split that the path is a part of, the first first. It is nil unless the path is a part and
// another part is there.
func Parts(file string) []string {
	name := filepath.Base(file)
	m := SplitPart.FindStringSubmatchIndex(name)
	if m == nil {
		return nil
	}
	stem := name[:m[0]]
	total, err := strconv.Atoi(name[m[4]:m[5]])
	if err != nil {
		return nil
	}
	dir := filepath.Dir(file)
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

// Wanted returns every part a split needs, whether on disk or not, the first first. It returns the path alone for a model of one file.
func Wanted(file string) []string {
	name := filepath.Base(file)
	m := SplitPart.FindStringSubmatchIndex(name)
	if m == nil {
		return []string{file}
	}
	total, err := strconv.Atoi(name[m[4]:m[5]])
	if err != nil || total < 1 {
		return []string{file}
	}
	out := make([]string, total)
	for i := range out {
		out[i] = filepath.Join(filepath.Dir(file), fmt.Sprintf("%s-%05d-of-%05d.gguf", name[:m[0]], i+1, total))
	}
	return out
}

// ErrNotModel is the error of a file that is not a GGUF model or that stops before its header ends.
var ErrNotModel = errors.New("not a whole GGUF model")

// reader reads one file's header in order, failing as a header cut short. tee, when set, gets every byte read.
type reader struct {
	r    *bufio.Reader
	path string
	tee  hash.Hash
}

func (g *reader) exact(n int64) ([]byte, error) {
	if n < 0 || n > 1<<30 {
		return nil, fmt.Errorf("%s: %w: a value of %d bytes", filepath.Base(g.path), ErrNotModel, n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(g.r, b); err != nil {
		return nil, fmt.Errorf("%s: %w: it ends inside its header", filepath.Base(g.path), ErrNotModel)
	}
	if g.tee != nil {
		g.tee.Write(b)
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

// scalarSizes maps each scalar type id to its bytes.
var scalarSizes = map[uint32]int64{0: 1, 1: 1, 2: 2, 3: 2, 4: 4, 5: 4, 6: 4, 7: 1, 10: 8, 11: 8, 12: 8}

// value reads one value of the type: ints as int64, an unsigned one past int64 as uint64, floats as float64, a long array as its count.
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

// skip reads past one value of the type.
func (g *reader) skip(kind uint32) error {
	switch kind {
	case typeString:
		n, err := g.u64()
		if err != nil {
			return err
		}
		if g.tee != nil {
			_, err := g.exact(int64(min(n, math.MaxInt32)))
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

// readPart reads the header of one file on disk: its metadata and its own tensor table.
func readPart(file string) (*Header, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return Decode(f, file)
}

// Decode reads a header from the first bytes of a model file, its metadata and its tensor table. name is the file's name or path.
func Decode(src io.Reader, name string) (*Header, error) {
	return decode(src, name, false)
}

// Peek reads the metadata at the start of a model file up to its first tokenizer key, which is enough to tell what network the file is,
// at what quantization, and whether it is a projector of images, without reading its vocabulary or its tensor table.
func Peek(src io.Reader, name string) (*Header, error) {
	return decode(src, name, true)
}

func decode(src io.Reader, name string, peek bool) (*Header, error) {
	g := &reader{r: bufio.NewReaderSize(src, 1<<20), path: name}
	head, err := g.exact(4)
	if err != nil || !bytes.Equal(head, magic) {
		return nil, fmt.Errorf("%s: %w: it does not start as one", path.Base(filepath.ToSlash(name)), ErrNotModel)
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
	h := newHeader(name)
	h.Version, h.Tensors = version, int64(min(tensors, math.MaxInt64))
	for i := uint64(0); i < pairs; i++ {
		key, err := g.text()
		if err != nil {
			return nil, err
		}
		if peek && strings.HasPrefix(key, "tokenizer.") {
			h.Partial = true
			return h, nil
		}
		kind, err := g.u32()
		if err != nil {
			return nil, err
		}
		if kind == typeArray {
			g.tee = sha256.New()
		}
		v, err := g.value(kind)
		if g.tee != nil {
			if _, long := v.(Many); long || key == vocabKey {
				h.Digests[key] = hex.EncodeToString(g.tee.Sum(nil))
			}
			g.tee = nil
		}
		if err != nil {
			return nil, err
		}
		if _, seen := h.Metadata[key]; !seen {
			h.Keys = append(h.Keys, key)
		}
		h.Metadata[key] = v
	}
	if peek {
		h.Partial = true
		return h, nil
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
			return nil, fmt.Errorf("%s: %w: a tensor of unknown type %d", path.Base(filepath.ToSlash(h.Path)), ErrNotModel, kind)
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
			if expertsOf.MatchString(name) {
				h.ExpertBytes = satAdd(h.ExpertBytes, n)
			}
		case name == LazyTensor:
			h.LazyTensorBytes = n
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

// satAdd and satMul hold the sum and the product at the largest int64, so a damaged table prices huge rather than wrapping.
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

// whole returns the whole number of a metadata value. It is 0 when the value is not a number.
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

// Architecture returns the network the file states in general.architecture, the prefix of its own metadata keys.
func (h *Header) Architecture() string {
	s, _ := h.Metadata["general.architecture"].(string)
	return s
}

// Text returns the string a metadata key holds. It is empty when the key holds no string.
func (h *Header) Text(key string) string {
	s, _ := h.Metadata[key].(string)
	return s
}

func (h *Header) arch(suffix string) any {
	return h.Metadata[h.Architecture()+"."+suffix]
}

// Layers, Trained, Width, SlidingWindow, Experts and ExpertsUsed return the model's blocks, trained context, width, sliding window, experts
// and experts used for each token. Each is 0 when the metadata does not state it.
func (h *Header) Layers() int64        { return whole(h.arch("block_count")) }
func (h *Header) Trained() int64       { return whole(h.arch("context_length")) }
func (h *Header) Width() int64         { return whole(h.arch("embedding_length")) }
func (h *Header) SlidingWindow() int64 { return whole(h.arch("attention.sliding_window")) }
func (h *Header) Experts() int64       { return whole(h.arch("expert_count")) }
func (h *Header) ExpertsUsed() int64   { return whole(h.arch("expert_used_count")) }

// NextN returns the layers that predict tokens past the next one, which a model with heads that draft for it states. It is 0 for a model
// without them.
func (h *Header) NextN() int64 { return whole(h.arch("nextn_predict_layers")) }

// Embeds reports whether the model pools its states into an embedding, as an embedding model states with its pooling type.
func (h *Header) Embeds() bool { return whole(h.arch("pooling_type")) > 0 }

// FullAttentionInterval returns the interval of the full attention layers of a hybrid model. It is 0 when the model does not state one.
func (h *Header) FullAttentionInterval() int64 { return whole(h.arch("full_attention_interval")) }

// KeyLengthSWA and ValueLengthSWA return the key and value sizes of the sliding window layers when they differ from the others. Each is 0
// when the model does not state it.
func (h *Header) KeyLengthSWA() int64   { return whole(h.arch("attention.key_length_swa")) }
func (h *Header) ValueLengthSWA() int64 { return whole(h.arch("attention.value_length_swa")) }

// LazyBytes returns the bytes of the lazy tensor when it is large enough to read on demand, otherwise 0.
func (h *Header) LazyBytes() int64 {
	if h.LazyTensorBytes > lazyFloor {
		return h.LazyTensorBytes
	}
	return 0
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

// SlidingWindowPattern returns the per layer sliding window flags the model lists. It is nil when the model lists none.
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

// SlidingWindowPeriod returns the period of the sliding window layers when the model gives it as one number, otherwise 0.
func (h *Header) SlidingWindowPeriod() int64 {
	if n, ok := h.arch("attention.sliding_window_pattern").(int64); ok {
		return n
	}
	return 0
}

// Heads returns the attention heads: the most of any layer where the model lists them for each layer.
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

// KVHeads returns the key and value heads of each layer, 0 marking a recurrent or linear layer.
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

// KeyLength returns the size of one key of a head, otherwise the width over the heads. ValueLength returns the size of one value,
// otherwise the key's.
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

// Vocab returns the tokens of the vocabulary: its size where the model states it, otherwise the count of its tokens.
func (h *Header) Vocab() int64 {
	if n := whole(h.arch("vocab_size")); n > 0 {
		return n
	}
	switch tokens := h.Metadata[vocabKey].(type) {
	case Many:
		return int64(tokens)
	case []any:
		return int64(len(tokens))
	}
	return 0
}

// VocabDigest returns the sha256 of the vocabulary's tokens as the file encodes them, so two files with the same digest tokenize alike. It
// is empty when the header does not have the tokens.
func (h *Header) VocabDigest() string {
	if h.Digests[vocabKey] == "" {
		return ""
	}
	return h.Text("tokenizer.ggml.model") + ":" + h.Text("tokenizer.ggml.pre") + ":" + h.Digests[vocabKey]
}

// Quant returns the quantization of the file: the label its name gives, such as Q4_K_M, otherwise the file type its header states. It is
// empty when neither states one.
func (h *Header) Quant() string {
	if quant := QuantOfName(path.Base(filepath.ToSlash(h.Path))); quant != "" {
		return quant
	}
	return h.FileType()
}

// FileType returns the quantization general.file_type states. It is empty when the file does not state one this reader knows.
func (h *Header) FileType() string {
	value, ok := h.Metadata["general.file_type"]
	if !ok {
		return ""
	}
	return fileTypes[whole(value)]
}

// QuantOfName returns the quantization label in a file name, such as Q4_K_M. It is empty when the name gives none.
func QuantOfName(name string) string {
	if m := quantName.FindStringSubmatch(name); m != nil {
		return strings.ToUpper(m[1])
	}
	return ""
}

// Repos returns the Hugging Face repositories the file states it comes from: its source, then its base models, as owner/name.
func (h *Header) Repos() []string {
	var out []string
	add := func(address string) {
		if repo := HubRepo(address); repo != "" && !slices.Contains(out, repo) {
			out = append(out, repo)
		}
	}
	add(h.Text("general.source.repo_url"))
	add(h.Text("general.source.url"))
	for i := range whole(h.Metadata["general.base_model.count"]) {
		add(h.Text(fmt.Sprintf("general.base_model.%d.repo_url", i)))
	}
	return out
}

// HubRepo returns the owner/name of a Hugging Face repository address. It is empty for an address of another site.
func HubRepo(address string) string {
	parsed, err := url.Parse(strings.TrimSpace(address))
	if err != nil || !strings.HasSuffix(strings.ToLower(parsed.Hostname()), "huggingface.co") {
		return ""
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return parts[0] + "/" + parts[1]
}

// samplingKeys maps the sampling metadata names to the keys of the server's presets.
var samplingKeys = map[string]string{"temp": "temp", "temperature": "temp", "top_p": "top-p", "top_k": "top-k", "min_p": "min-p",
	"repeat_penalty": "repeat-penalty", "presence_penalty": "presence-penalty"}

// Setting is one sampling default the model's makers recommend, as a key of the server's presets.
type Setting struct {
	Key, Value string
}

// Sampling returns the sampling defaults the model's makers recommend, from its general.sampling keys in file order, as the server's
// preset keys.
func (h *Header) Sampling() []Setting {
	var out []Setting
	for _, key := range h.Keys {
		rest, ok := strings.CutPrefix(key, "general.sampling.")
		if !ok {
			continue
		}
		if s, ok := SamplingSetting(rest, h.Metadata[key]); ok && !slices.ContainsFunc(out, func(o Setting) bool { return o.Key == s.Key }) {
			out = append(out, s)
		}
	}
	return out
}

// SamplingSetting returns a sampling value under a name the metadata or a generation config uses, as a preset key. ok is false for a name
// the server takes no preset for, and for a value that is not a number.
func SamplingSetting(name string, value any) (Setting, bool) {
	key, known := samplingKeys[name]
	if !known {
		return Setting{}, false
	}
	var f float64
	switch t := value.(type) {
	case int64:
		f = float64(t)
	case int:
		f = float64(t)
	case float64:
		f = t
	default:
		return Setting{}, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return Setting{}, false
	}
	f = math.Round(f*10000) / 10000
	return Setting{Key: key, Value: strconv.FormatFloat(f, 'f', -1, 64)}, true
}

// Facts is what a model file says of itself, as the screens and the provider show it.
type Facts struct {
	ID           string
	Name         string
	Architecture string
	// Quant is the quantization the file's name or header gives, such as Q4_K_M. It is empty when neither gives one.
	Quant string
	// Trained, Layers, Experts and Vocab are the tokens it was trained to take in at once, its blocks, experts and vocabulary.
	Trained, Layers, Experts, Vocab int64
	// Weights is the bytes of its weights.
	Weights int64
	// Template is its chat template, and Abilities what rendering the template showed it takes.
	Template  string
	Abilities Abilities
	// Embeds reports that the model is an embedding model.
	Embeds bool
	// Projector reports that a projector of images is beside the model, so it sees them.
	Projector bool
}

// Facts returns what the header says of the model.
func (h *Header) Facts() Facts {
	template := h.Text("tokenizer.chat_template")
	return Facts{ID: ModelOf(h.Path), Name: h.Text("general.name"), Architecture: h.Architecture(), Quant: h.Quant(), Trained: h.Trained(),
		Layers: h.Layers(), Experts: h.Experts(), Vocab: h.Vocab(), Weights: h.TensorBytes, Template: template, Abilities: Probe(template),
		Embeds: h.Embeds()}
}

// Projector reports whether the file is a projector of images rather than a model: its general.type is mmproj, or its architecture is
// clip, the GGUF architecture of projectors.
func (h *Header) Projector() bool {
	return h.Architecture() == "clip" || h.Text("general.type") == "mmproj"
}

// Network returns what tells one network from another in the file's metadata: its architecture, blocks and width. Two quantizations of one
// model have the same network.
func (h *Header) Network() string {
	return fmt.Sprintf("%s/%d/%d", h.Architecture(), h.Layers(), h.Width())
}
