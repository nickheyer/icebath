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
	// meterSpan is the sliding window duration for frame rate calculation.
	meterSpan = time.Second
	// meterRefresh throttles frame rate readout updates.
	meterRefresh = 250 * time.Millisecond
	// meterBacklog bounds queued frame stats for the log writer; excess frames drop.
	meterBacklog = 512
	// frameLogSize is the byte limit before rotating the frame log (keeping one backup).
	frameLogSize = 64 << 20
	// smoothFrame and steadyFrame are frame-time thresholds for 60 and 30 fps.
	smoothFrame = time.Second / 60
	steadyFrame = time.Second / 30
)

// readoutMsg triggers a redraw to refresh the FPS readout.
type readoutMsg struct{}

// frameTime records the timestamp and render duration of a single frame.
type frameTime struct {
	at   time.Time
	took time.Duration
}

// meter tracks frame timings to drive the status bar FPS readout and an optional async JSON frame log.
type meter struct {
	mu     sync.Mutex
	shown  bool
	frames []frameTime
	total  uint64
	// stirred marks that a non-readout message arrived before the next frame so readout-only redraws are excluded from FPS counts.
	stirred bool
	// painted caches the last readout string shown on the bar.
	painted string
	// read, words, level, and worded cache the formatted FPS readout to avoid recomputing unchanged numbers.
	read   meterRead
	words  string
	level  wm.Level
	worded bool
	// floor omits frames faster than this duration from the log.
	floor time.Duration
	path  string
	// logged sends frame stats to the log writer goroutine, or nil when disabled/closed.
	logged chan tty.FrameStat
	writer sync.WaitGroup
	// done signals the readout goroutine to stop.
	done chan struct{}
	// kick wakes the readout goroutine when a counted frame arrives.
	kick chan struct{}
}

// newMeter returns a frame meter when FrameRate or FrameLog is enabled, or nil.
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

// listener returns the frame callback for the renderer, or nil if metering is disabled.
func (m *meter) listener() func(tty.FrameStat) {
	if m == nil {
		return nil
	}
	return m.frame
}

// start launches the frame log writer and FPS readout goroutine.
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

// follow updates the FPS readout at most once per meterRefresh when the text changes or old frames age out.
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

// later returns the more recent of a and b.
func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// oldest returns the oldest frame timestamp in the current window, if any.
func (m *meter) oldest() (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.frames) == 0 {
		return time.Time{}, false
	}
	return m.frames[0].at, true
}

// stir marks the next frame as application-driven rather than readout-driven.
func (m *meter) stir() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.stirred = true
	m.mu.Unlock()
}

// frame records a rendered frame for the FPS readout (when stirred) and enqueues it for logging without blocking.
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

// recent trims frames older than meterSpan before now.
func recent(frames []frameTime, now time.Time) []frameTime {
	cutoff := now.Add(-meterSpan)
	i := 0
	for i < len(frames) && frames[i].at.Before(cutoff) {
		i++
	}
	return frames[i:]
}

// writeFrames appends JSON-line frame stats to a rotating logx file until frames closes, dropping writes if the file fails.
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

// close stops the readout loop, flushes the frame log, and waits for the writer to exit.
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

// readout returns the formatted FPS text and level, recording it as painted.
func (m *meter) readout() (string, wm.Level) {
	text, level := m.reading()
	m.mu.Lock()
	m.painted = text
	m.mu.Unlock()
	return text, level
}

// shownText returns the last painted readout string.
func (m *meter) shownText() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.painted
}

// reading computes the current FPS, slowest frame duration, total frame count, and performance level.
func (m *meter) reading() (string, wm.Level) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.frames = recent(m.frames, time.Now())
	now := meterRead{rate: len(m.frames), total: m.total}
	for _, f := range m.frames {
		now.slowest = max(now.slowest, f.took)
	}
	// Rebuild the formatted readout only when metrics change.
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

// meterRead holds the numeric metrics underlying a cached readout string.
type meterRead struct {
	rate    int
	slowest time.Duration
	total   uint64
}
