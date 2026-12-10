// Package sentencepiece reads SentencePiece models and encodes and decodes text using
// unigram, BPE, word, and character models, precompiled normalization maps, and byte fallback.
package sentencepiece

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
)

func fail(msg string) error { return errors.New("sentencepiece: " + msg) }

// Type identifies the SentencePiece trainer model type.
type Type int

const (
	Unigram Type = 1
	BPE     Type = 2
	Word    Type = 3
	Char    Type = 4
)

// Kind identifies the category of a vocabulary piece.
type Kind int

const (
	Normal      Kind = 1
	Unknown     Kind = 2
	Control     Kind = 3
	UserDefined Kind = 4
	Unused      Kind = 5
	Byte        Kind = 6
)

// Piece represents a vocabulary piece with its text, score, and kind.
type Piece struct {
	Text  string
	Score float32
	Kind  Kind
}

// Spec configures segmentation and normalization from the trainer and normalizer specs.
type Spec struct {
	Type                    Type
	TreatWhitespaceAsSuffix bool
	ByteFallback            bool
	// Precompiled normalization map; nil disables character mapping.
	Charsmap               []byte
	AddDummyPrefix         bool
	RemoveExtraWhitespaces bool
	EscapeWhitespaces      bool
	// Precompiled denormalizer map applied to decoded text; nil disables denormalization.
	Denormalizer []byte
	// Surface string emitted when decoding unknown pieces.
	UnkSurface string
	// BOS, EOS, UNK, and PAD token IDs (-1 if unset).
	BOS, EOS, UNK, PAD int
}

// DefaultSpec returns the default SentencePiece model specification.
func DefaultSpec() Spec {
	return Spec{Type: Unigram, AddDummyPrefix: true, RemoveExtraWhitespaces: true, EscapeWhitespaces: true, UnkSurface: " ⁇ ", BOS: 1,
		EOS: 2, UNK: 0, PAD: -1}
}

var errWire = fmt.Errorf("malformed protobuf")

// wireFields calls visit for each field in a protobuf message with its varint value or raw bytes.
func wireFields(b []byte, visit func(num int, wire int, value uint64, data []byte) error) error {
	for len(b) > 0 {
		key, n := binary.Uvarint(b)
		if n <= 0 {
			return errWire
		}
		b = b[n:]
		num, wire := int(key>>3), int(key&7)
		var value uint64
		var data []byte
		switch wire {
		case 0:
			if value, n = binary.Uvarint(b); n <= 0 {
				return errWire
			}
			b = b[n:]
		case 1:
			if len(b) < 8 {
				return errWire
			}
			data, b = b[:8], b[8:]
		case 2:
			size, n := binary.Uvarint(b)
			if n <= 0 || size > uint64(len(b)-n) {
				return errWire
			}
			data, b = b[n:n+int(size)], b[n+int(size):]
		case 5:
			if len(b) < 4 {
				return errWire
			}
			data, b = b[:4], b[4:]
		default:
			return errWire
		}
		if num == 0 {
			return errWire
		}
		if err := visit(num, wire, value, data); err != nil {
			return err
		}
	}
	return nil
}

// parseModelProto extracts the vocabulary pieces and spec from a serialized ModelProto.
func parseModelProto(serialized []byte) ([]Piece, Spec, error) {
	spec := DefaultSpec()
	var pieces []Piece
	normalizer := func(data []byte, charsmap *[]byte, apply bool) error {
		return wireFields(data, func(num, wire int, value uint64, data []byte) error {
			switch {
			case num == 2 && wire == 2:
				*charsmap = append([]byte(nil), data...)
			case num == 3 && wire == 0 && apply:
				spec.AddDummyPrefix = value != 0
			case num == 4 && wire == 0 && apply:
				spec.RemoveExtraWhitespaces = value != 0
			case num == 5 && wire == 0 && apply:
				spec.EscapeWhitespaces = value != 0
			}
			return nil
		})
	}
	err := wireFields(serialized, func(num, wire int, value uint64, data []byte) error {
		if wire != 2 {
			return nil
		}
		switch num {
		case 1:
			p := Piece{Kind: Normal}
			if err := wireFields(data, func(num, wire int, value uint64, data []byte) error {
				switch {
				case num == 1 && wire == 2:
					p.Text = string(data)
				case num == 2 && wire == 5:
					p.Score = math.Float32frombits(binary.LittleEndian.Uint32(data))
				case num == 3 && wire == 0:
					p.Kind = Kind(value)
				}
				return nil
			}); err != nil {
				return err
			}
			pieces = append(pieces, p)
		case 2:
			return wireFields(data, func(num, wire int, value uint64, data []byte) error {
				switch {
				case wire == 0 && num == 3:
					spec.Type = Type(value)
				case wire == 0 && num == 24:
					spec.TreatWhitespaceAsSuffix = value != 0
				case wire == 0 && num == 35:
					spec.ByteFallback = value != 0
				case wire == 0 && num == 40:
					spec.UNK = int(int32(value))
				case wire == 0 && num == 41:
					spec.BOS = int(int32(value))
				case wire == 0 && num == 42:
					spec.EOS = int(int32(value))
				case wire == 0 && num == 43:
					spec.PAD = int(int32(value))
				case wire == 2 && num == 44:
					spec.UnkSurface = string(data)
				}
				return nil
			})
		case 3:
			return normalizer(data, &spec.Charsmap, true)
		case 5:
			return normalizer(data, &spec.Denormalizer, false)
		}
		return nil
	})
	if err != nil {
		return nil, Spec{}, fail("the bytes are not a serialized model")
	}
	return pieces, spec, nil
}

// oneCharLen returns the UTF-8 byte length indicated by lead.
func oneCharLen(lead byte) int {
	return int("\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x02\x02\x03\x04"[lead>>4])
}

// byteToPiece formats a byte as a byte-fallback piece.
func byteToPiece(b byte) string { return fmt.Sprintf("<0x%02X>", b) }

// pieceToByte returns the byte value for a byte-fallback piece, or -1 otherwise.
func pieceToByte(piece string) int {
	if len(piece) != 6 || !strings.HasPrefix(piece, "<0x") || piece[5] != '>' {
		return -1
	}
	var b int
	if _, err := fmt.Sscanf(piece[3:5], "%02X", &b); err != nil || byteToPiece(byte(b)) != piece {
		return -1
	}
	return b
}

const spaceSymbol = "▁"

// pieceTable stores vocabulary lookup tables shared across model types.
type pieceTable struct {
	pieces   []Piece
	spec     Spec
	normal   map[string]int
	reserved map[string]int
	unkID    int
	// Trie of user-defined symbols for longest-prefix matching.
	user *trie
	// True if any non-reserved piece contains a space symbol after index 0.
	internalSpace bool
}

// newPieceTable builds piece lookup tables, separating reserved pieces when useReservedIDMap is true.
func newPieceTable(pieces []Piece, spec Spec, useReservedIDMap bool) (*pieceTable, error) {
	t := &pieceTable{pieces: pieces, spec: spec, normal: map[string]int{}, reserved: map[string]int{}, unkID: -1, user: &trie{}}
	byteFound := make([]bool, 256)
	for _, p := range pieces {
		if len(p.Text) >= 8000 {
			return nil, fail("piece is too long.")
		}
	}
	for i, p := range pieces {
		if p.Text == "" {
			return nil, fail("piece must not be empty.")
		}
		if p.Text == "\x00" && p.Kind == Unused {
			continue
		}
		if strings.IndexByte(p.Text, 0) >= 0 {
			return nil, fail("piece must not include null character.")
		}
		isNormal := p.Kind == Normal || p.Kind == UserDefined || p.Kind == Unused
		target := t.normal
		if useReservedIDMap && !isNormal {
			target = t.reserved
		}
		if _, dup := target[p.Text]; dup {
			return nil, fail(p.Text + " is already defined.")
		}
		target[p.Text] = i
		if !t.internalSpace && p.Kind != Control && p.Kind != Unknown && p.Kind != Byte &&
			strings.Contains(strings.TrimPrefix(p.Text, spaceSymbol), spaceSymbol) {
			t.internalSpace = true
		}
		if p.Kind == UserDefined {
			t.user.add(p.Text)
		}
		if p.Kind == Unknown {
			if t.unkID >= 0 {
				return nil, fail("unk is already defined.")
			}
			t.unkID = i
		}
		if p.Kind == Byte {
			if !spec.ByteFallback {
				return nil, fail("byte piece " + p.Text + " is found although `byte_fallback` is false.")
			}
			b := pieceToByte(p.Text)
			if b < 0 {
				return nil, fail("byte piece " + p.Text + " is invalid.")
			}
			byteFound[b] = true
		}
	}
	if t.unkID == -1 && !spec.ByteFallback {
		return nil, fail("unk is not defined.")
	}
	if spec.ByteFallback {
		for _, found := range byteFound {
			if !found {
				return nil, fail("there are not 256 byte pieces although `byte_fallback` is true.")
			}
		}
	}
	return t, nil
}

func (t *pieceTable) pieceToIDNoReserved(piece string) int {
	if id, ok := t.normal[piece]; ok {
		return id
	}
	return t.unkID
}

func (t *pieceTable) pieceToID(piece string) int {
	if id, ok := t.reserved[piece]; ok {
		return id
	}
	return t.pieceToIDNoReserved(piece)
}

func (t *pieceTable) kind(id int) Kind {
	if id < 0 || id >= len(t.pieces) {
		return Unknown
	}
	return t.pieces[id].Kind
}

func (t *pieceTable) isReservedID(id int) bool {
	k := t.kind(id)
	return k != Normal && k != UserDefined && k != Unused
}

// prefixMatch returns the byte length of the longest leading user-defined symbol and true, or the first character's byte length and false.
func (t *pieceTable) prefixMatch(w string) (int, bool) {
	if n := t.user.longest(w); n > 0 {
		return n, true
	}
	return min(len(w), oneCharLen(w[0])), false
}

// trie stores byte strings for longest-prefix matching.
type trie struct {
	next map[byte]*trie
	end  bool
}

func (t *trie) add(s string) {
	node := t
	for i := 0; i < len(s); i++ {
		if node.next == nil {
			node.next = map[byte]*trie{}
		}
		child := node.next[s[i]]
		if child == nil {
			child = &trie{}
			node.next[s[i]] = child
		}
		node = child
	}
	node.end = true
}

func (t *trie) longest(s string) int {
	node, best := t, 0
	for i := 0; i < len(s) && node != nil; i++ {
		node = node.next[s[i]]
		if node != nil && node.end {
			best = i + 1
		}
	}
	return best
}

// encoded represents a segmented piece with its vocabulary ID and byte range in the normalized text.
type encoded struct {
	piece      string
	id         int
	start, end int
}
