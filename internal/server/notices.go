package server

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Most notices kept at once. The oldest go first
const noticesKept = 200

// How long a notice is kept
const noticeLife = 24 * time.Hour

// One notice, for one profile or for every profile when profile is empty
type notice struct {
	seq     uint64
	profile string
	text    string
	at      time.Time
}

// Notices stores notices per profile with a read mark per reader, so each window shows each notice once and a command never consumes a
// window's notice
type Notices struct {
	mu    sync.Mutex
	next  uint64
	kept  []notice
	read  map[string]uint64
	heard []func(profile string)
	// What masks the secrets of a notice's profile, every profile's for one told to all, as a reader takes it. nil for nothing
	mask func(profile, text string) string
}

// Has every notice masked by mask as a reader takes it, as it leaves the process then: by the secrets of its profile, those of every
// profile for one told to all. mask is called holding no lock
func (n *Notices) Masking(mask func(profile, text string) string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.mask = mask
}

func newNotices() *Notices {
	return &Notices{read: map[string]uint64{}}
}

// Adds a notice for the profile, or for every profile when it is empty. A duplicate still kept is skipped. A notice can quote what a
// server or another program said, and every client shows it, a command on its terminal too, so it loses every escape sequence and
// control character that could clear the screen, retitle the window or hide a line, and its Unicode TAG characters, which a terminal
// shows as nothing and a model reads as text
func (n *Notices) Tell(profile, text string) {
	text = strings.TrimSpace(term.StripTags(term.SanitizeDisplay(text)))
	if text == "" {
		return
	}
	n.mu.Lock()
	// A repeat no reader has read yet is the same notice. One a reader read already is told again, as a new notice
	if i := slices.IndexFunc(n.kept, func(k notice) bool { return k.profile == profile && k.text == text }); i >= 0 {
		if !n.seen(n.kept[i]) {
			n.mu.Unlock()
			return
		}
		n.kept = slices.Delete(n.kept, i, i+1)
	}
	n.next++
	n.kept = append(n.kept, notice{seq: n.next, profile: profile, text: text, at: time.Now()})
	if len(n.kept) > noticesKept {
		n.kept = slices.Delete(n.kept, 0, len(n.kept)-noticesKept)
	}
	heard := slices.Clone(n.heard)
	n.mu.Unlock()
	for _, fn := range heard {
		fn(profile)
	}
}

// Same as Tell, for features that take a teller with this method name
func (n *Notices) TellIn(profile, text string) {
	n.Tell(profile, text)
}

// Calls fn with the profile of each new notice
func (n *Notices) OnTell(fn func(profile string)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.heard = append(n.heard, fn)
}

// Whether a reader read the notice already, n.mu held
func (n *Notices) seen(k notice) bool {
	for key, mark := range n.read {
		if mark >= k.seq && strings.HasSuffix(key, "\x00"+k.profile) {
			return true
		}
	}
	return false
}

// Unread notices of the profile and of every profile, oldest first, marked read for the reader. An empty reader, such as a command, marks
// nothing
func (n *Notices) Read(profile, reader string) []string {
	n.mu.Lock()
	n.kept = slices.DeleteFunc(n.kept, func(k notice) bool { return time.Since(k.at) > noticeLife })
	every, own := reader+"\x00", reader+"\x00"+profile
	var taken []notice
	for _, k := range n.kept {
		if k.profile == "" && k.seq > n.read[every] || k.profile != "" && k.profile == profile && k.seq > n.read[own] {
			taken = append(taken, k)
		}
	}
	if reader != "" {
		n.read[every], n.read[own] = n.next, n.next
	}
	mask := n.mask
	n.mu.Unlock()
	var out []string
	for _, k := range taken {
		if mask != nil {
			k.text = mask(k.profile, k.text)
		}
		out = append(out, k.text)
	}
	return out
}
