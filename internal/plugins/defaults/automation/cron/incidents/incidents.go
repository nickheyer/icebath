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
	"time"
)

// File of a profile's cron folder its incidents are kept in
const File = "incidents.json"

// States of an incident, closed the only one it never leaves
const (
	// A failure opened it and its notice was not sent yet
	Detected = "detected"
	// Its notice went out
	Alerted = "alerted"
	// A run of the job went well, which a failure of the same kind opens again
	Resolved = "resolved"
	// A person acknowledged it, so failures of its kind are no longer told
	Closed = "closed"
)

const (
	// Most characters of the error an incident keeps, and of it a signature reads
	MaxError     = 500
	maxSignature = 200
	// Incidents a profile keeps that are resolved or closed, the oldest let go past it
	kept = 200
)

// Kinds of failure, by the words of the error that name them, in the order they are tried
var kinds = []struct {
	kind  string
	words []*regexp.Regexp
}{
	{"rate_limit", words(`\b429\b`, "rate limit", "usage limit", "quota")},
	{"timeout", words("timeout", "timed out")},
	{"auth", words(`\b401\b`, "unauthorized", "authentication", "auth")},
	{"delivery", words("delivery", "deliver", "delivering")},
	{"config", words("config", "configuration", "validation")},
	{"script", words("script", "no_agent")},
	{"agent", words("agent", "model", "provider", "inference")},
}

// Patterns of words, those of a whole word as written and the others as text found anywhere
func words(patterns ...string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(patterns))
	for i, pattern := range patterns {
		if !strings.HasPrefix(pattern, `\b`) {
			pattern = regexp.QuoteMeta(pattern)
		}
		out[i] = regexp.MustCompile(pattern)
	}
	return out
}

var (
	// A length of time an error measured, which a signature masks so the same failure taking longer is the same
	duration = regexp.MustCompile(`\b\d+(?:\.\d+)?\s*(?:ms|s|secs?|seconds?|m|mins?|minutes?|h|hrs?|hours?)\b`)
	spaces   = regexp.MustCompile(`[\s\v\x{85}\p{Z}]+`)
)

// Error as signatures and kinds read it: its runs of whitespace one space, trimmed, lower case
func normal(text string) string {
	return strings.ToLower(strings.TrimSpace(spaces.ReplaceAllLiteralString(text, " ")))
}

// First n characters of a text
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

// Kind of failure an error names: rate_limit, timeout, auth, delivery, config, script, agent, else unknown
func Classify(text string) string {
	text = normal(text)
	if text == "" {
		return "unknown"
	}
	for _, entry := range kinds {
		for _, word := range entry.words {
			if word.MatchString(text) {
				return entry.kind
			}
		}
	}
	return "unknown"
}

// Signature of a failure of the job: twelve hex digits of the digest of the job's id and the first 200 characters of its error as signatures
// read it, the lengths of time it measured masked
func Signature(job, text string) string {
	masked := duration.ReplaceAllLiteralString(normal(text), "#s")
	sum := sha256.Sum256([]byte(job + head(masked, maxSignature)))
	return hex.EncodeToString(sum[:])[:12]
}

// Id of the incident of a job and signature
func ID(job, signature string) string {
	return head(job, 6) + "_" + signature
}

// One incident: the failures of one kind of one job, from the first to the last, with how it stands
type Incident struct {
	ID        string `json:"id"`
	Job       string `json:"job"`
	Signature string `json:"signature"`
	State     string `json:"state"`
	// Kind of failure, as Classify names them
	Kind  string    `json:"kind"`
	First time.Time `json:"first_seen"`
	Last  time.Time `json:"last_seen"`
	// When it was told, acknowledged and closed or resolved, zero for never
	Alerted time.Time `json:"alerted_at,omitzero"`
	Acked   time.Time `json:"acked_at,omitzero"`
	Closed  time.Time `json:"closed_at,omitzero"`
	// Error of the last failure, its secrets masked and cut to 500 characters, and the output its run kept
	Error  string `json:"error"`
	Output string `json:"output,omitempty"`
	// Failures it holds, and those since it was last told
	Failures int `json:"failures"`
	Since    int `json:"since_alert,omitempty"`
}

// Whether the incident is open: detected or alerted
func (i *Incident) Open() bool {
	return i.State == Detected || i.State == Alerted
}

// The incidents of a profile
type Book struct {
	Incidents []*Incident `json:"incidents"`
}

// Book read from what its file holds, an empty one for nothing or what does not read
func Read(data []byte) *Book {
	book := &Book{}
	if len(data) > 0 && json.Unmarshal(data, book) != nil {
		book = &Book{}
	}
	book.Incidents = slices.DeleteFunc(book.Incidents, func(i *Incident) bool { return i == nil })
	return book
}

// The book as its file keeps it
func (b *Book) Bytes() []byte {
	data, _ := json.MarshalIndent(b, "", "  ")
	return append(data, '\n')
}

// Incident of the id, nil for none
func (b *Book) Get(id string) *Incident {
	for _, i := range b.Incidents {
		if i.ID == id {
			return i
		}
	}
	return nil
}

// Notes a failure of the job with its error, masked by mask, and the output its run kept: the incident of its kind, made when there is
// none and opened again when it was resolved; and whether it is new or opened again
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

// Whether a failure under the incident is told: never once a person acknowledged it, always while it was not told yet, and once told again
// only after the gap given, every time for a gap of zero
func (i *Incident) Due(now time.Time, gap time.Duration) bool {
	switch i.State {
	case Closed, Resolved:
		return false
	case Alerted:
		return gap <= 0 || i.Alerted.IsZero() || now.Sub(i.Alerted) >= gap
	}
	return true
}

// Notes that the incident was told now, unless a person closed it meanwhile
func (b *Book) Told(id string, now time.Time) bool {
	i := b.Get(id)
	if i == nil || i.State == Closed {
		return false
	}
	i.State, i.Alerted, i.Since = Alerted, now, 0
	return true
}

// Resolves the open incidents of a job whose run went well; those it resolved
func (b *Book) Recovered(job string, now time.Time) []*Incident {
	var out []*Incident
	for _, i := range b.Incidents {
		if i.Job == job && i.Open() {
			i.State, i.Closed = Resolved, now
			out = append(out, i)
		}
	}
	return out
}

// Closes the incident as a person acknowledged it, so failures of its kind are no longer told; false for none, or one closed already
func (b *Book) Ack(id string, now time.Time) bool {
	i := b.Get(id)
	if i == nil || i.State == Closed {
		return false
	}
	i.State, i.Acked, i.Closed = Closed, now, now
	return true
}

// Forgets the incidents of a job that went
func (b *Book) Forget(job string) {
	b.Incidents = slices.DeleteFunc(b.Incidents, func(i *Incident) bool { return i.Job == job })
}

// Incidents of the job, every job's for none, newest activity first: open ones only when open is asked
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

// Lets go of the oldest incidents that are resolved or closed past what a profile keeps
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

// Words of a recurring job's failure notice once its failures in a row reach the threshold, empty below it or for a threshold of zero
func Nudge(streak, threshold int) string {
	if threshold <= 0 || streak < threshold {
		return ""
	}
	return "It failed " + plural(streak, "run") + " in a row, which is worth a look. Fix its prompt or settings, or pause it with /cron pause " +
		"or on the Jobs screen."
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}
