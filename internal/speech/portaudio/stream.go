package portaudio

import (
	"fmt"
	"sync"
	"time"
	"unsafe"
)

// state tracks the lifecycle of a PortAudio stream.
type state uint8

const (
	streamOpen state = iota
	streamClosing
	streamClosed
)

// Stream synchronizes PortAudio stream calls and allows Abort to unblock a concurrent Read or Write.
type Stream struct {
	id       uintptr
	dir      Direction
	channels int
	onInput  InputCallback

	mu       sync.Mutex
	changed  *sync.Cond
	ptr      uintptr
	state    state
	io       bool
	busy     bool
	aborting bool
}

func newStream(id uintptr, dir Direction, channels int, onInput InputCallback) *Stream {
	s := &Stream{id: id, dir: dir, channels: channels, onInput: onInput}
	s.changed = sync.NewCond(&s.mu)
	return s
}

// enter waits for exclusive access to the stream before a PortAudio call.
func (s *Stream) enter(io bool) (uintptr, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.state == streamOpen && (s.io || s.busy || s.aborting) {
		s.changed.Wait()
	}
	if s.state != streamOpen {
		return 0, ErrClosed
	}
	if io {
		s.io = true
	} else {
		s.busy = true
	}
	return s.ptr, nil
}

// leave releases stream access and reports whether closing has started.
func (s *Stream) leave(io bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if io {
		s.io = false
	} else {
		s.busy = false
	}
	s.changed.Broadcast()
	return s.state != streamOpen
}

// Active reports whether the stream is currently running.
func (s *Stream) Active() (bool, error) {
	ptr, err := s.enter(false)
	if err != nil {
		return false, err
	}
	code := paIsStreamActive(ptr)
	s.leave(false)
	if err := check(code, "query stream activity"); err != nil {
		return false, err
	}
	return code == 1, nil
}

// Start begins stream processing, ignoring already-running errors.
func (s *Stream) Start() error {
	ptr, err := s.enter(false)
	if err != nil {
		return err
	}
	code := paStartStream(ptr)
	s.leave(false)
	if code == paStreamIsNotStopped {
		return nil
	}
	return check(code, "start stream")
}

// Stop drains queued buffers and stops the stream, ignoring already-stopped errors.
func (s *Stream) Stop() error {
	ptr, err := s.enter(false)
	if err != nil {
		return err
	}
	code := paStopStream(ptr)
	s.leave(false)
	if code == paStreamIsStopped {
		return nil
	}
	return check(code, "stop stream")
}

// Abort stops the stream immediately, dropping queued buffers to unblock pending I/O.
func (s *Stream) Abort() error {
	s.mu.Lock()
	for s.state == streamOpen && (s.busy || s.aborting) {
		s.changed.Wait()
	}
	if s.state != streamOpen {
		s.mu.Unlock()
		return ErrClosed
	}
	s.aborting = true
	ptr := s.ptr
	s.mu.Unlock()
	code := paAbortStream(ptr)
	s.mu.Lock()
	s.aborting = false
	s.changed.Broadcast()
	s.mu.Unlock()
	if code == paStreamIsStopped {
		return nil
	}
	return check(code, "abort stream")
}

// Close aborts pending I/O, closes the stream, and wakes waiting callers. Never call from a stream callback.
func (s *Stream) Close() error {
	s.mu.Lock()
	if s.state != streamOpen {
		for s.state == streamClosing {
			s.changed.Wait()
		}
		s.mu.Unlock()
		return ErrClosed
	}
	s.state = streamClosing
	s.changed.Broadcast()
	for s.busy || s.aborting {
		s.changed.Wait()
	}
	ptr := s.ptr
	for s.io {
		s.aborting = true
		s.mu.Unlock()
		paAbortStream(ptr)
		s.mu.Lock()
		s.aborting = false
		if s.io {
			s.changed.Wait()
		}
	}
	s.mu.Unlock()
	var code int32
	quietly(func() { code = paCloseStream(ptr) })
	streams.Delete(s.id)
	s.mu.Lock()
	s.state, s.ptr = streamClosed, 0
	s.changed.Broadcast()
	s.mu.Unlock()
	return check(code, "close stream")
}

// Read blocks until frames samples are captured, returning overflow status and ErrClosed if closed during the read.
func (s *Stream) Read(frames int) ([]int16, bool, error) {
	if frames < 0 {
		return nil, false, fmt.Errorf("read stream: negative frame count %d", frames)
	}
	buf := make([]int16, frames*s.channels)
	ptr, err := s.enter(true)
	if err != nil {
		return nil, false, err
	}
	if len(buf) == 0 {
		s.leave(true)
		return buf, false, nil
	}
	code := paReadStream(ptr, unsafe.Pointer(&buf[0]), uint(frames))
	closing := s.leave(true)
	switch {
	case code == paInputOverflowed:
		return buf, true, nil
	case code < 0 && closing:
		return nil, false, ErrClosed
	}
	if err := check(code, "read stream"); err != nil {
		return nil, false, err
	}
	return buf, false, nil
}

// ReadAvailable returns the number of frames available to read without blocking.
func (s *Stream) ReadAvailable() (int, error) {
	ptr, err := s.enter(false)
	if err != nil {
		return 0, err
	}
	code := paGetStreamReadAvailable(ptr)
	s.leave(false)
	if err := check(code, "query read availability"); err != nil {
		return 0, err
	}
	return int(code), nil
}

// Latency returns how long the open stream takes to pass a sample on, as PortAudio reports it: for an output stream, from the write that
// queues it until it sounds, and for an input stream, from the moment it is heard until a read returns it.
func (s *Stream) Latency() (time.Duration, error) {
	ptr, err := s.enter(false)
	if err != nil {
		return 0, err
	}
	var seconds float64
	info := paGetStreamInfo(ptr)
	if info != nil {
		seconds = info.outputLatency
		if s.dir == Input {
			seconds = info.inputLatency
		}
	}
	s.leave(false)
	if info == nil {
		return 0, &Error{Op: "query stream latency", Text: "no stream information"}
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

// Write blocks until data is queued, returning underflow status and ErrClosed if closed during the write.
func (s *Stream) Write(data []int16) (bool, error) {
	if len(data)%s.channels != 0 {
		return false, fmt.Errorf("write stream: %w: %d samples for %d channels", ErrChannelMismatch, len(data), s.channels)
	}
	ptr, err := s.enter(true)
	if err != nil {
		return false, err
	}
	frames := len(data) / s.channels
	if frames == 0 {
		s.leave(true)
		return false, nil
	}
	code := paWriteStream(ptr, unsafe.Pointer(&data[0]), uint(frames))
	closing := s.leave(true)
	switch {
	case code == paOutputUnderflowed:
		return true, nil
	case code < 0 && closing:
		return false, ErrClosed
	}
	return false, check(code, "write stream")
}
