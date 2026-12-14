package tui

import (
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// Presence is what the window tells its server about the person in front of it.
type Presence struct {
	// Sessions lists the ids of the sessions the window shows, focused first.
	Sessions []string
	// Idle is how long ago the person last pressed a key, clicked, scrolled or pasted in the window.
	Idle time.Duration
	// Focused reports whether the terminal window has focus.
	Focused bool
}

// presence tracks the person's input and the window's focus for presence reports, the pane's resume record, and the tips the
// server sent. It is only touched on the UI loop.
type presence struct {
	// tell sends a presence report to the server; nil when nobody listens.
	tell func(Presence)
	// input is when the person last typed, clicked, scrolled or pasted.
	input   time.Time
	focused bool
	// sessions are the session ids of the last presence report.
	sessions []string
	// resumer holds the pane's OSC 7577 record; resume returns the command that brings this window back showing a session, or nil.
	// unresumable is set while the person's setting turns the record off.
	resumer     *tty.Resumer
	resume      func(session Shown) []string
	unresumable bool
	// folder is the working folder a resumed window starts in.
	folder string
	// tips are the startup tips; placeholder is the example prompt chosen once for empty message boxes.
	tips        []string
	placeholder string
	// seq numbers presence reports monotonically so background sends never land out of order.
	seq   uint64
	queue *presenceQueue
}

// presenceQueue serializes outbound presence RPCs, coalescing intermediate states to the newest report.
type presenceQueue struct {
	mu      sync.Mutex
	latest  uint64
	pending *Presence
	sending bool
}

func (q *presenceQueue) send(tell func(Presence), seq uint64, state Presence) {
	q.mu.Lock()
	if seq > q.latest {
		cp := state
		cp.Sessions = slices.Clone(state.Sessions)
		q.latest = seq
		q.pending = &cp
	}
	if q.sending {
		q.mu.Unlock()
		return
	}
	q.sending = true
	for {
		next := q.pending
		q.pending = nil
		if next == nil {
			q.sending = false
			q.mu.Unlock()
			return
		}
		q.mu.Unlock()
		tell(*next)
		q.mu.Lock()
	}
}

// touched records input from the person.
func (p *presence) touched() {
	p.input = time.Now()
}

// focus records the window gaining or losing focus and reports it.
func (k *Kit) focus(focused bool) tea.Cmd {
	k.presence.focused = focused
	if focused {
		k.presence.touched()
	}
	return k.reportPresence(true)
}

// reshown reports the window's presence when the sessions it shows changed since the last report.
func (k *Kit) reshown() tea.Cmd {
	return k.reportPresence(false)
}

// reportPresence sends the window's presence off the UI loop; unless always is set it sends only when the shown sessions changed.
func (k *Kit) reportPresence(always bool) tea.Cmd {
	tell := k.presence.tell
	if tell == nil {
		return nil
	}
	shown := k.Shown()
	sessions := make([]string, len(shown))
	for i, each := range shown {
		sessions[i] = each.ID
	}
	if !always && slices.Equal(sessions, k.presence.sessions) {
		return nil
	}
	k.presence.sessions = sessions
	k.presence.seq++
	seq := k.presence.seq
	if k.presence.queue == nil {
		k.presence.queue = &presenceQueue{}
	}
	q := k.presence.queue
	report := Presence{Sessions: slices.Clone(sessions), Idle: time.Since(k.presence.input), Focused: k.presence.focused}
	return Behind(func() func() tea.Cmd {
		q.send(tell, seq, report)
		return nil
	})
}

// ReportResume tells the terminal the command that brings this window back when it changed, for example after the window switched
// profiles. It does nothing when the terminal did not ask for resume reports.
func (k *Kit) ReportResume() tea.Cmd {
	return k.syncResume(false)
}

// Resumable turns the pane's resume record on or off as the person's setting says: off clears a record already reported, and on
// reports the command again.
func (k *Kit) Resumable(on bool) tea.Cmd {
	p := &k.presence
	if p.resumer == nil || p.resume == nil || p.unresumable == !on {
		return nil
	}
	p.unresumable = !on
	if on {
		return k.syncResume(false)
	}
	if sequence := p.resumer.Sync(nil, "", false); sequence != "" {
		return tea.Raw(sequence)
	}
	return nil
}

// syncResume writes the pane's resume record, the command that reopens this window on the session it shows first, through the
// program output; force reports it again even when unchanged, as after the program comes back from a suspend and the terminal may
// have lost it.
func (k *Kit) syncResume(force bool) tea.Cmd {
	p := &k.presence
	if p.resumer == nil || p.resume == nil || p.unresumable {
		return nil
	}
	var first Shown
	if shown := k.Shown(); len(shown) > 0 {
		first = shown[0]
	}
	if sequence := p.resumer.Sync(p.resume(first), p.folder, force); sequence != "" {
		return tea.Raw(sequence)
	}
	return nil
}

// Tips stores the startup tips and empty message box examples the server sent, choosing the example once so it stays put on screen.
func (k *Kit) Tips(tips, placeholders []string) {
	k.presence.tips = slices.Clone(tips)
	if k.presence.placeholder == "" && len(placeholders) > 0 {
		k.presence.placeholder = placeholders[rand.IntN(len(placeholders))]
	}
}

// Tip returns a random startup tip, or "" before the server sent any.
func (k *Kit) Tip() string {
	if len(k.presence.tips) == 0 {
		return ""
	}
	return k.presence.tips[rand.IntN(len(k.presence.tips))]
}

// Placeholder returns the example prompt for empty message boxes, or "" before the server sent any.
func (k *Kit) Placeholder() string {
	return k.presence.placeholder
}
