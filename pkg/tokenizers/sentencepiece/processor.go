package sentencepiece

import (
	"fmt"
	"os"
	"strings"
	"unicode/utf8"
)

// A loaded SentencePiece model with its normalizer
type Processor struct {
	spec         Spec
	model        segmenter
	table        *pieceTable
	normalizer   *normalizer
	denormalizer *normalizer
}

// Reads a model file
func Load(modelFile string) (*Processor, error) {
	serialized, err := os.ReadFile(modelFile)
	if err != nil {
		return nil, fmt.Errorf("sentencepiece: %w", err)
	}
	return New(serialized)
}

// The model and normalizer of a serialized ModelProto
func New(serialized []byte) (*Processor, error) {
	pieces, spec, err := parseModelProto(serialized)
	if err != nil {
		return nil, err
	}
	return FromPieces(pieces, spec)
}

// A model of pieces and a spec given whole, such as those a GGUF file carries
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

// One piece of an encoded text: its text, id, and the byte range of the input it stands for
type Span struct {
	Piece      string
	ID         int
	Start, End int
}

// Pieces of one text with their ids and where each is in it: a run of unknown characters one piece, or spelled as bytes under byte
// fallback, as SentencePieceProcessor::Encode gives them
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
			return nil, fail("the model produced an empty piece")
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

// Pieces of one text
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

// Piece ids of one text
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

// Text of piece ids as SentencePieceProcessor::Decode gives it: control pieces invisible, the unknown piece as its surface, byte pieces
// joined into the characters they spell, the space symbol a space and the dummy prefix's space dropped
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

// Number of pieces the model defines
func (p *Processor) Size() int { return len(p.table.pieces) }

// Id of a piece the model defines
func (p *Processor) PieceID(piece string) (int, bool) {
	if id, ok := p.table.reserved[piece]; ok {
		return id, true
	}
	id, ok := p.table.normal[piece]
	return id, ok
}

// Piece of an id with its kind
func (p *Processor) Piece(id int) (Piece, bool) {
	if id < 0 || id >= len(p.table.pieces) {
		return Piece{}, false
	}
	return p.table.pieces[id], true
}

// What the model says of how it segments and normalizes
func (p *Processor) Spec() Spec { return p.spec }
