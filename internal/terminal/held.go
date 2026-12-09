package terminal

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

const (
	// Leading bytes of a value the end of a stream is searched for by, before a whole compare
	probeBytes = 16
	// Whole compares that may fail on one value before a single KMP pass takes over
	probeMisses = 32
)

// Text with every value held for the profile masked, the longest first across the vault fills and the secret sources, as a cut site needs
// before it cuts: a cut through a value leaves a piece that no later scrub matches
func Exact(profile, text string) string {
	if text == "" {
		return text
	}
	return maskHeld(text, redact.Held(profile))
}

// Publishes the password piped to sudo -S for the profile, so every later output of the profile masks it: sudo reads its line only when it
// asks, and with a cached ticket the line stays on stdin for whatever reads it next to print. Each distinct password gets an origin of its
// own that is never taken back, as a wrong password is often one typo off the right one and a background process can print a leftover
// line after the session forgot it. A known credential, so its floor is redact.KnownLeast
func PublishSudo(profile, password string) {
	if password == "" {
		return
	}
	sum := sha256.Sum256([]byte(password))
	redact.Publish(profile, "sudo-password:"+hex.EncodeToString(sum[:8]), map[string]string{"SUDO_PASSWORD": password}, redact.KnownLeast)
}

// Text with each value replaced by its mark in the order given, each over what the ones before left
func maskHeld(text string, values []redact.Value) string {
	for _, v := range values {
		if v.Text != "" && strings.Contains(text, v.Text) {
			text = strings.ReplaceAll(text, v.Text, v.Mark)
		}
	}
	return text
}

// Masks the values held for its profile in a stream fed piece by piece, a value split across two pieces too, by holding back the end of
// the stream while it could still be the start of a value. Only that end is held, so a live reader lags by nothing unless a value is
// being printed. Its owner's lock guards it
type scrubber struct {
	// Profile bound when the stream began, as the goroutine that feeds it runs for no profile of its own
	profile string
	// Raw end of the stream held back
	carry string
	plan  *heldPlan
}

func newScrubber(profile string) *scrubber {
	return &scrubber{profile: profile}
}

// The masked part of the stream so far that no later piece can still complete a value in. The values are read again on every piece, so
// one held from the middle of the stream on masks the pieces after it
func (s *scrubber) feed(text string) string {
	plan := s.current()
	raw := s.carry + text
	present := plan.present(raw)
	cut := releasePoint(raw, plan.candidates(raw[max(len(raw)-plan.longest, 0):]), present)
	s.carry = raw[cut:]
	return maskHeld(raw[:cut], present)
}

// Everything held back, masked with the values held now, as the stream ended or is shown whole
func (s *scrubber) flush() string {
	carry := s.carry
	s.carry = ""
	if carry == "" {
		return ""
	}
	return Exact(s.profile, carry)
}

// The raw end still held back, which seeds a reader that takes the stream over and is never a result
func (s *scrubber) held() string {
	return s.carry
}

// The plan of the values held now, made again only when they changed
func (s *scrubber) current() *heldPlan {
	values := redact.Held(s.profile)
	if s.plan == nil || !slices.Equal(s.plan.values, values) {
		s.plan = newPlan(values)
	}
	return s.plan
}

// The gates of one set of held values, which spare the search for every value a text can't hold
type heldPlan struct {
	// What redact.Held answered, the plan being made again when that changes
	values []redact.Value
	// The values to mask in their order, each with two of its runes
	signed []signedValue
	// Every rune of a signature, once
	gates []rune
	// The values by their first rune, longest first under each, and those runes in the order they first came
	first  map[rune][]string
	firsts []rune
	// Values that are not valid UTF-8, which no rune stands for, so the end of every stream is checked against them
	loose []string
	// Bytes of the longest value, at least 1
	longest int
}

// A held value and two of its runes, a text without either of which can't hold it
type signedValue struct {
	value redact.Value
	runes [2]rune
	// The value is not valid UTF-8, so every text is searched for it
	always bool
}

func newPlan(values []redact.Value) *heldPlan {
	p := &heldPlan{values: values, first: map[rune][]string{}, longest: 1}
	gated := map[rune]bool{}
	for _, v := range values {
		if v.Text == "" {
			continue
		}
		p.longest = max(p.longest, len(v.Text))
		if !utf8.ValidString(v.Text) {
			p.signed = append(p.signed, signedValue{value: v, always: true})
			p.loose = append(p.loose, v.Text)
			continue
		}
		runes := heldSignature(v.Text)
		p.signed = append(p.signed, signedValue{value: v, runes: runes})
		for _, r := range runes {
			if !gated[r] {
				gated[r] = true
				p.gates = append(p.gates, r)
			}
		}
		r, _ := utf8.DecodeRuneInString(v.Text)
		if _, ok := p.first[r]; !ok {
			p.firsts = append(p.firsts, r)
		}
		p.first[r] = append(p.first[r], v.Text)
	}
	return p
}

// Two runes a third and two thirds into the value's letters and digits, or into all of it when it has none. Any two of its runes would
// be right: these are rare enough in output to skip most searches
func heldSignature(value string) [2]rune {
	var pool []rune
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			pool = append(pool, r)
		}
	}
	if len(pool) == 0 {
		pool = []rune(value)
	}
	return [2]rune{pool[len(pool)/3], pool[2*len(pool)/3]}
}

// The values the text can hold, in their order: those whose two runes are both in it
func (p *heldPlan) present(text string) []redact.Value {
	if len(p.signed) == 0 {
		return nil
	}
	seen := make(map[rune]bool, len(p.gates))
	for _, r := range p.gates {
		if strings.ContainsRune(text, r) {
			seen[r] = true
		}
	}
	var out []redact.Value
	for _, s := range p.signed {
		if s.always || seen[s.runes[0]] && seen[s.runes[1]] {
			out = append(out, s.value)
		}
	}
	return out
}

// The values whose start the end of a stream can hold: those whose first rune is in its last bytes, as many as the longest value has
func (p *heldPlan) candidates(tail string) []string {
	out := slices.Clone(p.loose)
	for _, r := range p.firsts {
		if strings.ContainsRune(tail, r) {
			out = append(out, p.first[r]...)
		}
	}
	return out
}

// Where raw text can be cut so no later text can complete or lengthen a value before the cut: ahead of its longest end that is the start
// of one of the candidates, found in the raw text so a value that is itself the start of a longer one is held whole, then back past a
// match of a present value that straddles the cut
func releasePoint(text string, candidates []string, present []redact.Value) int {
	held := 0
	short := map[string]int{}
	for _, value := range candidates {
		held = max(held, prefixEnd(text, value, held, short))
	}
	return spanStart(text, present, len(text)-held)
}

// Start of the span maskHeld replaces that straddles the cut, else the cut. A replace masks each value leftmost and without overlap, the
// longest value first, a shorter one only outside the spans masked already, so those spans are disjoint and at most one straddles: the
// cut moves back once, by less than the longest value. Following every overlapping match instead would let a value that overlaps itself
// (12341234 in 1234 repeated) walk the cut to the start and hold the whole stream. The spans are found from the text's start, which is a
// span boundary as the last cut was
func spanStart(text string, present []redact.Value, cut int) int {
	var starts, ends []int
	for _, v := range present {
		size := len(v.Text)
		// A match starting at the cut or past it can't straddle it
		stop := min(cut+size-1, len(text))
		at := indexWithin(text, v.Text, 0, stop)
		for at >= 0 {
			end := at + size
			i, _ := slices.BinarySearch(starts, end)
			if i > 0 && ends[i-1] > at {
				// Inside a longer value's span, which its replace took first
				at = indexWithin(text, v.Text, at+1, stop)
				continue
			}
			if at < cut && cut < end {
				cut = at
				stop = min(cut+size-1, len(text))
				break
			}
			starts = slices.Insert(starts, i, at)
			ends = slices.Insert(ends, i, end)
			at = indexWithin(text, v.Text, end, stop)
		}
	}
	return cut
}

// Index of the first match of sub wholly inside text[from:to], -1 when there is none
func indexWithin(text, sub string, from, to int) int {
	if from > to {
		return -1
	}
	if at := strings.Index(text[from:to], sub); at >= 0 {
		return from + at
	}
	return -1
}

// Length of the longest end of text that is a proper start of value, when longer than least, else 0. Linear in the value's length: the
// ends are found by the value's first bytes, and a value whose start repeats through the text falls back to one KMP pass. Short keeps the
// ends shorter than that probe, which values with the same start share
func prefixEnd(text, value string, least int, short map[string]int) int {
	size := len(value)
	if min(size-1, len(text)) <= least {
		return 0
	}
	probe := value[:min(size-1, probeBytes)]
	misses := 0
	// Only an end shorter than the value is a proper start of it
	start := indexWithin(text, probe, max(len(text)-size+1, 0), len(text))
	for start >= 0 && len(text)-start > least {
		if strings.HasPrefix(value, text[start:]) {
			return len(text) - start
		}
		if misses++; misses > probeMisses {
			if found := kmpEnd(text[start+1:], value); found > least {
				return found
			}
			return 0
		}
		start = indexWithin(text, probe, start+1, len(text))
	}
	end, ok := short[probe]
	if !ok {
		end = kmpEnd(text[max(len(text)-len(probe)+1, 0):], probe)
		short[probe] = end
	}
	if end > least {
		return end
	}
	return 0
}

// Length of the longest end of tail that is a start of value, by the KMP failure function
func kmpEnd(tail, value string) int {
	if value == "" {
		return 0
	}
	failure := failureTable(value)
	matched := 0
	for i := 0; i < len(tail); i++ {
		if matched == len(value) {
			matched = failure[matched-1]
		}
		for matched > 0 && value[matched] != tail[i] {
			matched = failure[matched-1]
		}
		if value[matched] == tail[i] {
			matched++
		}
	}
	return matched
}

// For each start of value, the length of its longest proper end that is also a start of value
func failureTable(value string) []int {
	failure := make([]int, len(value))
	matched := 0
	for i := 1; i < len(value); i++ {
		for matched > 0 && value[i] != value[matched] {
			matched = failure[matched-1]
		}
		if value[i] == value[matched] {
			matched++
		}
		failure[i] = matched
	}
	return failure
}
