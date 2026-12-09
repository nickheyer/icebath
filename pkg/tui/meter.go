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
	// meterSpan is the time span for the readout frame count, so the rate is the number of frames in the last second.
	meterSpan = time.Second
	// meterRefresh is how often the readout checks whether its text changed. The readout draws again only after a change.
	meterRefresh = 250 * time.Millisecond
	// meterBacklog is the number of frames that can wait for the log file. A log that cannot keep up drops frames instead of slowing
	// the app.
	meterBacklog = 512
	// frameLogSize is the frame log size in bytes that triggers rotation. One previous log file stays beside the current file.
	frameLogSize = 64 << 20
	// smoothFrame and steadyFrame are the frame time limits for 60 and 30 frames a second.
	smoothFrame = time.Second / 60
	steadyFrame = time.Second / 30
)

// readoutMsg asks the app to draw the readout again with the latest frame counts.
type readoutMsg struct{}

// frameTime records one frame that the terminal received: when the frame was drawn and how long it took.
type frameTime struct {
	at   time.Time
	took time.Duration
}

// meter listens to the frames that the terminal receives and drives the frame rate readout and the frame log. Each part runs only when its
// setting enables it. The renderer only passes each frame to the meter. The readout draws again on its own timer, and only when its text
// changed, and a separate goroutine writes the log.
type meter struct {
	mu     sync.Mutex
	shown  bool
	frames []frameTime
	total  uint64
	// stirred reports whether a message other than a readout message reached the app since the last frame, so the next frame belongs to
	// the app. The readout does not count a frame drawn only for itself, so the readout settles when the app is idle.
	stirred bool
	// painted is the readout text from the last paint.
	painted string
	// read keeps the numbers behind the last readout text, words keeps that text, level keeps its tone, and worded reports whether the
	// readout has text.
	read   meterRead
	words  string
	level  wm.Level
	worded bool
	// floor keeps frames faster than this duration out of the log.
	floor time.Duration
	path  string
	// logged carries frames to the log writer. It is nil without a log or after the log closes.
	logged chan tty.FrameStat
	writer sync.WaitGroup
	// done closes when the app ends and stops the readout timer.
	done chan struct{}
	// kick wakes the readout's timer for a counted frame.
	kick chan struct{}
}

// newMeter returns the meter that the options request, or nil when they request neither the readout nor the log.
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

// listener returns the function that the renderer calls for every frame, or nil without a meter so the renderer measures nothing.
func (m *meter) listener() func(tty.FrameStat) {
	if m == nil {
		return nil
	}
	return m.frame
}

// start starts the log writer and the readout timer. The timer makes the app send itself a message to draw the readout again after the
// readout text changes.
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

// stir records that a message other than a readout message reached the app, so the next drawn frame counts in the readout.
func (m *meter) stir() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.stirred = true
	m.mu.Unlock()
}

// frame counts one written frame in the readout and passes its timing to the log without blocking on either. A frame drawn only for the
// readout goes to the log but does not count in the readout.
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

// recent returns the frames within the span that ends at now.
func recent(frames []frameTime, now time.Time) []frameTime {
	cutoff := now.Add(-meterSpan)
	i := 0
	for i < len(frames) && frames[i].at.Before(cutoff) {
		i++
	}
	return frames[i:]
}

// writeFrames writes each frame to the log as one JSON line until the channel closes. It writes through logx like every other icebath log
// and rotates the file past frameLogSize. When the log cannot be written, writeFrames still drains the frames and drops them, so the app is
// never disturbed.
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

// close stops the readout timer, then writes the frames left in the log queue and closes the log.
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

// shownText returns the readout text from the last paint.
func (m *meter) shownText() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.painted
}

// reading returns the readout's text now: the frame count in the last second, the slowest frame's time and the total frame count, with a
// level that shows whether the slowest frame was fast enough for smooth motion.
func (m *meter) reading() (string, wm.Level) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.frames = recent(m.frames, time.Now())
	now := meterRead{rate: len(m.frames), total: m.total}
	for _, f := range m.frames {
		now.slowest = max(now.slowest, f.took)
	}
	// The window manager asks for the readout on every frame, so the text is built again only after a number in the text changed.
	if m.worded && now == m.read {
		return m.words, m.level
	}
	// Fixed widths keep the bar dial steady while the digits change.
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

// meterRead keeps the numbers that the readout shows: the frame count for the last second, the slowest frame time and the total frame
// count so far.
type meterRead struct {
	rate    int
	slowest time.Duration
	total   uint64
}
