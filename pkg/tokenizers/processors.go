package tokenizers

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
)

// One part of a template: a sequence of the input, or a run of special tokens by id, with the type id its tokens take
type templatePiece struct {
	// 0 for the first sequence, 1 for the second, -1 for a run of ids
	seq    int
	ids    []int
	typeID int
}

// What the post-processor of a tokenizer.json does: the template of special tokens around one sequence and around a pair, and whether
// the offsets of tokens opening or ending with spaces are trimmed past them, as ByteLevel and RobertaProcessing do with trim_offsets
type postProcessor struct {
	single, pair []templatePiece
	trim         bool
	prefixSpace  bool
}

// The pair template when a file names none: the two sequences, the second of type 1
var defaultPair = []templatePiece{{seq: 0}, {seq: 1, typeID: 1}}

// The type id a template piece names, 0 when it names none
func typeIDOf(raw json.RawMessage) (int, error) {
	id := 0
	if isNull(raw) {
		return id, nil
	}
	err := json.Unmarshal(raw, &id)
	return id, err
}

// A template as either version writes it: 2.0's {"seq": "A"} and {"ids": [...]}, 1.0's {"Sequence": {"id": "A"}} and {"SpecialToken":
// {"id": "[CLS]"}} looked up in the special token table
func parseTemplate(raw json.RawMessage, specials map[string][]int) ([]templatePiece, error) {
	if isNull(raw) {
		return nil, nil
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		var spelled string
		if json.Unmarshal(raw, &spelled) == nil {
			return templateOfString(spelled, specials)
		}
		return nil, fmt.Errorf("tokenizers: a template is not a list: %w", err)
	}
	out := make([]templatePiece, 0, len(items))
	seqOf := func(name string) (int, error) {
		switch name {
		case "A", "0":
			return 0, nil
		case "B", "1":
			return 1, nil
		}
		return 0, fmt.Errorf("tokenizers: the template uses the sequence %q, which is neither A nor B", name)
	}
	for _, item := range items {
		var p templatePiece
		var err error
		switch {
		case item["seq"] != nil:
			var name string
			if err = json.Unmarshal(item["seq"], &name); err == nil {
				p.seq, err = seqOf(name)
			}
			if err == nil {
				p.typeID, err = typeIDOf(item["type_id"])
			}
		case item["ids"] != nil:
			p.seq = -1
			if err = json.Unmarshal(item["ids"], &p.ids); err == nil {
				p.typeID, err = typeIDOf(item["type_id"])
			}
		case item["Sequence"] != nil:
			var seq struct {
				ID     string `json:"id"`
				TypeID int    `json:"type_id"`
			}
			if err = json.Unmarshal(item["Sequence"], &seq); err == nil {
				p.seq, err = seqOf(seq.ID)
				p.typeID = seq.TypeID
			}
		case item["SpecialToken"] != nil:
			var special struct {
				ID     string `json:"id"`
				TypeID int    `json:"type_id"`
			}
			if err = json.Unmarshal(item["SpecialToken"], &special); err == nil {
				ids, ok := specials[special.ID]
				if !ok {
					return nil, fmt.Errorf("tokenizers: the template uses the special token %q without its ids", special.ID)
				}
				p.seq, p.ids, p.typeID = -1, ids, special.TypeID
			}
		default:
			return nil, fmt.Errorf("tokenizers: a template piece is neither a sequence nor special tokens")
		}
		if err != nil {
			return nil, fmt.Errorf("tokenizers: template piece: %w", err)
		}
		out = append(out, p)
	}
	return out, nil
}

// A template written as Hugging Face's builder takes it, such as "[CLS] $A [SEP] $B:1 [SEP]:1"
func templateOfString(spelled string, specials map[string][]int) ([]templatePiece, error) {
	var out []templatePiece
	for _, word := range strings.Fields(spelled) {
		name, kind, _ := strings.Cut(word, ":")
		typeID := 0
		if kind != "" {
			if _, err := fmt.Sscanf(kind, "%d", &typeID); err != nil {
				return nil, fmt.Errorf("tokenizers: template word %q has no type id after its colon", word)
			}
		}
		if strings.HasPrefix(name, "$") {
			seq := 0
			switch strings.TrimPrefix(name, "$") {
			case "", "A", "0":
			case "B", "1":
				seq = 1
			default:
				return nil, fmt.Errorf("tokenizers: template word %q has no sequence", word)
			}
			out = append(out, templatePiece{seq: seq, typeID: typeID})
			continue
		}
		ids, ok := specials[name]
		if !ok {
			return nil, fmt.Errorf("tokenizers: the template uses the special token %q without its ids", name)
		}
		out = append(out, templatePiece{seq: -1, ids: ids, typeID: typeID})
	}
	return out, nil
}

// tokenPair returns a token's id from its [token, id] form, which BertProcessing and RobertaProcessing use for cls and sep.
func tokenPair(raw json.RawMessage) (int, error) {
	var pair []json.RawMessage
	var id int
	if err := json.Unmarshal(raw, &pair); err != nil || len(pair) != 2 || json.Unmarshal(pair[1], &id) != nil {
		return 0, fmt.Errorf("tokenizers: %s is not a token with its id", raw)
	}
	return id, nil
}

// Whether a template adds any special token
func adds(pieces []templatePiece) bool {
	for _, p := range pieces {
		if p.seq < 0 && len(p.ids) > 0 {
			return true
		}
	}
	return false
}

func parsePostProcessor(raw json.RawMessage) (*postProcessor, error) {
	if isNull(raw) {
		return nil, nil
	}
	kind, f, err := component(raw)
	if err != nil {
		return nil, err
	}
	switch kind {
	case "ByteLevel":
		trim := true
		prefixSpace := true
		if err := firstErr(field(f, "trim_offsets", &trim), field(f, "add_prefix_space", &prefixSpace)); err != nil {
			return nil, err
		}
		return &postProcessor{trim: trim, prefixSpace: prefixSpace}, nil
	case "BertProcessing", "RobertaProcessing":
		cls, err := tokenPair(f["cls"])
		if err != nil {
			return nil, err
		}
		sep, err := tokenPair(f["sep"])
		if err != nil {
			return nil, err
		}
		single := []templatePiece{{seq: -1, ids: []int{cls}}, {seq: 0}, {seq: -1, ids: []int{sep}}}
		if kind == "BertProcessing" {
			return &postProcessor{single: single, pair: []templatePiece{{seq: -1, ids: []int{cls}}, {seq: 0}, {seq: -1, ids: []int{sep}},
				{seq: 1, typeID: 1}, {seq: -1, ids: []int{sep}, typeID: 1}}}, nil
		}
		trim, prefixSpace := true, true
		if err := firstErr(field(f, "trim_offsets", &trim), field(f, "add_prefix_space", &prefixSpace)); err != nil {
			return nil, err
		}
		return &postProcessor{single: single, pair: []templatePiece{{seq: -1, ids: []int{cls}}, {seq: 0}, {seq: -1, ids: []int{sep, sep}},
			{seq: 1}, {seq: -1, ids: []int{sep}}}, trim: trim, prefixSpace: prefixSpace}, nil
	case "TemplateProcessing":
		var table map[string]struct {
			IDs []int `json:"ids"`
		}
		if err := field(f, "special_tokens", &table); err != nil {
			return nil, err
		}
		specials := map[string][]int{}
		for name, entry := range table {
			specials[name] = entry.IDs
		}
		single, err := parseTemplate(f["single"], specials)
		if err != nil {
			return nil, err
		}
		pair, err := parseTemplate(f["pair"], specials)
		if err != nil {
			return nil, err
		}
		if single == nil {
			single = []templatePiece{{seq: 0}}
		}
		if pair == nil {
			pair = defaultPair
		}
		return &postProcessor{single: single, pair: pair}, nil
	case "Sequence":
		parts, err := sequenceOf(f["processors"], parsePostProcessor)
		if err != nil {
			return nil, err
		}
		out := &postProcessor{}
		adding := false
		for _, part := range parts {
			if part == nil {
				continue
			}
			out.trim, out.prefixSpace = out.trim || part.trim, out.prefixSpace || part.prefixSpace
			if adds(part.single) || adds(part.pair) {
				if adding {
					return nil, fmt.Errorf("tokenizers: a Sequence of post-processors adds special tokens twice")
				}
				adding = true
				out.single, out.pair = part.single, part.pair
			}
		}
		if out.single == nil {
			out.single = []templatePiece{{seq: 0}}
			for _, part := range parts {
				if part != nil && part.single != nil {
					out.single, out.pair = part.single, part.pair
				}
			}
		}
		if out.pair == nil {
			out.pair = defaultPair
		}
		return out, nil
	}
	return nil, fmt.Errorf("tokenizers: post-processor %q is not one the format defines", kind)
}

// Offsets of each token past the spaces it opens or ends with, as Hugging Face's process_offsets trims them: a lone space the
// tokenizer itself put before the first word is kept
func trimOffsets(e *Encoding, tokenOf func(int) string, prefixSpace bool) {
	space := func(r rune) bool { return r == byteRunes[' '] || unicode.IsSpace(r) }
	for i, id := range e.IDs {
		if e.Special[i] {
			continue
		}
		token := tokenOf(id)
		runes := []rune(token)
		leading, trailing := 0, 0
		for leading < len(runes) && space(runes[leading]) {
			leading++
		}
		for trailing < len(runes) && space(runes[len(runes)-1-trailing]) {
			trailing++
		}
		off := &e.Offsets[i]
		if leading > 0 {
			if (i == 0 || off[0] == 0) && prefixSpace && leading == 1 {
				leading = 0
			}
			off[0] = min(off[0]+leading, off[1])
		}
		if trailing > 0 && off[1] >= trailing {
			off[1] = max(off[1]-trailing, off[0])
		}
	}
}

// The encodings of one sequence or a pair put together by a template, the special tokens added when frame is set
func applyTemplate(pieces []templatePiece, sequences []*Encoding, frame bool) *Encoding {
	out := &Encoding{}
	for _, p := range pieces {
		if p.seq < 0 {
			if !frame {
				continue
			}
			for _, id := range p.ids {
				out.IDs = append(out.IDs, id)
				out.Offsets = append(out.Offsets, [2]int{0, 0})
				out.Special = append(out.Special, true)
				out.TypeIDs = append(out.TypeIDs, p.typeID)
			}
			continue
		}
		if p.seq >= len(sequences) || sequences[p.seq] == nil {
			continue
		}
		e := sequences[p.seq]
		out.IDs = append(out.IDs, e.IDs...)
		out.Offsets = append(out.Offsets, e.Offsets...)
		out.Special = append(out.Special, e.Special...)
		for range e.IDs {
			out.TypeIDs = append(out.TypeIDs, p.typeID)
		}
		out.Overflowing = append(out.Overflowing, e.Overflowing...)
	}
	return out
}

// How many tokens a template adds around one sequence, or around a pair
func (p *postProcessor) added(pair bool) int {
	pieces := p.single
	if pair {
		pieces = p.pair
	}
	n := 0
	for _, piece := range pieces {
		if piece.seq < 0 {
			n += len(piece.ids)
		}
	}
	return n
}
