package sentencepiece

import (
	"bytes"
	"encoding/binary"
	"strings"
	"unicode/utf8"
)

const maxTrieResultsSize = 32

// normalizer applies a precompiled character map and whitespace normalization rules.
type normalizer struct {
	spec       Spec
	trie       []uint32
	normalized []byte
	// Used to pass user-defined symbols through unchanged; nil for denormalizers.
	table *pieceTable
	// Applies only the character map without spec whitespace rules (used for denormalization).
	bare bool
}

// newNormalizer parses a precompiled character map into a double-array trie and normalized string block.
func newNormalizer(spec Spec, blob []byte, table *pieceTable) (*normalizer, error) {
	n := &normalizer{spec: spec, table: table}
	if len(blob) == 0 {
		return n, nil
	}
	if len(blob) <= 4 {
		return nil, fail("Blob for normalization rule is broken.")
	}
	trieBlobSize := int(binary.LittleEndian.Uint32(blob))
	if trieBlobSize >= len(blob)-4 {
		return nil, fail("Trie data size exceeds the input blob size.")
	}
	if trieBlobSize < 1024 || trieBlobSize&0x3FF != 0 {
		return nil, fail("Trie data size is not divisible by 1024.")
	}
	blob = blob[4:]
	n.trie = make([]uint32, trieBlobSize/4)
	for i := range n.trie {
		n.trie[i] = binary.LittleEndian.Uint32(blob[4*i:])
	}
	n.normalized = blob[trieBlobSize:]
	if len(n.normalized) == 0 || n.normalized[len(n.normalized)-1] != 0 {
		return nil, fail("normalized block must be null terminated.")
	}
	return n, nil
}

func unitHasLeaf(u uint32) bool  { return (u>>8)&1 == 1 }
func unitValue(u uint32) uint32  { return u & (1<<31 - 1) }
func unitLabel(u uint32) uint32  { return u & (1<<31 | 0xFF) }
func unitOffset(u uint32) uint32 { return (u >> 10) << ((u & (1 << 9)) >> 6) }

// longestPrefix returns the byte length and value of the longest matching trie prefix within maxTrieResultsSize matches.
func (n *normalizer) longestPrefix(input string) (length int, value uint32) {
	if len(n.trie) == 0 {
		return 0, 0
	}
	pos := uint32(0)
	unit := n.trie[pos]
	pos ^= unitOffset(unit)
	results := 0
	for i := 0; i < len(input); i++ {
		pos ^= uint32(input[i])
		if int(pos) >= len(n.trie) {
			break
		}
		unit = n.trie[pos]
		if unitLabel(unit) != uint32(input[i]) {
			break
		}
		pos ^= unitOffset(unit)
		if unitHasLeaf(unit) {
			if int(pos) >= len(n.trie) {
				break
			}
			if results < maxTrieResultsSize && (length == 0 || i+1 > length) {
				length, value = i+1, unitValue(n.trie[pos])
			}
			results++
		}
	}
	return length, value
}

// normalizePrefix returns the normalized text and consumed byte count for the longest matching rule at the start of input.
func (n *normalizer) normalizePrefix(input string) (string, int) {
	if len(input) == 0 {
		return "", 0
	}
	if n.table != nil {
		if mblen, found := n.table.prefixMatch(input); found {
			return input[:mblen], mblen
		}
	}
	length, value := n.longestPrefix(input)
	if length == 0 || length > len(input) || int(value) >= len(n.normalized) {
		r, size := utf8.DecodeRuneInString(input)
		if r == utf8.RuneError && size != 3 {
			return "\xEF\xBF\xBD", 1
		}
		return input[:size], size
	}
	rest := n.normalized[value:]
	return string(rest[:bytes.IndexByte(rest, 0)]), length
}

// normalize returns the normalized text and an index slice mapping each output byte (plus one past the end) to its source offset in input.
func (n *normalizer) normalize(input string) (string, []int) {
	if len(input) == 0 {
		return "", []int{0}
	}
	spec := n.spec
	if n.bare {
		var out strings.Builder
		var orig []int
		consumed := 0
		for len(input) > 0 {
			sp, used := n.normalizePrefix(input)
			out.WriteString(sp)
			for range len(sp) {
				orig = append(orig, consumed)
			}
			consumed += used
			input = input[used:]
		}
		return out.String(), append(orig, consumed)
	}
	consumed := 0
	if spec.RemoveExtraWhitespaces {
		for len(input) > 0 {
			sp, used := n.normalizePrefix(input)
			if sp != " " {
				break
			}
			input = input[used:]
			consumed += used
		}
	}
	if len(input) == 0 {
		return "", []int{consumed}
	}
	ws := " "
	if spec.EscapeWhitespaces {
		ws = spaceSymbol
	}
	var out []byte
	var orig []int
	addWS := func() {
		out = append(out, ws...)
		for range len(ws) {
			orig = append(orig, consumed)
		}
	}
	if !spec.TreatWhitespaceAsSuffix && spec.AddDummyPrefix {
		addWS()
	}
	isPrevSpace := spec.RemoveExtraWhitespaces
	for len(input) > 0 {
		sp, used := n.normalizePrefix(input)
		for isPrevSpace && strings.HasPrefix(sp, " ") {
			sp = sp[1:]
		}
		if sp != "" {
			for i := 0; i < len(sp); i++ {
				if sp[i] == ' ' {
					addWS()
				} else {
					out = append(out, sp[i])
					orig = append(orig, consumed)
				}
			}
			isPrevSpace = strings.HasSuffix(sp, " ")
		}
		consumed += used
		input = input[used:]
		if !spec.RemoveExtraWhitespaces {
			isPrevSpace = false
		}
	}
	if spec.RemoveExtraWhitespaces {
		for bytes.HasSuffix(out, []byte(ws)) {
			length := len(out) - len(ws)
			out = out[:length]
			consumed = orig[length]
			orig = orig[:length]
		}
	}
	if spec.TreatWhitespaceAsSuffix && spec.AddDummyPrefix {
		addWS()
	}
	return string(out), append(orig, consumed)
}
