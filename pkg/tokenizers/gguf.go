package tokenizers

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"github.com/nickheyer/icebath/v2/pkg/tokenizers/sentencepiece"
)

// GGUF stores header metadata parsed from a GGUF model file without reading tensor data.
type GGUF struct {
	Version int
	Meta    map[string]any
}

// GGUF metadata value type tags.
const (
	ggufUint8 = iota
	ggufInt8
	ggufUint16
	ggufInt16
	ggufUint32
	ggufInt32
	ggufFloat32
	ggufBool
	ggufString
	ggufArray
	ggufUint64
	ggufInt64
	ggufFloat64
)

const (
	ggufMaxPairs      = 1 << 20
	ggufMaxString     = 1 << 30
	ggufMaxArray      = 1 << 28
	ggufMaxArrayDepth = 4
	ggufReadChunk     = 64 << 10
	ggufMaxMeta       = 512 << 20
	ggufMaxSkip       = 4 << 30
)

// ggufWantedKey reports whether a GGUF metadata key is needed for tokenizer construction or context length lookup.
func ggufWantedKey(key string) bool {
	return strings.HasPrefix(key, "general.") || strings.HasPrefix(key, "tokenizer.") || strings.HasSuffix(key, ".context_length")
}

// ggufScalarSize returns the wire byte width for fixed-size GGUF scalar types.
func ggufScalarSize(kind uint32) (uint64, bool) {
	switch kind {
	case ggufUint8, ggufInt8, ggufBool:
		return 1, true
	case ggufUint16, ggufInt16:
		return 2, true
	case ggufUint32, ggufInt32, ggufFloat32:
		return 4, true
	case ggufUint64, ggufInt64, ggufFloat64:
		return 8, true
	}
	return 0, false
}

// ReadGGUFFile opens path and parses its GGUF header metadata.
func ReadGGUFFile(path string) (*GGUF, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("tokenizers: %w", err)
	}
	defer f.Close()
	g, err := ReadGGUF(bufio.NewReaderSize(f, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%w in %s", err, path)
	}
	return g, nil
}

// ReadGGUF parses the GGUF header and tokenizer-relevant metadata key-value pairs from r.
func ReadGGUF(r io.Reader) (*GGUF, error) {
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return nil, fmt.Errorf("tokenizers: file too short for GGUF header: %w", err)
	}
	if string(magic[:]) != "GGUF" {
		return nil, errors.New("tokenizers: file is not a GGUF model (missing GGUF magic)")
	}
	var scratch [8]byte
	readU32 := func() (uint32, error) {
		if _, err := io.ReadFull(r, scratch[:4]); err != nil {
			return 0, err
		}
		return binary.LittleEndian.Uint32(scratch[:4]), nil
	}
	readU64 := func() (uint64, error) {
		if _, err := io.ReadFull(r, scratch[:8]); err != nil {
			return 0, err
		}
		return binary.LittleEndian.Uint64(scratch[:8]), nil
	}
	version, err := readU32()
	if err != nil {
		return nil, err
	}
	g := &GGUF{Version: int(version), Meta: map[string]any{}}
	countWidth := uint64(8)
	if version == 1 {
		countWidth = 4
	}
	count := func() (uint64, error) {
		if version == 1 {
			n, err := readU32()
			return uint64(n), err
		}
		return readU64()
	}
	var used, skipped uint64
	spend := func(n uint64) error {
		if n > ggufMaxMeta || used > ggufMaxMeta-n {
			return errors.New("tokenizers: GGUF metadata exceeds the 512 MiB limit")
		}
		used += n
		return nil
	}
	skipSpend := func(n uint64) error {
		if n > ggufMaxSkip || skipped > ggufMaxSkip-n {
			return errors.New("tokenizers: GGUF skipped metadata exceeds the 4 GiB limit")
		}
		skipped += n
		return nil
	}
	discard := func(n uint64) error {
		if err := skipSpend(n); err != nil {
			return err
		}
		for left := n; left > 0; {
			step := int64(min(left, math.MaxInt64))
			if _, err := io.CopyN(io.Discard, r, step); err != nil {
				return err
			}
			left -= uint64(step)
		}
		return nil
	}
	readRaw := func(n uint64) ([]byte, error) {
		if n <= ggufReadChunk {
			b := make([]byte, n)
			_, err := io.ReadFull(r, b)
			return b, err
		}
		out := make([]byte, 0, ggufReadChunk)
		buf := make([]byte, ggufReadChunk)
		for left := n; left > 0; {
			step := int(min(left, ggufReadChunk))
			if _, err := io.ReadFull(r, buf[:step]); err != nil {
				return nil, err
			}
			out = append(out, buf[:step]...)
			left -= uint64(step)
		}
		return out, nil
	}
	toString := func(b []byte) string {
		if len(b) == 0 {
			return ""
		}
		return unsafe.String(unsafe.SliceData(b), len(b))
	}
	readKey := func() (string, error) {
		n, err := count()
		if err != nil {
			return "", err
		}
		if n > ggufMaxString {
			return "", fmt.Errorf("tokenizers: GGUF string length %d exceeds limit", n)
		}
		if n > ggufMaxMeta {
			return "", errors.New("tokenizers: GGUF metadata exceeds the 512 MiB limit")
		}
		b, err := readRaw(n)
		if err != nil {
			return "", err
		}
		return toString(b), nil
	}
	readString := func() (string, error) {
		n, err := count()
		if err != nil {
			return "", err
		}
		if n > ggufMaxString {
			return "", fmt.Errorf("tokenizers: GGUF string length %d exceeds limit", n)
		}
		if err := spend(16); err != nil {
			return "", err
		}
		if err := spend(n); err != nil {
			return "", err
		}
		b, err := readRaw(n)
		if err != nil {
			return "", err
		}
		return toString(b), nil
	}
	var skipValue func(kind uint32, depth int) error
	skipValue = func(kind uint32, depth int) error {
		if size, ok := ggufScalarSize(kind); ok {
			return discard(size)
		}
		switch kind {
		case ggufString:
			n, err := count()
			if err != nil {
				return err
			}
			if err := skipSpend(countWidth); err != nil {
				return err
			}
			if n > ggufMaxString {
				return fmt.Errorf("tokenizers: GGUF string length %d exceeds limit", n)
			}
			return discard(n)
		case ggufArray:
			if depth >= ggufMaxArrayDepth {
				return errors.New("tokenizers: GGUF array nesting depth exceeds limit")
			}
			inner, err := readU32()
			if err != nil {
				return err
			}
			n, err := count()
			if err != nil {
				return err
			}
			if err := skipSpend(4 + countWidth); err != nil {
				return err
			}
			if n > ggufMaxArray {
				return fmt.Errorf("tokenizers: GGUF array length %d exceeds limit", n)
			}
			if size, ok := ggufScalarSize(inner); ok {
				if n > math.MaxUint64/size {
					return errors.New("tokenizers: GGUF skipped metadata exceeds the 4 GiB limit")
				}
				return discard(n * size)
			}
			for range n {
				if err := skipValue(inner, depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		return fmt.Errorf("tokenizers: unsupported GGUF value type %d", kind)
	}
	readIntArray := func(inner uint32, n uint64) ([]int64, error) {
		if n > ggufMaxMeta/8 {
			return nil, errors.New("tokenizers: GGUF metadata exceeds the 512 MiB limit")
		}
		if err := spend(n * 8); err != nil {
			return nil, err
		}
		width, _ := ggufScalarSize(inner)
		out := make([]int64, 0, min(int(n), 4096))
		buf := make([]byte, ggufReadChunk)
		perChunk := ggufReadChunk / width
		for left := n; left > 0; {
			take := min(left, perChunk)
			chunk := buf[:take*width]
			if _, err := io.ReadFull(r, chunk); err != nil {
				return nil, err
			}
			for off := 0; off < len(chunk); off += int(width) {
				switch inner {
				case ggufUint16:
					out = append(out, int64(binary.LittleEndian.Uint16(chunk[off:])))
				case ggufInt16:
					out = append(out, int64(int16(binary.LittleEndian.Uint16(chunk[off:]))))
				case ggufUint32:
					out = append(out, int64(binary.LittleEndian.Uint32(chunk[off:])))
				case ggufInt32:
					out = append(out, int64(int32(binary.LittleEndian.Uint32(chunk[off:]))))
				case ggufUint64, ggufInt64:
					out = append(out, int64(binary.LittleEndian.Uint64(chunk[off:])))
				}
			}
			left -= take
		}
		return out, nil
	}
	readFloatArray := func(inner uint32, n uint64) ([]float64, error) {
		if n > ggufMaxMeta/8 {
			return nil, errors.New("tokenizers: GGUF metadata exceeds the 512 MiB limit")
		}
		if err := spend(n * 8); err != nil {
			return nil, err
		}
		width, _ := ggufScalarSize(inner)
		out := make([]float64, 0, min(int(n), 4096))
		buf := make([]byte, ggufReadChunk)
		perChunk := ggufReadChunk / width
		for left := n; left > 0; {
			take := min(left, perChunk)
			chunk := buf[:take*width]
			if _, err := io.ReadFull(r, chunk); err != nil {
				return nil, err
			}
			for off := 0; off < len(chunk); off += int(width) {
				if inner == ggufFloat32 {
					out = append(out, float64(math.Float32frombits(binary.LittleEndian.Uint32(chunk[off:]))))
				} else {
					out = append(out, math.Float64frombits(binary.LittleEndian.Uint64(chunk[off:])))
				}
			}
			left -= take
		}
		return out, nil
	}
	readBoolArray := func(n uint64) ([]bool, error) {
		if err := spend(n); err != nil {
			return nil, err
		}
		out := make([]bool, 0, min(int(n), 4096))
		buf := make([]byte, ggufReadChunk)
		for left := n; left > 0; {
			take := int(min(left, ggufReadChunk))
			if _, err := io.ReadFull(r, buf[:take]); err != nil {
				return nil, err
			}
			for _, b := range buf[:take] {
				out = append(out, b != 0)
			}
			left -= uint64(take)
		}
		return out, nil
	}
	var value func(kind uint32, depth int) (any, error)
	value = func(kind uint32, depth int) (any, error) {
		switch kind {
		case ggufUint8:
			if err := spend(8); err != nil {
				return nil, err
			}
			_, err := io.ReadFull(r, scratch[:1])
			return int64(scratch[0]), err
		case ggufInt8:
			if err := spend(8); err != nil {
				return nil, err
			}
			_, err := io.ReadFull(r, scratch[:1])
			return int64(int8(scratch[0])), err
		case ggufUint16:
			if err := spend(8); err != nil {
				return nil, err
			}
			_, err := io.ReadFull(r, scratch[:2])
			return int64(binary.LittleEndian.Uint16(scratch[:2])), err
		case ggufInt16:
			if err := spend(8); err != nil {
				return nil, err
			}
			_, err := io.ReadFull(r, scratch[:2])
			return int64(int16(binary.LittleEndian.Uint16(scratch[:2]))), err
		case ggufUint32:
			if err := spend(8); err != nil {
				return nil, err
			}
			v, err := readU32()
			return int64(v), err
		case ggufInt32:
			if err := spend(8); err != nil {
				return nil, err
			}
			v, err := readU32()
			return int64(int32(v)), err
		case ggufUint64, ggufInt64:
			if err := spend(8); err != nil {
				return nil, err
			}
			v, err := readU64()
			return int64(v), err
		case ggufFloat32:
			if err := spend(8); err != nil {
				return nil, err
			}
			v, err := readU32()
			return float64(math.Float32frombits(v)), err
		case ggufFloat64:
			if err := spend(8); err != nil {
				return nil, err
			}
			v, err := readU64()
			return math.Float64frombits(v), err
		case ggufBool:
			if err := spend(1); err != nil {
				return nil, err
			}
			_, err := io.ReadFull(r, scratch[:1])
			return scratch[0] != 0, err
		case ggufString:
			return readString()
		case ggufArray:
			if depth >= ggufMaxArrayDepth {
				return nil, errors.New("tokenizers: GGUF array nesting depth exceeds limit")
			}
			inner, err := readU32()
			if err != nil {
				return nil, err
			}
			n, err := count()
			if err != nil {
				return nil, err
			}
			if n > ggufMaxArray {
				return nil, fmt.Errorf("tokenizers: GGUF array length %d exceeds limit", n)
			}
			switch inner {
			case ggufUint8, ggufInt8:
				if err := spend(n); err != nil {
					return nil, err
				}
				return readRaw(n)
			case ggufUint16, ggufInt16, ggufUint32, ggufInt32, ggufUint64, ggufInt64:
				return readIntArray(inner, n)
			case ggufFloat32, ggufFloat64:
				return readFloatArray(inner, n)
			case ggufBool:
				return readBoolArray(n)
			case ggufString:
				if n > ggufMaxMeta/16 || used > ggufMaxMeta-n*16 {
					return nil, errors.New("tokenizers: GGUF metadata exceeds the 512 MiB limit")
				}
				out := make([]string, 0, min(int(n), 4096))
				for range n {
					s, err := readString()
					if err != nil {
						return nil, err
					}
					out = append(out, s)
				}
				return out, nil
			case ggufArray:
				if n > ggufMaxMeta/16 || used > ggufMaxMeta-n*16 {
					return nil, errors.New("tokenizers: GGUF metadata exceeds the 512 MiB limit")
				}
				out := make([]any, 0, min(int(n), 4096))
				for range n {
					if err := spend(16); err != nil {
						return nil, err
					}
					elem, err := value(inner, depth+1)
					if err != nil {
						return nil, err
					}
					out = append(out, elem)
				}
				return out, nil
			}
			return nil, fmt.Errorf("tokenizers: unsupported GGUF value type %d", inner)
		}
		return nil, fmt.Errorf("tokenizers: unsupported GGUF value type %d", kind)
	}
	if _, err := count(); err != nil {
		return nil, err
	}
	pairs, err := count()
	if err != nil {
		return nil, err
	}
	if pairs > ggufMaxPairs {
		return nil, fmt.Errorf("tokenizers: GGUF metadata pair count %d exceeds limit", pairs)
	}
	for range pairs {
		key, err := readKey()
		if err != nil {
			return nil, err
		}
		kind, err := readU32()
		if err != nil {
			return nil, err
		}
		if !ggufWantedKey(key) {
			if err := skipSpend(uint64(len(key)) + countWidth + 4); err != nil {
				return nil, fmt.Errorf("tokenizers: GGUF key %s: %w", key, err)
			}
			if err := skipValue(kind, 0); err != nil {
				return nil, fmt.Errorf("tokenizers: GGUF key %s: %w", key, err)
			}
			continue
		}
		if err := spend(uint64(len(key)) + 16); err != nil {
			return nil, fmt.Errorf("tokenizers: GGUF key %s: %w", key, err)
		}
		v, err := value(kind, 0)
		if err != nil {
			return nil, fmt.Errorf("tokenizers: GGUF key %s: %w", key, err)
		}
		g.Meta[key] = v
	}
	return g, nil
}

// String returns the string metadata value for key, or "".
func (g *GGUF) String(key string) string {
	s, _ := g.Meta[key].(string)
	return s
}

// Int returns the integer metadata value for key.
func (g *GGUF) Int(key string) (int, bool) {
	switch v := g.Meta[key].(type) {
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	}
	return 0, false
}

// Bool returns the boolean metadata value for key.
func (g *GGUF) Bool(key string) (bool, bool) {
	v, ok := g.Meta[key].(bool)
	return v, ok
}

func (g *GGUF) strings(key string) []string {
	switch v := g.Meta[key].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, len(v))
		for i, item := range v {
			out[i], _ = item.(string)
		}
		return out
	}
	return nil
}

func (g *GGUF) ints(key string) []int64 {
	switch v := g.Meta[key].(type) {
	case []int64:
		return v
	case []byte:
		out := make([]int64, len(v))
		for i, b := range v {
			out[i] = int64(b)
		}
		return out
	case []any:
		out := make([]int64, len(v))
		for i, item := range v {
			if n, ok := item.(int64); ok {
				out[i] = n
			}
		}
		return out
	}
	return nil
}

func (g *GGUF) floats(key string) []float64 {
	switch v := g.Meta[key].(type) {
	case []float64:
		return v
	case []any:
		out := make([]float64, len(v))
		for i, item := range v {
			if f, ok := item.(float64); ok {
				out[i] = f
			}
		}
		return out
	}
	return nil
}

// Architecture returns the model architecture under general.architecture.
func (g *GGUF) Architecture() string { return g.String("general.architecture") }

// ContextLength returns the model context length, or 0 if unset.
func (g *GGUF) ContextLength() int {
	n, _ := g.Int(g.Architecture() + ".context_length")
	return n
}

// ChatTemplate returns the template stored at tokenizer.chat_template, or "".
func (g *GGUF) ChatTemplate() string { return g.String("tokenizer.chat_template") }

// hubSections lists the huggingface.co path sections that hold no model repository.
var hubSections = []string{"datasets", "spaces", "collections", "papers"}

// Repos returns deduplicated Hugging Face org/name model repositories named by the file's metadata, in the order their tokenizer most
// likely matches the file's: the repository the file was converted from, as a URL or as the older bare repository ID, then the model's
// own repository, then the models it derives from.
func (g *GGUF) Repos() []string {
	var out []string
	// Ensure owner and model segments are valid Hugging Face identifiers, not traversal, extra path components, or site sections.
	keep := func(owner, name string) {
		repo := owner + "/" + name
		if hubWord(owner) && hubWord(name) && !slices.Contains(hubSections, owner) && !slices.Contains(out, repo) {
			out = append(out, repo)
		}
	}
	add := func(address string) {
		u, err := url.Parse(address)
		if err != nil || u.Host != "huggingface.co" && !strings.HasSuffix(u.Host, ".huggingface.co") {
			return
		}
		if parts := strings.Split(strings.Trim(u.Path, "/"), "/"); len(parts) >= 2 {
			keep(parts[0], parts[1])
		}
	}
	add(g.String("general.source.repo_url"))
	add(g.String("general.source.url"))
	if owner, name, ok := strings.Cut(g.String("general.source.huggingface.repository"), "/"); ok {
		keep(owner, name)
	}
	add(g.String("general.repo_url"))
	n, _ := g.Int("general.base_model.count")
	for i := 0; i < min(max(n, 0), 256); i++ {
		add(g.String("general.base_model." + strconv.Itoa(i) + ".repo_url"))
	}
	return out
}

// hubWord reports whether part is a valid Hugging Face owner or repository name segment.
func hubWord(part string) bool {
	if part == "" || !isAlnum(part[0]) {
		return false
	}
	for i := range len(part) {
		if c := part[i]; !isAlnum(c) && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func isAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// GGUF specification tokenizer.ggml.model values.
const (
	ggufSentencePieceBPE = "llama"
	ggufUnigram          = "t5"
	ggufByteBPE          = "gpt2"
	ggufWordPiece        = "bert"
)

// GGUFByteBPE is the tokenizer.ggml.model value of a GGUF file whose tokenizer is byte-level BPE.
const GGUFByteBPE = ggufByteBPE

// GGUF SentencePiece token types.
const (
	ggufNormal      = 1
	ggufUnknown     = 2
	ggufControl     = 3
	ggufUserDefined = 4
	ggufUnused      = 5
	ggufByte        = 6
)

// Tokenizer builds a Snapshot tokenizer from embedded tokenizer.json or GGUF tokenizer.ggml.* metadata.
// It supports embedded tokenizer.json, byte-level BPE, SentencePiece BPE, SentencePiece Unigram, and WordPiece. A byte-level BPE file
// stating a pre-tokenizer other than the default one needs TokenizerWith or DefaultTokenizer.
func (g *GGUF) Tokenizer() (*Snapshot, error) {
	return g.tokenizer(nil, false)
}

// TokenizerWith builds a Snapshot tokenizer for a byte-level BPE file from its own vocabulary, merges, and special tokens with the
// normalizer, pre-tokenizer, decoder, and model settings of pre, which must have been read for the identifier the file states.
func (g *GGUF) TokenizerWith(pre Pre) (*Snapshot, error) {
	if stated := g.StatedPre(); stated == "" || stated != pre.Stated {
		return nil, fmt.Errorf("tokenizers: GGUF pre-tokenizer %q is not the %q one the tokenizer.json was read for",
			g.String("tokenizer.ggml.pre"), pre.Stated)
	}
	return g.tokenizer(&pre, false)
}

// DefaultTokenizer builds a Snapshot tokenizer like Tokenizer, falling back to the generic byte-level BPE split when
// tokenizer.ggml.pre specifies a custom pre-tokenizer and no tokenizer.json describing it is at hand.
func (g *GGUF) DefaultTokenizer() (*Snapshot, error) {
	return g.tokenizer(nil, true)
}

// StatedPre returns the tokenizer.ggml.pre identifier of a byte-level BPE file without an embedded tokenizer.json, or "" when the file
// states none or the default one, whose split rules this package holds.
func (g *GGUF) StatedPre() string {
	if g.String("tokenizer.huggingface.json") != "" || g.String("tokenizer.ggml.model") != ggufByteBPE {
		return ""
	}
	if stated := g.String("tokenizer.ggml.pre"); stated != "default" {
		return stated
	}
	return ""
}

func (g *GGUF) tokenizer(with *Pre, allowDefaultPre bool) (*Snapshot, error) {
	template := map[string]string{}
	if t := g.ChatTemplate(); t != "" {
		template["default"] = t
	}
	if embedded := g.String("tokenizer.huggingface.json"); embedded != "" {
		t, err := FromJSON([]byte(embedded))
		if err != nil {
			return nil, err
		}
		for _, named := range ggufRoles {
			if id, ok := g.Int(named.key); ok {
				if content, ok := t.Token(id); ok {
					t.roles[named.role] = content
				}
			}
		}
		return &Snapshot{Tokenizer: t, Templates: template}, nil
	}
	kind := g.String("tokenizer.ggml.model")
	texts := g.strings("tokenizer.ggml.tokens")
	if len(texts) == 0 {
		return nil, fmt.Errorf("tokenizers: GGUF file has an empty vocabulary")
	}
	types := make([]int, len(texts))
	for i := range types {
		types[i] = ggufNormal
	}
	for i, v := range g.ints("tokenizer.ggml.token_type") {
		if i < len(types) {
			types[i] = int(v)
		}
	}
	flag := func(key string, fallback bool) bool {
		if v, ok := g.Bool(key); ok {
			return v
		}
		return fallback
	}
	snapshot := &Snapshot{Templates: template, AddBOS: flag("tokenizer.ggml.add_bos_token", false), AddEOS: flag("tokenizer.ggml.add_eos_token", false)}
	var before, after []int
	if id, ok := g.id(texts, "tokenizer.ggml.bos_token_id"); ok && snapshot.AddBOS {
		before = []int{id}
	}
	if id, ok := g.id(texts, "tokenizer.ggml.eos_token_id"); ok && snapshot.AddEOS {
		after = []int{id}
	}
	var err error
	switch kind {
	case ggufSentencePieceBPE:
		snapshot.Tokenizer, err = g.spm(texts, types, before, after, flag("tokenizer.ggml.add_space_prefix", true),
			flag("tokenizer.ggml.remove_extra_whitespaces", false), g.String("tokenizer.ggml.metaspace.prepend_scheme") == "first")
	case ggufUnigram:
		snapshot.Tokenizer, err = g.ugm(texts, types, before, after, flag("tokenizer.ggml.add_space_prefix", true),
			flag("tokenizer.ggml.remove_extra_whitespaces", true))
	case ggufByteBPE:
		snapshot.Tokenizer, err = g.bpe(texts, types, before, after, with, allowDefaultPre)
	case ggufWordPiece:
		snapshot.Tokenizer, err = g.wpm(texts, types)
	default:
		return nil, fmt.Errorf("tokenizers: GGUF tokenizer kind %q is only supported via external tokenizer files", kind)
	}
	if err != nil {
		return nil, err
	}
	return snapshot, nil
}

// id returns the token ID stored under key if it is within the vocabulary bounds.
func (g *GGUF) id(texts []string, key string) (int, bool) {
	id, ok := g.Int(key)
	return id, ok && id >= 0 && id < len(texts)
}

// ggufRoles pairs each special token role with its GGUF metadata key.
var ggufRoles = [...]struct{ role, key string }{{"bos", "tokenizer.ggml.bos_token_id"}, {"eos", "tokenizer.ggml.eos_token_id"},
	{"unk", "tokenizer.ggml.unknown_token_id"}, {"sep", "tokenizer.ggml.seperator_token_id"}, {"pad", "tokenizer.ggml.padding_token_id"},
	{"cls", "tokenizer.ggml.cls_token_id"}, {"mask", "tokenizer.ggml.mask_token_id"}}

// roles returns a map of role names to special token strings for keys present in the file.
func (g *GGUF) roles(texts []string) map[string]string {
	out := map[string]string{}
	for _, named := range ggufRoles {
		if id, ok := g.id(texts, named.key); ok {
			out[named.role] = texts[id]
		}
	}
	return out
}

// ggufSpecials builds a matcher for GGUF control, unknown, and user-defined tokens.
func ggufSpecials(texts []string, types []int) *matcher {
	m := newMatcher()
	for id, kind := range types {
		switch kind {
		case ggufControl, ggufUnknown:
			m.add(texts[id], AddedToken{ID: id, Content: texts[id], Special: true})
		case ggufUserDefined:
			m.add(texts[id], AddedToken{ID: id, Content: texts[id]})
		}
	}
	return m
}

// spm builds a SentencePiece BPE tokenizer with GGUF-style prefix-space handling.
func (g *GGUF) spm(texts []string, types []int, before, after []int, prefix, removeSpaces, first bool) (Tokenizer, error) {
	scores := g.floats("tokenizer.ggml.scores")
	pieces := make([]sentencepiece.Piece, len(texts))
	fallback := false
	for i, text := range texts {
		score := 0.0
		if i < len(scores) {
			score = scores[i]
		}
		kind := sentencepiece.Kind(types[i])
		if kind < sentencepiece.Normal || kind > sentencepiece.Byte {
			kind = sentencepiece.Normal
		}
		fallback = fallback || kind == sentencepiece.Byte
		pieces[i] = sentencepiece.Piece{Text: text, Score: float32(score), Kind: kind}
	}
	spec := sentencepiece.DefaultSpec()
	spec.Type, spec.ByteFallback, spec.AddDummyPrefix, spec.RemoveExtraWhitespaces = sentencepiece.BPE, fallback, false, removeSpaces
	p, err := sentencepiece.FromPieces(pieces, spec)
	if err != nil {
		return nil, err
	}
	return &ggufPieces{model: p, special: ggufSpecials(texts, types), prefix: prefix, first: first, texts: texts, types: types, before: before,
		after: after, roles: g.roles(texts)}, nil
}

// ugm builds a SentencePiece Unigram tokenizer using the file's precompiled character map.
func (g *GGUF) ugm(texts []string, types []int, before, after []int, prefix, removeSpaces bool) (Tokenizer, error) {
	scores := g.floats("tokenizer.ggml.scores")
	pieces := make([]sentencepiece.Piece, len(texts))
	fallback := false
	for i, text := range texts {
		score := 0.0
		if i < len(scores) {
			score = scores[i]
		}
		kind := sentencepiece.Kind(types[i])
		if kind < sentencepiece.Normal || kind > sentencepiece.Byte {
			kind = sentencepiece.Normal
		}
		fallback = fallback || kind == sentencepiece.Byte
		pieces[i] = sentencepiece.Piece{Text: text, Score: float32(score), Kind: kind}
	}
	spec := sentencepiece.DefaultSpec()
	spec.Type, spec.ByteFallback, spec.AddDummyPrefix, spec.RemoveExtraWhitespaces = sentencepiece.Unigram, fallback, prefix, removeSpaces
	spec.Charsmap, _ = g.Meta["tokenizer.ggml.precompiled_charsmap"].([]byte)
	p, err := sentencepiece.FromPieces(pieces, spec)
	if err != nil {
		return nil, err
	}
	return &ggufPieces{model: p, special: ggufSpecials(texts, types), texts: texts, types: types, whole: true, before: before, after: after,
		roles: g.roles(texts)}, nil
}

// ggufPieces encodes and decodes text using a GGUF-backed SentencePiece processor and special-token matcher.
type ggufPieces struct {
	model         *sentencepiece.Processor
	special       *matcher
	before, after []int
	// prefix prepends a space before text (and after specials unless first is true); whole delegates normalization to SentencePiece.
	prefix, first, whole bool
	texts                []string
	types                []int
	roles                map[string]string
}

func (t *ggufPieces) Encode(s string, opts Options) (*Encoding, error) {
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
	space := t.prefix
	for _, p := range t.special.cut(newText(s), !opts.Specials) {
		at := p.spanOf(0, len(p.s))
		if p.fixed {
			add(p.id, [2]int{at.a, at.b}, p.special)
			space = t.prefix && !t.first
			continue
		}
		chunk, shift := p.s, 0
		if !t.whole && space && (!t.first || !strings.HasPrefix(chunk, " ")) {
			chunk, shift = " "+chunk, 1
		}
		space = false
		spans, err := t.model.Encode(chunk)
		if err != nil {
			return nil, err
		}
		for _, sp := range spans {
			a, b := max(sp.Start-shift, 0), max(sp.End-shift, 0)
			add(sp.ID, [2]int{at.a + a, at.a + b}, false)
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

func (t *ggufPieces) Count(s string, opts Options) (int, error) {
	e, err := t.Encode(s, opts)
	if err != nil {
		return 0, err
	}
	return e.Len(), nil
}

func (t *ggufPieces) Decode(ids []int, skip bool) (string, error) {
	var kept []int
	for _, id := range ids {
		if id >= 0 && id < len(t.types) && (t.types[id] == ggufControl || t.types[id] == ggufUnknown) && skip {
			continue
		}
		kept = append(kept, id)
	}
	text := t.model.Decode(kept)
	if t.prefix && !t.whole {
		text = strings.TrimPrefix(text, " ")
	}
	return text, nil
}

func (t *ggufPieces) ID(token string) (int, bool) { return t.model.PieceID(token) }

func (t *ggufPieces) Token(id int) (string, bool) {
	if id < 0 || id >= len(t.texts) {
		return "", false
	}
	return t.texts[id], true
}

func (t *ggufPieces) Size() int { return len(t.texts) }

func (t *ggufPieces) Roles() map[string]string { return t.roles }

// bpe builds a byte-level BPE tokenizer from GGUF tokens, merges, and special tokens. With with set, its normalizer, pre-tokenizer,
// decoder, and model settings, read from a tokenizer.json for the stated tokenizer.ggml.pre, apply. Otherwise the generic default split
// rules apply to a file stating no pre-tokenizer or the default one, and to any file when allowDefault is true.
func (g *GGUF) bpe(texts []string, types []int, before, after []int, with *Pre, allowDefault bool) (Tokenizer, error) {
	stated := g.String("tokenizer.ggml.pre")
	if with == nil && !allowDefault && stated != "" && stated != "default" {
		return nil, fmt.Errorf("tokenizers: GGUF pre-tokenizer %q is only supported via external tokenizer files", stated)
	}
	vocab := make(map[string]int, len(texts))
	for i, text := range texts {
		vocab[text] = i
	}
	var merges [][2]string
	for _, line := range g.strings("tokenizer.ggml.merges") {
		left, right, ok := strings.Cut(line, " ")
		if !ok {
			return nil, fmt.Errorf("tokenizers: GGUF merge %q must contain two tokens", line)
		}
		merges = append(merges, [2]string{left, right})
	}
	var doc part
	if with != nil {
		settings := map[string]json.RawMessage{}
		if err := json.Unmarshal(with.Model, &settings); err != nil || settings == nil {
			return nil, fmt.Errorf("tokenizers: the model settings read for GGUF pre-tokenizer %q are not a JSON object", stated)
		}
		listed, err := json.Marshal(vocab)
		if err != nil {
			return nil, err
		}
		paired, err := json.Marshal(merges)
		if err != nil {
			return nil, err
		}
		settings["type"], settings["vocab"], settings["merges"] = json.RawMessage(`"BPE"`), listed, paired
		doc = part{"version": with.Version, "normalizer": with.Normalizer, "pre_tokenizer": with.PreTokenizer, "model": settings,
			"decoder": with.Decoder}
	} else {
		splits := make([]part, 0, len(ggufDefaultPre))
		for _, expr := range ggufDefaultPre {
			splits = append(splits, part{"type": "Split", "pattern": part{"Regex": expr}, "behavior": "Isolated", "invert": false})
		}
		doc = part{
			"version":       "2.0",
			"pre_tokenizer": part{"type": "Sequence", "pretokenizers": splits},
			"model":         part{"type": "BPE", "vocab": vocab, "merges": merges, "byte_level": true, "ignore_merges": false},
			"decoder":       part{"type": "ByteLevel"},
		}
	}
	var added []AddedToken
	for id, kind := range types {
		switch kind {
		case ggufControl, ggufUnknown:
			added = append(added, AddedToken{ID: id, Content: texts[id], Special: true})
		case ggufUserDefined:
			added = append(added, AddedToken{ID: id, Content: texts[id]})
		}
	}
	doc["added_tokens"] = added
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	t, err := FromJSON(data)
	if err != nil {
		return nil, err
	}
	t.post = &postProcessor{single: []templatePiece{{seq: -1, ids: before}, {seq: 0}, {seq: -1, ids: after}}, pair: defaultPair}
	t.roles = g.roles(texts)
	return t, nil
}

// wpm builds a WordPiece tokenizer from GGUF tokens, converting ▁-prefixed word starts and bare continuations
// back into standard WordPiece tokens (bare starts and ##-prefixed continuations).
func (g *GGUF) wpm(texts []string, types []int) (Tokenizer, error) {
	vocab := make(map[string]int, len(texts))
	for i, text := range texts {
		switch {
		case types[i] == ggufControl || types[i] == ggufUnknown || types[i] == ggufUserDefined:
			vocab[text] = i
		case strings.HasPrefix(text, "▁"):
			vocab[strings.TrimPrefix(text, "▁")] = i
		default:
			vocab["##"+text] = i
		}
	}
	lower := true
	if v, ok := g.Bool("tokenizer.ggml.normalizer.lowercase"); ok {
		lower = v
	}
	unkToken := ""
	if unk, ok := g.id(texts, "tokenizer.ggml.unknown_token_id"); ok {
		unkToken = texts[unk]
	} else if unk := slices.Index(types, ggufUnknown); unk >= 0 {
		unkToken = texts[unk]
	}
	doc := part{
		"normalizer":    part{"type": "BertNormalizer", "clean_text": true, "handle_chinese_chars": true, "strip_accents": nil, "lowercase": lower},
		"pre_tokenizer": part{"type": "BertPreTokenizer"},
		"model":         part{"type": "WordPiece", "vocab": vocab, "unk_token": unkToken, "continuing_subword_prefix": "##", "max_input_chars_per_word": 100},
		"decoder":       part{"type": "WordPiece", "prefix": "##", "cleanup": true},
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	t, err := FromJSON(data)
	if err != nil {
		return nil, err
	}
	var added []AddedToken
	for id, kind := range types {
		if kind == ggufControl || kind == ggufUnknown {
			added = append(added, AddedToken{ID: id, Content: texts[id], Special: true})
		}
	}
	if err := t.added.add(added, t.normalizer); err != nil {
		return nil, err
	}
	t.roles = g.roles(texts)
	cls, clsStated := g.id(texts, "tokenizer.ggml.cls_token_id")
	if !clsStated {
		cls, clsStated = g.id(texts, "tokenizer.ggml.bos_token_id")
	}
	sep, sepStated := g.id(texts, "tokenizer.ggml.seperator_token_id")
	if clsStated && sepStated {
		t.post = &postProcessor{single: []templatePiece{{seq: -1, ids: []int{cls}}, {seq: 0}, {seq: -1, ids: []int{sep}}},
			pair: []templatePiece{{seq: -1, ids: []int{cls}}, {seq: 0}, {seq: -1, ids: []int{sep}}, {seq: 1, typeID: 1}, {seq: -1, ids: []int{sep}, typeID: 1}}}
	}
	return t, nil
}
