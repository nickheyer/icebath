package terminal

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

const (
	// Minimum prefix bytes probed before full comparison.
	probeBytes = 16
	// Maximum probe misses on one value before falling back to KMP.
	probeMisses = 32
)

// Exact masks all tracked secrets for profile (longest first) before truncation so partial fragments cannot leak.
func Exact(profile, text string) string {
	if text == "" {
		return text
	}
	return maskHeld(text, redact.Held(profile))
}

// PublishSudo registers a password piped to sudo -S so future output for profile masks it.
// Distinct passwords get permanent origins so leftover stdin lines or typos remain masked.
func PublishSudo(profile, password string) {
	if password == "" {
		return
	}
	sum := sha256.Sum256([]byte(password))
	redact.Publish(profile, "sudo-password:"+hex.EncodeToString(sum[:8]), map[string]string{"SUDO_PASSWORD": password}, redact.KnownLeast)
}

// maskHeld replaces each matching secret value in text with its placeholder in order.
func maskHeld(text string, values []redact.Value) string {
	for _, v := range values {
		if v.Text != "" && strings.Contains(text, v.Text) {
			text = strings.ReplaceAll(text, v.Text, v.Mark)
		}
	}
	return text
}

// scrubber incrementally masks tracked secrets across streamed chunks by buffering trailing bytes that could begin a secret.
// Guarded by its owner's lock.
type scrubber struct {
	// Profile ID captured at stream start because reader goroutines have no profile context.
	profile string
	// Trailing raw bytes buffered across chunks.
	carry string
	plan  *heldPlan
}

func newScrubber(profile string) *scrubber {
	return &scrubber{profile: profile}
}

// feed masks the safe prefix of buffered+text and retains any trailing bytes that could start a secret.
func (s *scrubber) feed(text string) string {
	plan := s.current()
	raw := s.carry + text
	present := plan.present(raw)
	cut := releasePoint(raw, plan.candidates(raw[max(len(raw)-plan.longest, 0):]), present)
	s.carry = raw[cut:]
	return maskHeld(raw[:cut], present)
}

// flush masks and clears any remaining buffered bytes at stream end.
func (s *scrubber) flush() string {
	carry := s.carry
	s.carry = ""
	if carry == "" {
		return ""
	}
	return Exact(s.profile, carry)
}

// held returns the unmasked trailing buffer for handoff to a background job reader.
func (s *scrubber) held() string {
	return s.carry
}

// current returns the cached redaction plan, rebuilding it when tracked values change.
func (s *scrubber) current() *heldPlan {
	values := redact.Held(s.profile)
	if s.plan == nil || !slices.Equal(s.plan.values, values) {
		s.plan = newPlan(values)
	}
	return s.plan
}

// heldPlan precomputes rune signatures and prefix indexes to skip unnecessary secret searches.
type heldPlan struct {
	// Snapshot of redact.Held used to build this plan.
	values []redact.Value
	// Secret values with two signature runes, ordered for replacement.
	signed []signedValue
	// Deduplicated set of all signature runes.
	gates []rune
	// Secret values grouped by first rune (longest first), with first runes in insertion order.
	first  map[rune][]string
	firsts []rune
	// Non-UTF-8 secret values checked against every stream tail.
	loose []string
	// Length in bytes of the longest secret value (minimum 1).
	longest int
}

// signedValue pairs a secret value with two signature runes for fast prefiltering.
type signedValue struct {
	value redact.Value
	runes [2]rune
	// True for non-UTF-8 values that must be checked unconditionally.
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

// heldSignature picks two runes at 1/3 and 2/3 into the alphanumeric characters (or all runes) for prefiltering.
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

// present returns secret values with both signature runes present in text, in replacement order.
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

// candidates returns secret values with a first rune appearing in tail.
func (p *heldPlan) candidates(tail string) []string {
	out := slices.Clone(p.loose)
	for _, r := range p.firsts {
		if strings.ContainsRune(tail, r) {
			out = append(out, p.first[r]...)
		}
	}
	return out
}

// releasePoint finds the safe cut index before any candidate prefix at the end of text,
// backing up before any matched secret straddling that cut.
func releasePoint(text string, candidates []string, present []redact.Value) int {
	held := 0
	short := map[string]int{}
	for _, value := range candidates {
		held = max(held, prefixEnd(text, value, held, short))
	}
	return spanStart(text, present, len(text)-held)
}

// spanStart backs cut up past any disjoint maskHeld replacement span straddling it.
// Checking only non-overlapping longest-first spans prevents self-overlapping values from dragging the cut to index 0.
func spanStart(text string, present []redact.Value, cut int) int {
	var starts, ends []int
	for _, v := range present {
		size := len(v.Text)
		// Matches starting at or after cut cannot straddle it.
		stop := min(cut+size-1, len(text))
		at := indexWithin(text, v.Text, 0, stop)
		for at >= 0 {
			end := at + size
			i, _ := slices.BinarySearch(starts, end)
			if i > 0 && ends[i-1] > at {
				// Skip matches inside a longer value's already-claimed span.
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

// indexWithin returns the index of sub completely inside text[from:to], or -1 if absent.
func indexWithin(text, sub string, from, to int) int {
	if from > to {
		return -1
	}
	if at := strings.Index(text[from:to], sub); at >= 0 {
		return from + at
	}
	return -1
}

// prefixEnd returns the longest suffix length in text that is a proper prefix of value (if > least),
// using short as a shared cache for short prefixes and falling back to KMP on repeated starts.
func prefixEnd(text, value string, least int, short map[string]int) int {
	size := len(value)
	if min(size-1, len(text)) <= least {
		return 0
	}
	probe := value[:min(size-1, probeBytes)]
	misses := 0
	// Only proper prefixes (shorter than value) need buffering.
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

// kmpEnd returns the longest suffix of tail that prefixes value using the KMP failure table.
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

// failureTable computes the KMP partial-match table for value.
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
