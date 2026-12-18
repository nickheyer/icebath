// Package gguf reads GGUF model metadata and tensor table sizes from disk or streamed headers.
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
	"sync"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// magic is the four-byte GGUF file header prefix.
var magic = []byte("GGUF")

// File name and tensor name patterns, compiled on first use.
var (
	// SplitPart matches split GGUF part suffixes such as -00001-of-00003.gguf.
	SplitPart  = lazyRegexp(`(?i)-([0-9]{5})-of-([0-9]{5})\.gguf$`)
	partSuffix = lazyRegexp(`(?i)-[0-9]{5}-of-[0-9]{5}$`)
	ffnWeight  = lazyRegexp(`^blk\.([0-9]+)\.ffn_.*\.weight`)
	expertsOf  = lazyRegexp(`^blk\.[0-9]+\.ffn_.*_exps\.weight`)
	ssmConv    = lazyRegexp(`^blk\.([0-9]+)\.ssm_conv1d\.weight`)
	quantName  = lazyRegexp(`(?i)(?:^|[-_.])((?:UD-)?(?:I?Q[0-9]+_[0-9A-Z_]+|Q[0-9]+_[0-9]|BF16|F16|F32|MXFP4(?:_MOE)?|TQ[0-9]_[0-9]))(?:$|[-.])`)
)

// LazyTensor is the per-layer token embedding tensor that llama.cpp can stream on demand.
const LazyTensor = "per_layer_token_embd.weight"

// lazyFloor is the minimum tensor size where on-demand loading provides a meaningful benefit.
const lazyFloor = int64(4) << 30

// typeSizes maps each ggml tensor type ID to its block byte size and element count, built on first use.
var typeSizes = sync.OnceValue(func() map[uint32][2]int64 {
	return map[uint32][2]int64{
		0: {4, 1}, 1: {2, 1}, 2: {18, 32}, 3: {20, 32}, 6: {22, 32}, 7: {24, 32},
		8: {34, 32}, 9: {36, 32}, 10: {84, 256}, 11: {110, 256}, 12: {144, 256},
		13: {176, 256}, 14: {210, 256}, 15: {292, 256}, 16: {66, 256},
		17: {74, 256}, 18: {98, 256}, 19: {50, 256}, 20: {18, 32},
		21: {110, 256}, 22: {82, 256}, 23: {136, 256}, 24: {1, 1}, 25: {2, 1},
		26: {4, 1}, 27: {8, 1}, 28: {8, 1}, 29: {56, 256}, 30: {2, 1},
		39: {17, 32}, 40: {36, 64}, 41: {18, 128}, 42: {18, 64},
	}
})

// fileTypes maps GGUF general.file_type enum values to quantization labels, built on first use.
var fileTypes = sync.OnceValue(func() map[int64]string {
	return map[int64]string{
		0: "F32", 1: "F16", 2: "Q4_0", 3: "Q4_1", 7: "Q8_0", 8: "Q5_0", 9: "Q5_1", 10: "Q2_K", 11: "Q3_K_S", 12: "Q3_K_M", 13: "Q3_K_L",
		14: "Q4_K_S", 15: "Q4_K_M", 16: "Q5_K_S", 17: "Q5_K_M", 18: "Q6_K", 19: "IQ2_XXS", 20: "IQ2_XS", 21: "Q2_K_S", 22: "IQ3_XS",
		23: "IQ3_XXS", 24: "IQ1_S", 25: "IQ4_NL", 26: "IQ3_S", 27: "IQ3_M", 28: "IQ2_S", 29: "IQ2_M", 30: "IQ4_XS", 31: "IQ1_M", 32: "BF16",
		36: "TQ1_0", 37: "TQ2_0", 38: "MXFP4_MOE",
	}
})

// GGUF metadata value type tags.
const (
	typeString = 8
	typeArray  = 9
)

// Many stores the element count of large metadata arrays that are skipped rather than materialized.
type Many int64

// keptItems caps metadata array decoding. Larger arrays store only their count and SHA-256 digest.
const keptItems = 4096

// vocabKey is the GGUF metadata key for vocabulary tokens.
const vocabKey = "tokenizer.ggml.tokens"

// ModelID strips any split-part suffix from a GGUF file stem.
func ModelID(stem string) string {
	return partSuffix().ReplaceAllString(stem, "")
}

// ModelOf extracts the model ID from a GGUF file path.
func ModelOf(file string) string {
	return ModelID(strings.TrimSuffix(filepath.Base(file), filepath.Ext(file)))
}

// Header stores parsed GGUF metadata and summed tensor table totals.
type Header struct {
	Path     string
	Version  uint32
	Metadata map[string]any
	Keys     []string
	// Digests maps skipped large-array keys to SHA-256 hex digests of their encoded elements.
	Digests map[string]string
	Tensors int64
	// Partial is true when Peek stopped at the first tokenizer key before reading vocabulary or tensors.
	Partial bool
	// Tensor byte totals and per-block FFN and recurrent tracking.
	TensorBytes, EmbeddingBytes, ExpertBytes, LazyTensorBytes int64
	FFN                                                       map[int]int64
	Recurrent                                                 map[int]bool
}

// newHeader allocates an empty Header for name.
func newHeader(name string) *Header {
	return &Header{Path: name, Metadata: map[string]any{}, Digests: map[string]string{}, FFN: map[int]int64{}, Recurrent: map[int]bool{}}
}

// Read parses a GGUF header from disk, combining tensor totals across all readable split parts.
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

// Join combines split part headers, taking metadata from the first part and summing tensor sizes across all parts.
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

// Parts returns all existing split part files for file, or nil if it is not part of a multi-file split.
func Parts(file string) []string {
	name := filepath.Base(file)
	m := SplitPart().FindStringSubmatchIndex(name)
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

// Wanted returns all expected split part paths for file, or just file for single-file models.
func Wanted(file string) []string {
	name := filepath.Base(file)
	m := SplitPart().FindStringSubmatchIndex(name)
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

// ErrNotModel indicates an invalid or truncated GGUF file.
var ErrNotModel = errors.New("invalid or truncated GGUF model")

// reader decodes a GGUF header sequentially, optionally hashing read bytes into tee.
type reader struct {
	r    *bufio.Reader
	path string
	tee  hash.Hash
}

func (g *reader) exact(n int64) ([]byte, error) {
	if n < 0 || n > 1<<30 {
		return nil, fmt.Errorf("%s: %w: invalid length %d", filepath.Base(g.path), ErrNotModel, n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(g.r, b); err != nil {
		return nil, fmt.Errorf("%s: %w: truncated header", filepath.Base(g.path), ErrNotModel)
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

// scalarSizes returns the byte width of a GGUF scalar type ID, or false for a type ID that is not a scalar.
func scalarSizes(kind uint32) (int64, bool) {
	switch kind {
	case 0, 1, 7:
		return 1, true
	case 2, 3:
		return 2, true
	case 4, 5, 6:
		return 4, true
	case 10, 11, 12:
		return 8, true
	}
	return 0, false
}

// value decodes a GGUF metadata value by type tag.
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
	size, ok := scalarSizes(kind)
	if !ok {
		return nil, fmt.Errorf("%s: %w: unknown value type %d", filepath.Base(g.path), ErrNotModel, kind)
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

// skip advances past a GGUF metadata value without materializing it.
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
			return fmt.Errorf("%s: %w: truncated header", filepath.Base(g.path), ErrNotModel)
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
	size, ok := scalarSizes(kind)
	if !ok {
		return fmt.Errorf("%s: %w: unknown value type %d", filepath.Base(g.path), ErrNotModel, kind)
	}
	_, err := g.exact(size)
	return err
}

// readPart opens and decodes a single GGUF file header.
func readPart(file string) (*Header, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return Decode(f, file)
}

// Decode parses full GGUF metadata and tensor tables from src.
func Decode(src io.Reader, name string) (*Header, error) {
	return decode(src, name, false)
}

// Peek parses GGUF metadata up to the first tokenizer key without reading vocabulary or tensors.
func Peek(src io.Reader, name string) (*Header, error) {
	return decode(src, name, true)
}

func decode(src io.Reader, name string, peek bool) (*Header, error) {
	g := &reader{r: bufio.NewReaderSize(src, 1<<20), path: name}
	head, err := g.exact(4)
	if err != nil || !bytes.Equal(head, magic) {
		return nil, fmt.Errorf("%s: %w: missing GGUF magic", path.Base(filepath.ToSlash(name)), ErrNotModel)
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
	sizes, ffn, experts, ssm := typeSizes(), ffnWeight(), expertsOf(), ssmConv()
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
		size, ok := sizes[kind]
		if !ok {
			return nil, fmt.Errorf("%s: %w: unknown tensor type %d", path.Base(filepath.ToSlash(h.Path)), ErrNotModel, kind)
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
		case ffn.MatchString(name):
			block := blockOf(ffn.FindStringSubmatch(name)[1])
			h.FFN[block] = satAdd(h.FFN[block], n)
			if experts.MatchString(name) {
				h.ExpertBytes = satAdd(h.ExpertBytes, n)
			}
		case name == LazyTensor:
			h.LazyTensorBytes = n
		case ssm.MatchString(name):
			h.Recurrent[blockOf(ssm.FindStringSubmatch(name)[1])] = true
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

// satAdd and satMul saturate at math.MaxInt64 to prevent overflow on malformed tensor tables.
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

// whole converts a metadata number, bool, or Many count to int64, returning 0 for non-numeric values.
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

// Architecture returns general.architecture, used as the metadata key prefix.
func (h *Header) Architecture() string {
	s, _ := h.Metadata["general.architecture"].(string)
	return s
}

// Text returns the string value for key, or empty if absent or non-string.
func (h *Header) Text(key string) string {
	s, _ := h.Metadata[key].(string)
	return s
}

func (h *Header) arch(suffix string) any {
	return h.Metadata[h.Architecture()+"."+suffix]
}

// Metadata accessors returning 0 when unset.
func (h *Header) Layers() int64        { return whole(h.arch("block_count")) }
func (h *Header) Trained() int64       { return whole(h.arch("context_length")) }
func (h *Header) Width() int64         { return whole(h.arch("embedding_length")) }
func (h *Header) SlidingWindow() int64 { return whole(h.arch("attention.sliding_window")) }
func (h *Header) Experts() int64       { return whole(h.arch("expert_count")) }
func (h *Header) ExpertsUsed() int64   { return whole(h.arch("expert_used_count")) }

// NextN returns the count of multi-token prediction layers, or 0 if absent.
func (h *Header) NextN() int64 { return whole(h.arch("nextn_predict_layers")) }

// Embeds reports whether pooling_type indicates an embedding model.
func (h *Header) Embeds() bool { return whole(h.arch("pooling_type")) > 0 }

// FullAttentionInterval returns full_attention_interval for hybrid models, or 0 if unset.
func (h *Header) FullAttentionInterval() int64 { return whole(h.arch("full_attention_interval")) }

// KeyLengthSWA and ValueLengthSWA return sliding-window head dimensions when distinct from full attention.
func (h *Header) KeyLengthSWA() int64   { return whole(h.arch("attention.key_length_swa")) }
func (h *Header) ValueLengthSWA() int64 { return whole(h.arch("attention.value_length_swa")) }

// LazyBytes returns LazyTensorBytes when above lazyFloor, or 0.
func (h *Header) LazyBytes() int64 {
	if h.LazyTensorBytes > lazyFloor {
		return h.LazyTensorBytes
	}
	return 0
}

// RecurrentStateBytes computes per-sequence recurrent state bytes across SSM layers.
func (h *Header) RecurrentStateBytes() int64 {
	inner, state := whole(h.arch("ssm.inner_size")), whole(h.arch("ssm.state_size"))
	if len(h.Recurrent) == 0 || inner == 0 || state == 0 {
		return 0
	}
	groups, kernel := whole(h.arch("ssm.group_count")), whole(h.arch("ssm.conv_kernel"))
	conv := inner + 2*groups*state
	return int64(len(h.Recurrent)) * 4 * (inner*state + max(0, kernel-1)*conv)
}

// SlidingWindowPattern returns per-layer sliding-window flags, or nil if unset.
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

// SlidingWindowPeriod returns the numeric sliding-window period, or 0 if unset.
func (h *Header) SlidingWindowPeriod() int64 {
	if n, ok := h.arch("attention.sliding_window_pattern").(int64); ok {
		return n
	}
	return 0
}

// Heads returns the maximum attention head count across layers.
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

// KVHeads returns per-layer KV head counts, with 0 indicating recurrent or linear layers.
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

// KeyLength returns the attention key head dimension, defaulting to Width / Heads.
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

// Vocab returns vocabulary size from vocab_size or token array length.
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

// VocabDigest returns a digest identifying the tokenizer and vocabulary tokens.
func (h *Header) VocabDigest() string {
	if h.Digests[vocabKey] == "" {
		return ""
	}
	return h.Text("tokenizer.ggml.model") + ":" + h.Text("tokenizer.ggml.pre") + ":" + h.Digests[vocabKey]
}

// Quant returns the quantization label from the filename or general.file_type.
func (h *Header) Quant() string {
	if quant := QuantOfName(path.Base(filepath.ToSlash(h.Path))); quant != "" {
		return quant
	}
	return h.FileType()
}

// FileType returns the quantization label mapped from general.file_type.
func (h *Header) FileType() string {
	value, ok := h.Metadata["general.file_type"]
	if !ok {
		return ""
	}
	return fileTypes()[whole(value)]
}

// QuantOfName extracts a quantization label (such as Q4_K_M) from a filename.
func QuantOfName(name string) string {
	if m := quantName().FindStringSubmatch(name); m != nil {
		return strings.ToUpper(m[1])
	}
	return ""
}

// Repos returns unique Hugging Face owner/repo strings from source and base model metadata.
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

// HubRepo extracts owner/name from a Hugging Face repository URL.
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

// samplingKeys maps GGUF and generation_config parameter names to llama-server preset keys, built on first use.
var samplingKeys = sync.OnceValue(func() map[string]string {
	return map[string]string{"temp": "temp", "temperature": "temp", "top_p": "top-p", "top_k": "top-k", "min_p": "min-p",
		"repeat_penalty": "repeat-penalty", "presence_penalty": "presence-penalty"}
})

// Setting represents a single llama-server preset key-value pair.
type Setting struct {
	Key, Value string
}

// Sampling extracts recommended sampling defaults from general.sampling.* metadata keys.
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

// SamplingSetting converts a sampling parameter name and numeric value into a preset Setting.
func SamplingSetting(name string, value any) (Setting, bool) {
	key, known := samplingKeys()[name]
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

// Facts summarizes model identity, dimensions, and template capabilities parsed from a GGUF header.
type Facts struct {
	ID           string
	Name         string
	Architecture string
	// Quantization label from filename or metadata, or empty if unknown.
	Quant string
	// Model dimensions and vocabulary size.
	Trained, Layers, Experts, Vocab int64
	// Total tensor weight bytes.
	Weights int64
	// Chat template source and probed capabilities.
	Template  string
	Abilities Abilities
	// True for embedding models.
	Embeds bool
	// True when an image projector accompanies the model.
	Projector bool
}

// Facts extracts model summary metadata from h.
func (h *Header) Facts() Facts {
	template := h.Text("tokenizer.chat_template")
	return Facts{ID: ModelOf(h.Path), Name: h.Text("general.name"), Architecture: h.Architecture(), Quant: h.Quant(), Trained: h.Trained(),
		Layers: h.Layers(), Experts: h.Experts(), Vocab: h.Vocab(), Weights: h.TensorBytes, Template: template, Abilities: Probe(template),
		Embeds: h.Embeds()}
}

// Projector reports whether this file is a vision projector (clip architecture or mmproj type).
func (h *Header) Projector() bool {
	return h.Architecture() == "clip" || h.Text("general.type") == "mmproj"
}

// Network returns an architecture/layers/width identifier shared across quantizations of a model.
func (h *Header) Network() string {
	return fmt.Sprintf("%s/%d/%d", h.Architecture(), h.Layers(), h.Width())
}
