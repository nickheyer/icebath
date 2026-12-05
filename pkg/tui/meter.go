package tui

import (
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const (
	// Span the readout counts frames over, so its rate is the frames of the last second
	meterSpan = time.Second
	// How often the readout looks whether what it would show changed, drawing again only then
	meterRefresh = 250 * time.Millisecond
	// Frames of the log waiting for the file. A log that can't keep up loses frames rather than slowing the app
	meterBacklog = 512
	// Bytes the frame log grows to before it is turned over, the one before kept beside it
	frameLogSize = 64 << 20
	// Time a frame may take for the app to hold 60 and 30 frames a second
	smoothFrame = time.Second / 60
	steadyFrame = time.Second / 30
)

// Time for the readout to be drawn again with the frames since
type readoutMsg struct{}

// One frame the terminal got
type frameTime struct {
	at   time.Time
	took time.Duration
}

// Listener of the frames the terminal got, behind the frame rate readout and the frame log, each on when its setting asks. The renderer
// only hands it each frame: the readout is drawn again on a timer of its own, only when what it shows changed, and the log is written by a
// goroutine of its own
type meter struct {
	mu     sync.Mutex
	shown  bool
	frames []frameTime
	total  uint64
	// A message other than the readout's own reached the app since the last frame, so the next frame is one of the app's. A frame drawn
	// only for the readout is left out of it, so an idle app's readout comes to rest
	stirred bool
	// Text of the readout as it was last painted
	painted string
	// The numbers the readout was last worded for, its words and their tone, and whether it was worded yet
	read   meterRead
	words  string
	level  wm.Level
	worded bool
	// Frames faster than this stay out of the log
	floor time.Duration
	path  string
	// Frames on their way to the log, nil without the log or once it is closed
	logged chan tty.FrameStat
	writer sync.WaitGroup
	// Closed as the app ends, stopping the readout's timer
	done chan struct{}
	// kick wakes the readout's timer for a counted frame.
	kick chan struct{}
}

// Meter the options ask for, nil when they ask for neither the readout nor the log
func newMeter(o Options) *meter {
	if !o.FrameRate && !o.FrameLog {
		return nil
	}
	m := &meter{shown: o.FrameRate, floor: max(o.FrameLogFloor, 0), path: o.FrameLogFile, done: make(chan struct{}), kick: make(chan struct{}, 1)}
	if o.FrameLog && o.FrameLogFile != "" {
		m.logged = make(chan tty.FrameStat, meterBacklog)
	}
	return m
}

// Function the renderer tells of every frame, nil without a meter so the renderer measures nothing
func (m *meter) listener() func(tty.FrameStat) {
	if m == nil {
		return nil
	}
	return m.frame
}

// Starts the log's writer and the readout's timer, which has the app send itself a message to draw the readout again once what it shows
// changed
func (m *meter) start(send func(tea.Msg)) {
	if m == nil {
		return
	}
	if m.logged != nil {
		m.writer.Go(func() { writeFrames(m.path, m.logged) })
	}
	if m.shown {
		go m.follow(send)
	}
}

// follow draws the readout again when its text changes.
// It sleeps until a counted frame comes or the span's oldest frame ages out.
// It looks at most once per meterRefresh, so an idle app wakes nothing.
func (m *meter) follow(send func(tea.Msg)) {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	var looked, armedAt time.Time
	arm := func(at time.Time) {
		if armedAt.IsZero() || at.Before(armedAt) {
			armedAt = at
			timer.Reset(time.Until(at))
		}
	}
	for {
		select {
		case <-m.done:
			return
		case <-m.kick:
			arm(looked.Add(meterRefresh))
			continue
		case <-timer.C:
			armedAt = time.Time{}
		}
		looked = time.Now()
		if text, _ := m.reading(); text != m.shownText() {
			send(readoutMsg{})
		}
		if oldest, ok := m.oldest(); ok {
			arm(later(oldest.Add(meterSpan), looked.Add(meterRefresh)))
		}
	}
}

// later returns the later of two times.
func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// oldest returns when the span's oldest frame was drawn, or false.
func (m *meter) oldest() (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.frames) == 0 {
		return time.Time{}, false
	}
	return m.frames[0].at, true
}

// Notes that a message of the app's own reached it, so the frame drawn next counts in the readout
func (m *meter) stir() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.stirred = true
	m.mu.Unlock()
}

// Takes the timing of one written frame into the readout and hands it to the log, never waiting on either. A frame drawn only for the
// readout is logged but not counted
func (m *meter) frame(stat tty.FrameStat) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stirred {
		m.total++
		if m.shown {
			m.frames = append(recent(m.frames, stat.At), frameTime{at: stat.At, took: stat.Total()})
			select {
			case m.kick <- struct{}{}:
			default:
			}
		}
	}
	m.stirred = false
	if m.logged != nil && stat.Total() >= m.floor {
		select {
		case m.logged <- stat:
		default:
		}
	}
}

// Frames of the span before the time
func recent(frames []frameTime, now time.Time) []frameTime {
	cutoff := now.Add(-meterSpan)
	i := 0
	for i < len(frames) && frames[i].at.Before(cutoff) {
		i++
	}
	return frames[i:]
}

// Writes each frame handed to it to the log as one JSON line until the frames end, the log written as every log of icebath is and turned
// over past its size. A log that can't be written takes the frames and writes none, never disturbing the app
func writeFrames(path string, frames <-chan tty.FrameStat) {
	out := logx.NewFile(path, frameLogSize, 1)
	defer out.Close()
	ms := func(d time.Duration) float64 { return math.Round(float64(d)/float64(time.Millisecond)*100) / 100 }
	for stat := range frames {
		row, err := json.Marshal(map[string]any{"time": stat.At.Format(time.RFC3339Nano), "total_ms": ms(stat.Total()), "view_ms": ms(stat.View),
			"compose_ms": ms(stat.Compose), "write_ms": ms(stat.Write), "bytes": stat.Bytes, "erased": stat.Erased})
		if err == nil {
			out.Write(append(row, '\n'))
		}
	}
}

// Stops the readout's timer, then writes what the log still holds and closes it
func (m *meter) close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	close(m.done)
	logged := m.logged
	m.logged = nil
	m.mu.Unlock()
	if logged != nil {
		close(logged)
		m.writer.Wait()
	}
}

// readout returns the readout text the window manager shows on the bar, and saves it as the text last painted.
func (m *meter) readout() (string, wm.Level) {
	text, level := m.reading()
	m.mu.Lock()
	m.painted = text
	m.mu.Unlock()
	return text, level
}

// Text of the readout as it was last painted
func (m *meter) shownText() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.painted
}

// reading returns the readout's text now: the frame count in the last second, the slowest frame's time and the total frame count, with a
// level that says whether the slowest frame was fast enough for smooth motion.
func (m *meter) reading() (string, wm.Level) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.frames = recent(m.frames, time.Now())
	now := meterRead{rate: len(m.frames), total: m.total}
	for _, f := range m.frames {
		now.slowest = max(now.slowest, f.took)
	}
	// The window manager asks on every frame it draws, and the words are made again only once a number in them moved
	if m.worded && now == m.read {
		return m.words, m.level
	}
	// Fixed widths keep the dial on the bar still as the digits change
	m.words = fmt.Sprintf("%3d fps  %5.1f ms  #%d", now.rate, float64(now.slowest)/float64(time.Millisecond), now.total)
	switch {
	case now.slowest <= smoothFrame:
		m.level = wm.Success
	case now.slowest <= steadyFrame:
		m.level = wm.Warn
	default:
		m.level = wm.Error
	}
	m.read, m.worded = now, true
	return m.words, m.level
}

// The numbers the readout says: frames of the last second, the time the slowest of them took and the frames drawn so far
type meterRead struct {
	rate    int
	slowest time.Duration
	total   uint64
}
