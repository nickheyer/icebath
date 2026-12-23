package server

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/safetext"
)

// noticesKept is the maximum number of notices retained in memory.
const noticesKept = 200

// noticeLife is how long a notice is retained before expiration.
const noticeLife = 24 * time.Hour

// notice represents a single message targeting a profile or all profiles when profile is empty.
type notice struct {
	seq     uint64
	profile string
	text    string
	at      time.Time
}

// Notices stores per-profile notices with per-reader read cursors so CLI commands do not consume window notices.
type Notices struct {
	mu    sync.Mutex
	next  uint64
	kept  []notice
	read  map[string]uint64
	heard []func(profile string)
	// Optional secret-masking hook invoked when reading notices.
	mask func(profile, text string) string
}

// Masking sets a callback that masks secrets in notices for the given profile (or all profiles when empty). The callback runs outside the lock.
func (n *Notices) Masking(mask func(profile, text string) string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.mask = mask
}

func newNotices() *Notices {
	return &Notices{read: map[string]uint64{}}
}

// Tell records a notice for profile, or all profiles if empty, stripping terminal escape sequences, control characters, and Unicode TAG characters.
// Unread duplicates are ignored.
func (n *Notices) Tell(profile, text string) {
	text = strings.TrimSpace(safetext.StripTags(safetext.SanitizeDisplay(text)))
	if text == "" {
		return
	}
	n.mu.Lock()
	// Skip duplicates that have not been read yet. Re-queue duplicates already seen by a reader.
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

// TellIn is an alias for Tell matching the notifier interface.
func (n *Notices) TellIn(profile, text string) {
	n.Tell(profile, text)
}

// OnTell registers a callback invoked with the target profile whenever a notice is added.
func (n *Notices) OnTell(fn func(profile string)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.heard = append(n.heard, fn)
}

// seen reports whether any reader for k.profile has already read k. Callers must hold n.mu.
func (n *Notices) seen(k notice) bool {
	for key, mark := range n.read {
		if mark >= k.seq && strings.HasSuffix(key, "\x00"+k.profile) {
			return true
		}
	}
	return false
}

// Read returns unread notices for profile and global notices in order, advancing the reader's cursor unless reader is empty.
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
