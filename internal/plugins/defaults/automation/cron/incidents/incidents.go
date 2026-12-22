package incidents

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// File is the incident store filename inside a profile's cron folder.
const File = "incidents.json"

// Incident lifecycle states. Closed is terminal.
const (
	// Failure recorded, alert not yet sent.
	Detected = "detected"
	// Alert sent.
	Alerted = "alerted"
	// Subsequent run succeeded. It reopens if the same failure recurs.
	Resolved = "resolved"
	// Acknowledged by user. Future occurrences stay silent.
	Closed = "closed"
)

const (
	// Maximum retained error runes and signature prefix length.
	MaxError     = 500
	maxSignature = 200
	// Maximum resolved or closed incidents retained per profile.
	kept = 200
)

// Ordered failure classification rules matched against normalized error text. A rule matches when a status code in codes appears as a
// whole word or a phrase in words appears anywhere.
var kinds = []struct {
	kind         string
	codes, words []string
}{
	{"rate_limit", []string{"429"}, []string{"rate limit", "usage limit", "quota"}},
	{"timeout", nil, []string{"timeout", "timed out"}},
	{"auth", []string{"401"}, []string{"unauthorized", "authentication", "auth"}},
	{"delivery", nil, []string{"delivery", "deliver", "delivering"}},
	{"config", nil, []string{"config", "configuration", "validation"}},
	{"script", nil, []string{"script", "no_agent"}},
	{"agent", nil, []string{"agent", "model", "provider", "inference"}},
}

// wordByte reports whether b is an ASCII letter, digit, or underscore, the bytes a regexp \b boundary counts as word characters.
func wordByte(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9' || b == '_'
}

// whole reports whether word appears in text with no word character directly before or after it, the way \bword\b matches.
func whole(text, word string) bool {
	for at := 0; ; {
		i := strings.Index(text[at:], word)
		if i < 0 {
			return false
		}
		start, end := at+i, at+i+len(word)
		if (start == 0 || !wordByte(text[start-1])) && (end == len(text) || !wordByte(text[end])) {
			return true
		}
		at = start + 1
	}
}

var (
	// Matches elapsed durations masked during signature hashing.
	duration = lazyRegexp(`\b\d+(?:\.\d+)?\s*(?:ms|s|secs?|seconds?|m|mins?|minutes?|h|hrs?|hours?)\b`)
	spaces   = lazyRegexp(`[\s\v\x{85}\p{Z}]+`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// normal collapses whitespace and lowercases error text for classification and hashing.
func normal(text string) string {
	return strings.ToLower(strings.TrimSpace(spaces().ReplaceAllLiteralString(text, " ")))
}

// head returns at most the first n runes of text.
func head(text string, n int) string {
	count := 0
	for at := range text {
		if count == n {
			return text[:at]
		}
		count++
	}
	return text
}

// Classify maps error text to a failure category, or "unknown" if no rule matches.
func Classify(text string) string {
	text = normal(text)
	if text == "" {
		return "unknown"
	}
	for _, entry := range kinds {
		for _, code := range entry.codes {
			if whole(text, code) {
				return entry.kind
			}
		}
		for _, word := range entry.words {
			if strings.Contains(text, word) {
				return entry.kind
			}
		}
	}
	return "unknown"
}

// Signature computes a 12-hex-digit hash from job ID and the first 200 normalized, duration-masked error runes.
func Signature(job, text string) string {
	masked := duration().ReplaceAllLiteralString(normal(text), "#s")
	sum := sha256.Sum256([]byte(job + head(masked, maxSignature)))
	return hex.EncodeToString(sum[:])[:12]
}

// ID builds an incident identifier from job ID and failure signature.
func ID(job, signature string) string {
	return head(job, 6) + "_" + signature
}

// Incident groups repeated failures of the same signature for a single job.
type Incident struct {
	ID        string `json:"id"`
	Job       string `json:"job"`
	Signature string `json:"signature"`
	State     string `json:"state"`
	// Failure category returned by Classify.
	Kind  string    `json:"kind"`
	First time.Time `json:"first_seen"`
	Last  time.Time `json:"last_seen"`
	// Timestamps for alerting, acknowledgement, and resolution/closure.
	Alerted time.Time `json:"alerted_at,omitzero"`
	Acked   time.Time `json:"acked_at,omitzero"`
	Closed  time.Time `json:"closed_at,omitzero"`
	// Sanitized, truncated error text and captured output from the latest failure.
	Error  string `json:"error"`
	Output string `json:"output,omitempty"`
	// Total failures and failures since the last alert.
	Failures int `json:"failures"`
	Since    int `json:"since_alert,omitempty"`
}

// Open reports whether the incident is in Detected or Alerted state.
func (i *Incident) Open() bool {
	return i.State == Detected || i.State == Alerted
}

// Book stores all incidents for a profile.
type Book struct {
	Incidents []*Incident `json:"incidents"`
}

// Read unmarshals an incident book from JSON bytes, returning an empty book if missing or invalid.
func Read(data []byte) *Book {
	book := &Book{}
	if len(data) > 0 && json.Unmarshal(data, book) != nil {
		book = &Book{}
	}
	book.Incidents = slices.DeleteFunc(book.Incidents, func(i *Incident) bool { return i == nil })
	return book
}

// Bytes marshals the incident book as indented JSON.
func (b *Book) Bytes() []byte {
	data, _ := json.MarshalIndent(b, "", "  ")
	return append(data, '\n')
}

// Get returns the incident with id, or nil if not found.
func (b *Book) Get(id string) *Incident {
	for _, i := range b.Incidents {
		if i.ID == id {
			return i
		}
	}
	return nil
}

// Failed records a job failure, creating or reopening the matching incident, and reports whether it is newly opened.
func (b *Book) Failed(job, text, output string, now time.Time, mask func(string) string) (*Incident, bool) {
	signature := Signature(job, text)
	id := ID(job, signature)
	stored := text
	if mask != nil {
		stored = mask(text)
	}
	stored = head(stored, MaxError)
	if i := b.Get(id); i != nil {
		fresh := i.State == Resolved
		if fresh {
			i.State, i.Alerted, i.Closed, i.Since = Detected, time.Time{}, time.Time{}, 0
		}
		i.Last, i.Error, i.Output = now, stored, output
		i.Failures++
		i.Since++
		return i, fresh
	}
	i := &Incident{ID: id, Job: job, Signature: signature, State: Detected, Kind: Classify(text), First: now, Last: now, Error: stored,
		Output: output, Failures: 1, Since: 1}
	b.Incidents = append(b.Incidents, i)
	b.prune()
	return i, true
}

// Due reports whether an alert should fire at now given the repeat alert interval gap.
func (i *Incident) Due(now time.Time, gap time.Duration) bool {
	switch i.State {
	case Closed, Resolved:
		return false
	case Alerted:
		return gap <= 0 || i.Alerted.IsZero() || now.Sub(i.Alerted) >= gap
	}
	return true
}

// Told records an alert for incident id unless it is already closed.
func (b *Book) Told(id string, now time.Time) bool {
	i := b.Get(id)
	if i == nil || i.State == Closed {
		return false
	}
	i.State, i.Alerted, i.Since = Alerted, now, 0
	return true
}

// Undelivered is the kind of an incident about a job's result that did not reach its delivery target while the run itself succeeded.
// It is keyed by the delivery lane rather than the refusal text, which varies per send, and only a delivery that arrives resolves it.
const Undelivered = "undelivered"

// Refused records that a run's result did not reach lane, creating or reopening the lane's incident, and reports whether it is newly
// opened.
func (b *Book) Refused(job, lane, text string, now time.Time, mask func(string) string) (*Incident, bool) {
	signature := Signature(job, "output delivery to "+lane+" failed")
	id := ID(job, signature)
	stored := text
	if mask != nil {
		stored = mask(text)
	}
	stored = head(stored, MaxError)
	if i := b.Get(id); i != nil {
		fresh := i.State == Resolved
		if fresh {
			i.State, i.Alerted, i.Closed, i.Since = Detected, time.Time{}, time.Time{}, 0
		}
		i.Last, i.Error = now, stored
		i.Failures++
		i.Since++
		return i, fresh
	}
	i := &Incident{ID: id, Job: job, Signature: signature, State: Detected, Kind: Undelivered, First: now, Last: now, Error: stored, Failures: 1,
		Since: 1}
	b.Incidents = append(b.Incidents, i)
	b.prune()
	return i, true
}

// Delivered resolves the job's open Undelivered incidents, after a result reached its targets, and returns them.
func (b *Book) Delivered(job string, now time.Time) []*Incident {
	var out []*Incident
	for _, i := range b.Incidents {
		if i.Job == job && i.Kind == Undelivered && i.Open() {
			i.State, i.Closed = Resolved, now
			out = append(out, i)
		}
	}
	return out
}

// Recovered resolves the job's open run failure incidents and returns the resolved slice. Undelivered incidents stay open, because a run
// that succeeds says nothing about whether its result is delivered.
func (b *Book) Recovered(job string, now time.Time) []*Incident {
	var out []*Incident
	for _, i := range b.Incidents {
		if i.Job == job && i.Kind != Undelivered && i.Open() {
			i.State, i.Closed = Resolved, now
			out = append(out, i)
		}
	}
	return out
}

// Ack marks open incident id as Closed so future failures of the same kind stay silent. It returns false and changes nothing when the
// incident is missing or no longer open, so a resolved incident keeps its state and a closed one its acknowledgement time.
func (b *Book) Ack(id string, now time.Time) bool {
	i := b.Get(id)
	if i == nil || !i.Open() {
		return false
	}
	i.State, i.Acked, i.Closed = Closed, now, now
	return true
}

// Forget removes all incidents belonging to job.
func (b *Book) Forget(job string) {
	b.Incidents = slices.DeleteFunc(b.Incidents, func(i *Incident) bool { return i.Job == job })
}

// Book.Of returns incidents filtered by job ID (or all jobs if empty) and open status, ordered newest activity first.
func (b *Book) Of(job string, open bool) []*Incident {
	var out []*Incident
	for _, i := range b.Incidents {
		if (job == "" || i.Job == job) && (!open || i.Open()) {
			out = append(out, i)
		}
	}
	slices.SortStableFunc(out, func(a, z *Incident) int { return cmp.Or(z.Last.Compare(a.Last), strings.Compare(z.ID, a.ID)) })
	return out
}

// prune drops the oldest resolved or closed incidents once their count exceeds kept.
func (b *Book) prune() {
	var done []*Incident
	for _, i := range b.Incidents {
		if !i.Open() {
			done = append(done, i)
		}
	}
	if len(done) <= kept {
		return
	}
	slices.SortFunc(done, func(a, z *Incident) int { return a.Last.Compare(z.Last) })
	gone := map[*Incident]bool{}
	for _, i := range done[:len(done)-kept] {
		gone[i] = true
	}
	b.Incidents = slices.DeleteFunc(b.Incidents, func(i *Incident) bool { return gone[i] })
}

// Nudge formats a repeated-failure alert notice once streak reaches threshold, or empty if below threshold or disabled.
func Nudge(streak, threshold int) string {
	if threshold <= 0 || streak < threshold {
		return ""
	}
	return "Failed " + plural(streak, "run") + " in a row. Check its prompt or settings, or pause it with /cron pause."
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}
