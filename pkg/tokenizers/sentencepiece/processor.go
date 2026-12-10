package sentencepiece

import (
	"fmt"
	"os"
	"strings"
	"unicode/utf8"
)

// Processor encodes and decodes text using a loaded SentencePiece model and normalizer.
type Processor struct {
	spec         Spec
	model        segmenter
	table        *pieceTable
	normalizer   *normalizer
	denormalizer *normalizer
}

// Load reads a serialized SentencePiece model file and returns a Processor.
func Load(modelFile string) (*Processor, error) {
	serialized, err := os.ReadFile(modelFile)
	if err != nil {
		return nil, fmt.Errorf("sentencepiece: %w", err)
	}
	return New(serialized)
}

// New constructs a Processor from a serialized ModelProto.
func New(serialized []byte) (*Processor, error) {
	pieces, spec, err := parseModelProto(serialized)
	if err != nil {
		return nil, err
	}
	return FromPieces(pieces, spec)
}

// FromPieces constructs a Processor from explicit vocabulary pieces and a Spec.
func FromPieces(pieces []Piece, spec Spec) (*Processor, error) {
	p := &Processor{spec: spec}
	var err error
	if p.model, p.table, err = newModel(pieces, spec); err != nil {
		return nil, err
	}
	if p.normalizer, err = newNormalizer(spec, spec.Charsmap, p.table); err != nil {
		return nil, err
	}
	if len(spec.Denormalizer) > 0 {
		if p.denormalizer, err = newNormalizer(spec, spec.Denormalizer, nil); err != nil {
			return nil, err
		}
		p.denormalizer.bare = true
	}
	return p, nil
}

// Span represents an encoded piece with its text, vocabulary ID, and byte range in the original input.
type Span struct {
	Piece      string
	ID         int
	Start, End int
}

// Encode tokenizes input into spans, merging consecutive unknown characters unless ByteFallback is enabled.
func (p *Processor) Encode(input string) ([]Span, error) {
	spans := []Span{}
	if input == "" {
		return spans, nil
	}
	normalized, orig := p.normalizer.normalize(input)
	isPrevUnk := false
	for _, piece := range p.model.encode(normalized) {
		w := piece.piece
		if w == "" {
			return nil, fail("model produced an empty piece")
		}
		start, end := orig[piece.start], orig[piece.end]
		kind := p.table.kind(piece.id)
		if piece.id >= 0 && kind == Control {
			spans = append(spans, Span{w, piece.id, start, end})
			isPrevUnk = false
			continue
		}
		isUnk := piece.id < 0 || kind == Unknown
		switch {
		case isUnk && p.spec.ByteFallback:
			for i := 0; i < len(w); i++ {
				b := byteToPiece(w[i])
				spans = append(spans, Span{b, p.table.pieceToID(b), start, end})
			}
		case !isPrevUnk || !isUnk:
			spans = append(spans, Span{w, piece.id, start, end})
		default:
			last := &spans[len(spans)-1]
			last.Piece += w
			last.End = end
		}
		isPrevUnk = isUnk
	}
	return spans, nil
}

// Pieces returns the encoded piece strings for input.
func (p *Processor) Pieces(input string) ([]string, error) {
	spans, err := p.Encode(input)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(spans))
	for i, s := range spans {
		out[i] = s.Piece
	}
	return out, nil
}

// IDs returns the encoded token IDs for input.
func (p *Processor) IDs(input string) ([]int, error) {
	spans, err := p.Encode(input)
	if err != nil {
		return nil, err
	}
	out := make([]int, len(spans))
	for i, s := range spans {
		out[i] = s.ID
	}
	return out, nil
}

// Decode converts token IDs back into text, omitting control pieces, rendering unknown pieces with UnkSurface, joining byte pieces, and removing the dummy prefix.
func (p *Processor) Decode(ids []int) string {
	var text strings.Builder
	var pending []byte
	flush := func() {
		for len(pending) > 0 {
			r, size := utf8.DecodeRune(pending)
			if r == utf8.RuneError && size <= 1 {
				text.WriteString("�")
				pending = pending[1:]
				continue
			}
			text.Write(pending[:size])
			pending = pending[size:]
		}
	}
	isBOSWS, seen := true, false
	for _, id := range ids {
		if id < 0 || id >= len(p.table.pieces) {
			continue
		}
		piece := p.table.pieces[id]
		if piece.Kind == Byte {
			pending = append(pending, byte(pieceToByte(piece.Text)))
			continue
		}
		flush()
		if seen || text.Len() > 0 {
			isBOSWS = false
		}
		seen = false
		w := piece.Text
		switch piece.Kind {
		case Control:
			continue
		case Unknown:
			text.WriteString(p.spec.UnkSurface)
			continue
		}
		if isBOSWS && (p.spec.AddDummyPrefix || p.spec.RemoveExtraWhitespaces) {
			var cut bool
			w, cut = strings.CutPrefix(w, spaceSymbol)
			seen = cut && !p.spec.RemoveExtraWhitespaces
		}
		if rest, ok := strings.CutPrefix(w, spaceSymbol); ok {
			text.WriteByte(' ')
			w = rest
		}
		if p.table.internalSpace {
			w = strings.ReplaceAll(w, spaceSymbol, " ")
		}
		text.WriteString(w)
	}
	flush()
	out := text.String()
	if p.denormalizer != nil {
		out, _ = p.denormalizer.normalize(out)
	}
	return out
}

// Size returns the vocabulary size.
func (p *Processor) Size() int { return len(p.table.pieces) }

// PieceID returns the vocabulary ID for piece, if defined.
func (p *Processor) PieceID(piece string) (int, bool) {
	if id, ok := p.table.reserved[piece]; ok {
		return id, true
	}
	id, ok := p.table.normal[piece]
	return id, ok
}

// Piece returns the vocabulary piece for id, if present.
func (p *Processor) Piece(id int) (Piece, bool) {
	if id < 0 || id >= len(p.table.pieces) {
		return Piece{}, false
	}
	return p.table.pieces[id], true
}

// Spec returns the model's segmentation and normalization specification.
func (p *Processor) Spec() Spec { return p.spec }
