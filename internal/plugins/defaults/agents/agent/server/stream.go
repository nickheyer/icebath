package server

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Reply text held back from the windows while it may still be an echo of a compaction handoff, one model response at a time
type hold struct {
	mu   sync.Mutex
	text strings.Builder
	// The response showed it opens with no compaction frame, so the rest of it passes straight through
	passing bool
	// The turn and the stream of the response the text was held from, under which the stream hooks hear the text once it is let go
	ctx    context.Context
	stream hooks.Stream
	// Pieces of superseded stream attempts dropped in the session so far
	dropped int
}

// feed takes a piece of the response's text, streamed under the turn's context as the stream, and gives what may be shown now with what was
// held before it: nothing while the response so far is blank, part of a compaction frame or opens with one, and everything once it is
// neither
func (h *hold) feed(ctx context.Context, stream hooks.Stream, text string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.passing || text == "" {
		return text
	}
	h.text.WriteString(text)
	h.ctx, h.stream = ctx, stream
	head := strings.TrimLeftFunc(h.text.String(), strs.Space)
	if head == "" || slices.ContainsFunc(contexts.Frames(), func(frame string) bool {
		return strings.HasPrefix(frame, head) || strings.HasPrefix(head, frame)
	}) {
		return ""
	}
	return h.release()
}

// release gives the text held back and lets the rest of the response pass, h.mu held
func (h *hold) release() string {
	held := h.text.String()
	h.text.Reset()
	h.passing = true
	return held
}

// reset drops the text held back, so the next response starts held
func (h *hold) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.text.Reset()
	h.passing = false
	h.ctx, h.stream = nil, hooks.Stream{}
}

// claim makes a new stream attempt the one allowed to write the reply and gives its token: every earlier attempt is fenced out, and what
// the hold kept back of its response dies with it
func (r *run) claim() uint64 {
	n := r.writer.Add(1)
	r.hold.reset()
	return n
}

// current reports whether the stream attempt with the token is still the one allowed to write the reply. A piece of a superseded attempt
// is counted as dropped and logged the first time and at every power of two, so a stale stream that keeps writing can't flood the log
func (r *run) current(n uint64) bool {
	if r.writer.Load() == n {
		return true
	}
	r.hold.mu.Lock()
	r.hold.dropped++
	dropped := r.hold.dropped
	r.hold.mu.Unlock()
	if dropped&(dropped-1) == 0 {
		log.Warn().Str("session", r.sessionID()).Int("dropped", dropped).
			Msg("Dropped a piece of a superseded stream attempt that tried to write into the reply after a retry replaced it")
	}
	return false
}

// settleHold settles what the hold kept back of the finished response. Kept, it is shown as the rest of the reply that streamed, and the
// stream hooks hear it. Dropped, as for a compaction handoff the model echoed, it is thrown away with the text that streamed of the
// response, so nothing of it comes back as a partial reply. Either way a late piece of the response's attempt is fenced out
func (a *Agent) settleHold(r *run, keep bool) {
	r.writer.Add(1)
	r.hold.mu.Lock()
	text, ctx, stream := r.hold.release(), r.hold.ctx, r.hold.stream
	r.hold.mu.Unlock()
	r.mu.Lock()
	if !keep {
		r.text.Reset()
		r.mu.Unlock()
		return
	}
	// The leading line breaks of a reply that showed nothing yet are not shown
	if r.text.Len() == 0 {
		text = strings.TrimLeft(text, "\n")
	}
	r.mu.Unlock()
	if text == "" || ctx == nil {
		return
	}
	// A turn whose replies the transform_llm_output hooks rewrite shows none of them as they stream
	if th := turningOf(ctx); th == nil || !th.held {
		r.delta(text, "")
	}
	if settings := a.settings(r); a.hooks.Has(settings, hooks.StreamDelta) {
		a.hooks.Stream(ctx, settings, hooks.Delta{Stream: stream, Text: text, Kind: "text"})
	}
}

// Hint on the tail of the request that asks the model again after its answer repeated a compaction handoff, never stored
const echoRetryHint = "[System: Your previous reply repeated the context compaction handoff instead of answering. That summary is reference " +
	"only. Reply to the latest user message now.]"

// Characters after the label of a summary handoff that a model which words the handoff its own way names the compaction in, and the words
// it names it with
const echoWindow = 400

var echoWords = []string{"compacted", "handoff"}

// The task snapshot section every summary handoff carries: its heading at the start of a line, then the line's end
var echoTask = regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(contexts.TaskHeading) + `[` + strs.SpaceClass + `]*\n`)

// echoed reports whether a reply, its reasoning left out, is a compaction frame the model repeated as its answer: the summary handoff, the
// header of prior context merged before one, or the label of the handoff with the model's own words for the compaction after it and a task
// snapshot in its body. A reply that only quotes the label while it talks about compaction is no echo
func echoed(text string) bool {
	visible := strings.TrimFunc(transport.StripReasoning(text), strs.Space)
	if contexts.Classify(visible) == "standalone" {
		return true
	}
	for _, frame := range contexts.Frames() {
		rest, found := strings.CutPrefix(visible, frame)
		switch {
		case !found:
		// A frame the handoff does not open with is the header of merged prior context, which re-delivers the reply the carrier quotes
		case !strings.HasPrefix(contexts.Handoff, frame):
			return true
		// A merged carrier holds a handoff after its own text, never as the whole reply
		case strings.Contains(visible, contexts.Delimiter) || !echoTask.MatchString(visible):
		default:
			window := strings.ToLower(strs.Head(rest, echoWindow))
			if slices.ContainsFunc(echoWords, func(word string) bool { return strings.Contains(window, word) }) {
				return true
			}
		}
	}
	return false
}
