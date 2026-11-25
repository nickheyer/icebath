package tokenizers

import (
	"encoding/json"
	"errors"
	"fmt"
)

// How an encoding is cut to a length, as tokenizer.json's truncation writes it
type Truncation struct {
	MaxLength int `json:"max_length"`
	// Ids of the part before each overflowing part repeats
	Stride int `json:"stride"`
	// LongestFirst, OnlyFirst or OnlySecond
	Strategy string `json:"strategy"`
	// Right cuts the end, Left the start
	Direction string `json:"direction"`
}

// How encodings are padded to one length, as tokenizer.json's padding writes it
type Padding struct {
	// Every encoding padded to the longest of the batch, or to Fixed when it is above zero
	Fixed      int
	Right      bool
	MultipleOf int
	PadID      int
	PadTypeID  int
	PadToken   string
}

func parseTruncation(raw json.RawMessage) (*Truncation, error) {
	if isNull(raw) {
		return nil, nil
	}
	t := &Truncation{Strategy: "LongestFirst", Direction: "Right"}
	if err := json.Unmarshal(raw, t); err != nil {
		return nil, fmt.Errorf("tokenizers: truncation: %w", err)
	}
	return t, nil
}

func parsePadding(raw json.RawMessage) (*Padding, error) {
	if isNull(raw) {
		return nil, nil
	}
	var doc struct {
		Strategy   json.RawMessage `json:"strategy"`
		Direction  string          `json:"direction"`
		MultipleOf *int            `json:"pad_to_multiple_of"`
		PadID      int             `json:"pad_id"`
		PadTypeID  int             `json:"pad_type_id"`
		PadToken   string          `json:"pad_token"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("tokenizers: padding: %w", err)
	}
	p := &Padding{Right: doc.Direction != "Left", PadID: doc.PadID, PadTypeID: doc.PadTypeID, PadToken: doc.PadToken}
	if doc.MultipleOf != nil {
		p.MultipleOf = *doc.MultipleOf
	}
	var fixed struct {
		Fixed int `json:"Fixed"`
	}
	if json.Unmarshal(doc.Strategy, &fixed) == nil {
		p.Fixed = fixed.Fixed
	}
	return p, nil
}

// The encoding cut to its first max ids, or its last when left is set, the rest in overflowing parts of max ids each, every part
// beginning with the stride ids before it, as Encoding::truncate does
func (e *Encoding) truncate(maxLen, stride int, left bool) error {
	n := len(e.IDs)
	if maxLen >= n {
		return nil
	}
	if maxLen == 0 {
		whole := *e
		*e = Encoding{Overflowing: []*Encoding{&whole}}
		return nil
	}
	if stride >= maxLen {
		return fmt.Errorf("tokenizers: a stride of %d is not below the %d ids left to each part", stride, maxLen)
	}
	step := maxLen - stride
	var ranges [][2]int
	if !left {
		for start := 0; start < n; start += step {
			stop := min(start+maxLen, n)
			ranges = append(ranges, [2]int{start, stop})
			if stop == n {
				break
			}
		}
	} else {
		for last := n - 1; last >= 0; last -= step {
			stop := last + 1
			start := max(stop-maxLen, 0)
			ranges = append(ranges, [2]int{start, stop})
			if start == 0 {
				break
			}
		}
	}
	part := func(r [2]int) *Encoding {
		out := &Encoding{IDs: e.IDs[r[0]:r[1]], Offsets: e.Offsets[r[0]:r[1]], Special: e.Special[r[0]:r[1]], TypeIDs: e.TypeIDs[r[0]:r[1]]}
		if e.Attention != nil {
			out.Attention = e.Attention[r[0]:r[1]]
		}
		return out
	}
	head := part(ranges[0])
	for _, r := range ranges[1:] {
		head.Overflowing = append(head.Overflowing, part(r))
	}
	*e = *head
	return nil
}

// Cuts one sequence or a pair to the truncation's length, as truncate_encodings does
func shorten(sequences []*Encoding, t Truncation) error {
	left := t.Direction == "Left"
	if t.MaxLength == 0 {
		for _, e := range sequences {
			if err := e.truncate(0, t.Stride, left); err != nil {
				return err
			}
		}
		return nil
	}
	total := 0
	for _, e := range sequences {
		total += e.Len()
	}
	if total <= t.MaxLength {
		return nil
	}
	remove := total - t.MaxLength
	switch t.Strategy {
	case "", "LongestFirst", "longest_first":
		if len(sequences) == 1 {
			return sequences[0].truncate(total-remove, t.Stride, left)
		}
		n1, n2 := sequences[0].Len(), sequences[1].Len()
		swap := n1 > n2
		if swap {
			n1, n2 = n2, n1
		}
		if n1 > t.MaxLength {
			n2 = n1
		} else {
			n2 = max(n1, t.MaxLength-n1)
		}
		if n1+n2 > t.MaxLength {
			n1 = t.MaxLength / 2
			n2 = n1 + t.MaxLength%2
		}
		if swap {
			n1, n2 = n2, n1
		}
		if err := sequences[0].truncate(n1, t.Stride, left); err != nil {
			return err
		}
		return sequences[1].truncate(n2, t.Stride, left)
	case "OnlyFirst", "only_first", "OnlySecond", "only_second":
		target := 0
		if t.Strategy == "OnlySecond" || t.Strategy == "only_second" {
			if len(sequences) < 2 {
				return errors.New("tokenizers: truncation of only the second sequence needs a pair")
			}
			target = 1
		}
		n := sequences[target].Len()
		if n <= remove {
			return errors.New("tokenizers: the sequence to truncate is shorter than what must be removed")
		}
		return sequences[target].truncate(n-remove, t.Stride, left)
	}
	return fmt.Errorf("tokenizers: truncation strategy %q is not one the format defines", t.Strategy)
}

// Pads every encoding, and what overflowed from it, to the batch's longest or to the fixed length, rounded up to the multiple
func Pad(encodings []*Encoding, p Padding) {
	length := p.Fixed
	if length <= 0 {
		for _, e := range encodings {
			length = max(length, e.Len())
		}
	}
	if p.MultipleOf > 0 && length%p.MultipleOf != 0 {
		length += p.MultipleOf - length%p.MultipleOf
	}
	for _, e := range encodings {
		e.pad(length, p)
	}
}

func (e *Encoding) pad(length int, p Padding) {
	for _, o := range e.Overflowing {
		o.pad(length, p)
	}
	if e.Attention == nil {
		e.Attention = make([]int, len(e.IDs))
		for i := range e.Attention {
			e.Attention[i] = 1
		}
	}
	missing := length - len(e.IDs)
	if missing <= 0 {
		return
	}
	ids, offsets, special, types, attention := make([]int, missing), make([][2]int, missing), make([]bool, missing), make([]int, missing),
		make([]int, missing)
	for i := range ids {
		ids[i], special[i], types[i] = p.PadID, true, p.PadTypeID
	}
	if p.Right {
		e.IDs, e.Offsets, e.Special = append(e.IDs, ids...), append(e.Offsets, offsets...), append(e.Special, special...)
		e.TypeIDs, e.Attention = append(e.TypeIDs, types...), append(e.Attention, attention...)
		return
	}
	e.IDs, e.Offsets, e.Special = append(ids, e.IDs...), append(offsets, e.Offsets...), append(special, e.Special...)
	e.TypeIDs, e.Attention = append(types, e.TypeIDs...), append(attention, e.Attention...)
}
