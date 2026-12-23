package server

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// echoHold buffers initial streamed reply text for one response until it is known not to echo a compaction handoff.
type hold struct {
	mu   sync.Mutex
	text strings.Builder
	// Confirmed not to open with a compaction frame, so subsequent chunks stream immediately.
	passing bool
	// Turn context and stream sink used when flushing held text to stream hooks.
	ctx    context.Context
	stream hooks.Stream
	// Count of superseded stream chunks dropped in this session.
	dropped int
}

// feed buffers or passes through a streamed text chunk, withholding text while the response prefix is blank or matches a compaction frame.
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

// release returns any buffered text and switches the hold to pass-through (caller holds h.mu).
func (h *hold) release() string {
	held := h.text.String()
	h.text.Reset()
	h.passing = true
	return held
}

// reset clears buffered text so the next response starts held.
func (h *hold) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.text.Reset()
	h.passing = false
	h.ctx, h.stream = nil, hooks.Stream{}
}

// claim acquires the active stream token for a new attempt, fencing out prior attempts and clearing their buffered text.
func (r *run) claim() uint64 {
	n := r.writer.Add(1)
	r.hold.reset()
	return n
}

// current reports whether token still owns the active stream, logging dropped chunks at powers of two to avoid log spam.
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
			Msg("Dropped chunk from superseded stream attempt after retry")
	}
	return false
}

// settleHold flushes or discards buffered text when a response finishes and fences out late chunks from the attempt.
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
	// Trim leading newlines when nothing has been emitted yet.
	if r.text.Len() == 0 {
		text = strings.TrimLeft(text, "\n")
	}
	r.mu.Unlock()
	if text == "" || ctx == nil {
		return
	}
	// Suppress streaming when transform_llm_output hooks will rewrite the final output.
	if th := turningOf(ctx); th == nil || !th.held {
		r.delta(text, "")
	}
	if settings := a.settings(r); a.hooks.Has(settings, hooks.StreamDelta) {
		a.hooks.Stream(ctx, settings, hooks.Delta{Stream: stream, Text: text, Kind: "text"})
	}
}

// antiEchoHint is appended to retry prompts when a model repeats the compaction handoff and is not persisted.
const echoRetryHint = "[System: Your previous reply repeated the context compaction handoff instead of answering. That summary is reference " +
	"only. Reply to the latest user message now.]"

// Max prefix window and keywords after a summary handoff label to detect paraphrased compaction headings.
const echoWindow = 400

var echoWords = []string{"compacted", "handoff"}

// Required task snapshot heading used to distinguish real echoed handoffs from ordinary discussion.
var echoTask = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(contexts.TaskHeading) + `[` + strs.SpaceClass + `]*\n`)
})

// echoed reports whether a reply (excluding reasoning) echoes a compaction frame rather than merely mentioning its label.
func echoed(text string) bool {
	visible := strings.TrimFunc(transport.StripReasoning(text), strs.Space)
	if contexts.Classify(visible) == "standalone" {
		return true
	}
	heading := echoTask()
	for _, frame := range contexts.Frames() {
		rest, found := strings.CutPrefix(visible, frame)
		switch {
		case !found:
		// Non-handoff frames start with the merged prior context header, which wraps the carrier reply.
		case !strings.HasPrefix(contexts.Handoff, frame):
			return true
		// A merged carrier puts the handoff after its own text, never as the entire reply.
		case strings.Contains(visible, contexts.Delimiter) || !heading.MatchString(visible):
		default:
			window := strings.ToLower(strs.Head(rest, echoWindow))
			if slices.ContainsFunc(echoWords, func(word string) bool { return strings.Contains(window, word) }) {
				return true
			}
		}
	}
	return false
}
