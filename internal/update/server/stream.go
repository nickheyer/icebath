package server

import (
	"context"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
)

const (
	// streamLook is how often the progress of an update asked from a chat is looked at, and streamEvery the least time between two posts.
	streamLook  = 2 * time.Second
	streamEvery = 4 * time.Second
	// streamChunk is the most text one progress post carries, within the message limits of every chat app.
	streamChunk = 3500
)

// streamed posts the progress lines of an update asked from a chat to that chat while the update runs, batched at most every streamEvery
// in fenced chunks, so the person sees how it goes before the answer arrives.
type streamed struct {
	ctx  context.Context
	post func(ctx context.Context, text string) error
	mu   sync.Mutex
	// waiting holds the lines not posted yet, last the newest line, posted the time of the last post.
	waiting []string
	last    string
	posted  time.Time
	stop    chan struct{}
	done    chan struct{}
}

// streaming starts posting progress lines through post until end.
func streaming(ctx context.Context, post func(ctx context.Context, text string) error) *streamed {
	s := &streamed{ctx: context.WithoutCancel(ctx), post: post, posted: time.Now(), stop: make(chan struct{}), done: make(chan struct{})}
	go s.run()
	return s
}

// add queues a progress line.
func (s *streamed) add(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waiting = append(s.waiting, line)
	s.last = line
}

// end stops posting and returns the lines not posted yet, which make up the answer; when every line was posted it returns the newest
// one, so the answer still says how the update ended.
func (s *streamed) end() []string {
	close(s.stop)
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.waiting) == 0 && s.last != "" {
		return []string{s.last}
	}
	return s.waiting
}

// run posts the waiting lines whenever streamEvery passed since the last post, until end.
func (s *streamed) run() {
	defer close(s.done)
	look := time.NewTicker(streamLook)
	defer look.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-look.C:
		}
		s.mu.Lock()
		due := len(s.waiting) > 0 && time.Since(s.posted) >= streamEvery
		var lines []string
		if due {
			lines, s.waiting, s.posted = s.waiting, nil, time.Now()
		}
		s.mu.Unlock()
		for _, chunk := range chunks(lines) {
			if err := s.post(s.ctx, "```\n"+chunk+"\n```"); err != nil {
				log.Debug().Err(err).Msg("Could not post update progress to the chat it was asked from")
			}
		}
	}
}

// chunks joins lines into texts of at most streamChunk characters, splitting a line only when it is longer than that on its own.
func chunks(lines []string) []string {
	var out []string
	var b strings.Builder
	for _, line := range lines {
		for len(line) > streamChunk {
			if b.Len() > 0 {
				out = append(out, b.String())
				b.Reset()
			}
			cut := strings.LastIndexByte(line[:streamChunk], ' ')
			if cut <= 0 {
				cut = streamChunk
				for cut > 0 && !utf8.RuneStart(line[cut]) {
					cut--
				}
			}
			out, line = append(out, line[:cut]), strings.TrimLeft(line[cut:], " ")
		}
		if b.Len() > 0 && b.Len()+1+len(line) > streamChunk {
			out = append(out, b.String())
			b.Reset()
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}
	if b.Len() > 0 {
		out = append(out, b.String())
	}
	return out
}
