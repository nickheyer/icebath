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

// Urgency indicates how urgently a card requests attention and sets its frame glow color.
type Urgency int

const (
	Calm Urgency = iota
	// Pulse indicates an item waiting for user input, such as an approval.
	Pulse
	// Alarm indicates an error or failure.
	Alarm
)

// Level is a notification severity, controlling its icon, color, and bell count.
type Level int

const (
	Info Level = iota
	Success
	Warn
	Error
)

// DefaultToastTTL is the default display duration for a toast.
const DefaultToastTTL = 4 * time.Second

type intentKind int

const (
	intentClose intentKind = iota
	intentAttention
	intentDismiss
	intentToast
)

// Intent is a window manager request returned by a card as a tea.Cmd and intercepted by the manager.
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

// RequestClose asks the manager to close from.
func RequestClose(from Card) tea.Cmd { return intent(Intent{From: from, kind: intentClose}) }

// RequestDismissOf asks the manager to dismiss from if it is still the active overlay or sheet.
func RequestDismissOf(from Card) tea.Cmd { return intent(Intent{From: from, kind: intentDismiss}) }

// Notify logs a notification and displays a toast for the default duration.
func Notify(text string, level Level) tea.Cmd {
	return intent(Intent{kind: intentToast, text: text, level: level, ttl: DefaultToastTTL})
}

// handleIntent executes an Intent returned by a card.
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

// toast is an animated notification banner in the top-right corner of the stage.
type toast struct {
	// note backs this toast in the notification log.
	note *note
	// until is the expiration timestamp; while paused on hover, rest stores the remaining duration.
	until  time.Time
	paused bool
	rest   time.Duration
	// x animates horizontal slide-in/out (0 visible, 1 off-screen); y animates the vertical stack row.
	x, y anim.Value
	gone bool
	// drawn caches the toast's rows.
	drawn toastLook
}

// toastTickMsg triggers expiration checks for due toasts.
type toastTickMsg struct{ at time.Time }

// toastGrace is the minimum remaining display time after the pointer leaves a toast.
const toastGrace = 1500 * time.Millisecond

// toastEnd describes why a toast was dismissed and determines its final read state.
type toastEnd int

const (
	// toastExpired indicates normal timeout.
	toastExpired toastEnd = iota
	// toastClicked indicates dismissal by user click.
	toastClicked
	// toastPushed indicates eviction by newer toasts.
	toastPushed
	// toastTaken indicates removal because the tray opened or notifications cleared.
	toastTaken
)

// toastLife scales toast duration by text length: DefaultToastTTL plus 50ms per rune over 60, capped at 12s.
func toastLife(text string) time.Duration {
	extra := max(utf8.RuneCountInString(text)-60, 0)
	return min(DefaultToastTTL+time.Duration(extra)*50*time.Millisecond, 12*time.Second)
}

// Toast records a notification and shows a toast for ttl (scaled automatically when 0 or DefaultToastTTL), or logs it directly when the
// tray is open, silenced, or too narrow.
func (m *Model) Toast(text string, level Level, ttl time.Duration) tea.Cmd {
	// Strip terminal escapes, control characters, bidi overrides, and TAG runes, replacing tabs with spaces.
	text = strings.TrimSpace(strings.ReplaceAll(term.StripToolMetadata(term.SanitizeDisplay(text)), "\t", " "))
	if text == "" {
		return nil
	}
	// Scale default duration to text length.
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
	// Place new toasts at the bottom of the stack without shifting existing ones.
	m.stackToasts()
	t.y.Snap()
	m.crowdToasts()
	return tea.Batch(m.wake(), m.armToasts())
}

// liveToasts returns active toasts that are not dismissing, oldest first.
func (m *Model) liveToasts() []*toast {
	out := make([]*toast, 0, len(m.toasts))
	for _, t := range m.toasts {
		if !t.gone {
			out = append(out, t)
		}
	}
	return out
}

// crowdToasts evicts the oldest non-hovered toast whenever the stack exceeds maxToasts or stage height.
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

// dismissToast animates a toast off-screen (or removes it immediately when motion is disabled) and updates its note's read state.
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

// pruneToasts dismisses any unpaused expired toasts and returns true if any were dismissed.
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

// armToasts schedules a tick for the earliest unpaused toast expiration if none is already scheduled sooner.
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

// takeToastTick schedules a toast tick if a toast resumed during the frame.
func (m *Model) takeToastTick() tea.Cmd {
	if !m.toastDue {
		return nil
	}
	m.toastDue = false
	return m.armToasts()
}

// hoverToasts pauses the hovered toast, resumes the unhovered toast with at least toastGrace, and returns true if hover changed.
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

// dropToasts removes dismissed toasts whose slide-out animation has finished.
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

// stackToasts updates target Y rows for all toasts, spaced by space.Gap.
func (m *Model) stackToasts() {
	y := m.toastTop()
	for _, t := range m.toasts {
		t.y.Set(float64(y))
		y += m.toastRows(t).h + space.Gap
	}
}

// stepToasts advances toast slide and stack animations, dropping finished toasts and updating hover state.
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
	// Re-evaluate hover after movement and schedule a tick if a toast unpaused.
	if m.hoverToasts() {
		m.toastDue = true
	}
	return moving
}

// RequestAttention sets the card's frame urgency until focused (Calm clears it).
func RequestAttention(from Card, u Urgency) tea.Cmd {
	return intent(Intent{From: from, kind: intentAttention, urgency: u})
}
