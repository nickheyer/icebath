package wm

import (
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/anim"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
)

// How urgently a card wants attention, driving the color its frame glows with
type Urgency int

const (
	Calm Urgency = iota
	// Something waits on the user, such as an approval
	Pulse
	// Something failed
	Alarm
)

// Level is a notification's severity, which its mark, its color and the bell's count show.
type Level int

const (
	Info Level = iota
	Success
	Warn
	Error
)

// DefaultToastTTL is a toast's default life.
const DefaultToastTTL = 4 * time.Second

type intentKind int

const (
	intentClose intentKind = iota
	intentAttention
	intentDismiss
	intentToast
)

// Intent is a request that a card makes to the manager. It arrives as a message that the manager handles itself instead of passing it to
// a card.
type Intent struct {
	From    Card
	kind    intentKind
	urgency Urgency
	text    string
	level   Level
	ttl     time.Duration
}

func intent(in Intent) tea.Cmd {
	return func() tea.Msg { return in }
}

// Asks the manager to close the card
func RequestClose(from Card) tea.Cmd { return intent(Intent{From: from, kind: intentClose}) }

// Asks the manager to drop the overlay while it is still the card asking
func RequestDismissOf(from Card) tea.Cmd { return intent(Intent{From: from, kind: intentDismiss}) }

// Notify asks the manager to log a notification and show it as a toast for the default life.
func Notify(text string, level Level) tea.Cmd {
	return intent(Intent{kind: intentToast, text: text, level: level, ttl: DefaultToastTTL})
}

// Carries out an intent a card returned
func (m *Model) handleIntent(in Intent) tea.Cmd {
	switch in.kind {
	case intentToast:
		return m.Toast(in.text, in.level, in.ttl)
	case intentDismiss:
		if m.Attached(in.From) {
			return m.Detach(in.From)
		}
		if in.From != nil && (m.overlay == nil || m.overlay.card != in.From) {
			return nil
		}
		return m.Dismiss()
	}
	e := m.entryOf(in.From)
	if s := m.sheetEntry(in.From); e == nil && s != nil {
		e = s.host
	}
	if e == nil {
		return nil
	}
	switch in.kind {
	case intentClose:
		if g, grouped := e.card.(*Tabs); grouped && e.card != in.From {
			return m.closeTab(e, g, in.From)
		}
		return m.closeEntry(e)
	case intentAttention:
		return m.attention(e, in.urgency)
	}
	return nil
}

// toast is a notification shown in the stage's top right corner for a while. It slides in from the screen's right side, and slides out
// after its time is up or a click dismisses it.
type toast struct {
	// note is the notification on the toast, which the log keeps.
	note *note
	// until is the time the toast leaves. While the pointer rests on the toast, the toast is paused, and rest has its remaining time.
	until  time.Time
	paused bool
	rest   time.Duration
	// x is the toast's slide toward the screen's right side, zero while the toast rests and one when it is out of sight. y is the toast's
	// top screen row, which glides to the toast's place in the stack.
	x, y anim.Value
	gone bool
	// drawn caches the toast's rows.
	drawn toastLook
}

// toastTickMsg asks the manager to send out the expired toasts. at is the tick's due time.
type toastTickMsg struct{ at time.Time }

// toastGrace is the least time a toast stays after the pointer leaves it.
const toastGrace = 1500 * time.Millisecond

// toastEnd is the reason a toast leaves, which decides whether its notification counts as seen.
type toastEnd int

const (
	// toastExpired is an expired toast.
	toastExpired toastEnd = iota
	// toastClicked is a toast the user clicked.
	toastClicked
	// toastPushed is a toast that newer toasts pushed out of the stack before its time was up.
	toastPushed
	// toastTaken is a toast that the tray took down, because the tray shows its notification, or that a clear removed.
	toastTaken
)

// toastLife returns a toast's default life for the text: the base life, plus 50 milliseconds for every character after the sixtieth, up
// to twelve seconds.
func toastLife(text string) time.Duration {
	extra := max(utf8.RuneCountInString(text)-60, 0)
	return min(DefaultToastTTL+time.Duration(extra)*50*time.Millisecond, 12*time.Second)
}

// Toast logs a notification and shows it as a toast for ttl, the default life when ttl is zero. A notification that arrives while the tray
// is open shows at the top of the tray instead, and one that arrives while toasts are silenced, or on a screen too small for a toast,
// only enters the log, where the bell counts it. Every toast and every notification in the log comes through here, Notify too.
func (m *Model) Toast(text string, level Level, ttl time.Duration) tea.Cmd {
	// A toast can quote a stored title, a path or a reason a server gave. term.SanitizeDisplay removes the escape sequences and control
	// characters that could restyle the screen or hide a line behind a carriage return, term.StripToolMetadata removes the bidi controls
	// that would turn the text around and the TAG characters a terminal never shows, and a tab becomes a space, which takes one column
	text = strings.TrimSpace(strings.ReplaceAll(term.StripToolMetadata(term.SanitizeDisplay(text)), "\t", " "))
	if text == "" {
		return nil
	}
	// The default life is long enough to read the toast in: a longer sentence stays longer
	if ttl <= 0 || ttl == DefaultToastTTL {
		ttl = toastLife(text)
	}
	narrow := m.width > 0 && !m.toastRoom()
	n := &note{text: text, level: level, at: m.now()}
	switch {
	case m.tray.on && !m.blurred:
		n.state = noteSeen
	case m.tray.on, m.silenced, narrow, m.blurred:
		n.state = noteUnseen
	}
	m.record(n)
	m.owed = true
	if m.tray.on {
		m.trayAdded(n)
		return tea.Batch(m.wake(), m.trayTick())
	}
	if m.silenced || narrow {
		return m.wake()
	}
	now := m.now()
	for _, existing := range m.liveToasts() {
		if existing.note != nil && existing.note.text == text && existing.note.level == level {
			existing.until = now.Add(ttl)
			existing.note.at = now
			m.owed = true
			return tea.Batch(m.wake(), m.armToasts())
		}
	}
	t := &toast{note: n, until: now.Add(ttl), x: anim.NewValueWith(1, anim.Snappy), y: anim.NewValueWith(0, anim.Snappy)}
	t.x.Set(0)
	if m.motion == 0 {
		t.x.Snap()
	}
	m.toasts = append(m.toasts, t)
	// A new toast takes the place under the others, so none of them moves for it
	m.stackToasts()
	t.y.Snap()
	m.crowdToasts()
	return tea.Batch(m.wake(), m.armToasts())
}

// liveToasts returns the toasts that have not started leaving, oldest first.
func (m *Model) liveToasts() []*toast {
	out := make([]*toast, 0, len(m.toasts))
	for _, t := range m.toasts {
		if !t.gone {
			out = append(out, t)
		}
	}
	return out
}

// crowdToasts pushes out old toasts, oldest first, while more than maxToasts show or the stack runs past the screen's bottom row. The newest
// toast always stays, and the toast under the pointer stays unless no other toast is older. A pushed-out toast leaves its notification
// unseen in the log.
func (m *Model) crowdToasts() {
	for {
		live := m.liveToasts()
		if len(live) <= 1 {
			return
		}
		tall := space.Gap * (len(live) - 1)
		for _, t := range live {
			tall += m.toastRows(t).h
		}
		if len(live) <= maxToasts && (m.height == 0 || tall <= m.height-m.toastTop()) {
			return
		}
		out := live[0]
		for _, t := range live[:len(live)-1] {
			if t != m.toastHot {
				out = t
				break
			}
		}
		m.dismissToast(out, toastPushed)
	}
}

// dismissToast sends a toast off the screen's right side, and drops it immediately when motion is off. It also settles its notification's
// seen state: a click, the tray and a clear see it, a pushed-out toast leaves it unseen, and an expired toast sees an info or a success
// and leaves a warning or an error unseen. A notification that was unseen on arrival stays unseen until a click, the tray or a clear sees
// it.
func (m *Model) dismissToast(t *toast, end toastEnd) {
	if t.gone {
		return
	}
	t.gone, t.paused = true, false
	if n := t.note; n != nil {
		switch {
		case end == toastClicked || end == toastTaken:
			n.state = noteSeen
		case n.state != noteShowing:
		case end == toastPushed || n.level == Warn || n.level == Error:
			n.state = noteUnseen
		default:
			n.state = noteSeen
		}
	}
	if m.toastHot == t {
		m.toastHot = nil
	}
	t.x.Use(anim.Snappy)
	t.x.Set(1)
	m.owed = true
	if m.motion == 0 {
		t.x.Snap()
		m.dropToasts()
	}
}

// pruneToasts sends out every expired toast that is not paused, and reports whether any toast left.
func (m *Model) pruneToasts() bool {
	now := m.now()
	left := false
	for _, t := range m.liveToasts() {
		if !t.paused && !now.Before(t.until) {
			m.dismissToast(t, toastExpired)
			left = true
		}
	}
	return left
}

// armToasts asks for a tick at the time the next toast leaves, unless a tick at that time or sooner is on its way. It returns nil while
// no toast waits to leave.
func (m *Model) armToasts() tea.Cmd {
	var next time.Time
	for _, t := range m.toasts {
		if !t.gone && !t.paused && (next.IsZero() || t.until.Before(next)) {
			next = t.until
		}
	}
	if next.IsZero() || !m.toastWake.IsZero() && !m.toastWake.After(next) {
		return nil
	}
	m.toastWake = next
	return tea.Tick(max(next.Sub(m.now()), 0), func(time.Time) tea.Msg { return toastTickMsg{at: next} })
}

// takeToastTick returns the tick for a toast that started its time again during a frame, and nil otherwise.
func (m *Model) takeToastTick() tea.Cmd {
	if !m.toastDue {
		return nil
	}
	m.toastDue = false
	return m.armToasts()
}

// hoverToasts pauses the live toast under the pointer and restarts the time of the toast the pointer left, with at least toastGrace left.
// It reports whether the toast under the pointer changed, which lights or darkens its close mark.
func (m *Model) hoverToasts() bool {
	var hot *toast
	if x, y, _, ok := m.Pointer(); ok {
		if t := m.toastAt(x, y); t != nil && !t.gone {
			hot = t
		}
	}
	if hot == m.toastHot {
		return false
	}
	now := m.now()
	if old := m.toastHot; old != nil && old.paused {
		old.paused, old.until = false, now.Add(max(old.rest, toastGrace))
	}
	if hot != nil && !hot.paused {
		hot.paused, hot.rest = true, hot.until.Sub(now)
	}
	m.toastHot = hot
	m.owed = true
	return true
}

// Forgets the toasts that have slid out of sight
func (m *Model) dropToasts() {
	keep := m.toasts[:0]
	for _, t := range m.toasts {
		if !t.gone || !t.x.Settled() {
			keep = append(keep, t)
		}
	}
	clear(m.toasts[len(keep):])
	m.toasts = keep
}

// stackToasts points every toast at its place in the stack: the first at the stage's top row, each next one space.Gap rows under the one
// before it. A toast on its way out keeps its place until it is out of sight.
func (m *Model) stackToasts() {
	y := m.toastTop()
	for _, t := range m.toasts {
		t.y.Set(float64(y))
		y += m.toastRows(t).h + space.Gap
	}
}

// stepToasts slides every toast and glides it to its place in the stack. A slide rests once the toast shows in its target cell, where its
// fade looks the same as at its end, and a glide rests on its row. The toasts under a toast that went glide up into its place.
func (m *Model) stepToasts(dt float64) bool {
	m.stackToasts()
	moving := false
	for _, t := range m.toasts {
		if m.motion == 0 {
			t.x.Snap()
			t.y.Snap()
			continue
		}
		moving = t.x.StepLevels(dt/m.motion, float64(m.toastRows(t).w+m.edgeX())) || moving
		moving = t.y.StepCells(dt/m.motion) || moving
	}
	if n := len(m.toasts); n > 0 {
		m.dropToasts()
		if len(m.toasts) != n {
			m.stackToasts()
			for _, t := range m.toasts {
				if m.motion == 0 {
					t.y.Snap()
				} else if t.y.Pos != t.y.Target {
					moving = true
				}
			}
		}
	}
	// A toast that slid or glided under the pointer waits for it, and one that moved away from it starts its time again
	if m.hoverToasts() {
		m.toastDue = true
	}
	return moving
}

// Asks the manager to glow the card with the urgency until it is focused, Calm clearing it
func RequestAttention(from Card, u Urgency) tea.Cmd {
	return intent(Intent{From: from, kind: intentAttention, urgency: u})
}
