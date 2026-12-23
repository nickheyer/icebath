package gateway

import (
	"slices"
	"strings"
	"time"

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// What a message may join a burst as: typed text, or images alone, such as an album sent as separate messages.
const (
	burstText  = "text"
	burstPhoto = "photo"
)

// heldBurst is a burst the lane held when a stop or reset arrived behind it. dropped is set once the stop or reset is accepted.
type heldBurst struct {
	burst   Message
	dropped bool
}

// bothTaken returns a Taken callback reporting to a and b, for a message batched with the one after it.
func bothTaken(a, b func(error)) func(error) {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	return func(err error) {
		a(err)
		b(err)
	}
}

// burstKind returns what message may join a burst as, or empty for anything else: a command, a press, a reaction, an edit or
// withdrawal, voice room audio, a private command, a voice note or file, input icebath injected, and a message whose attachments are
// already downloaded.
func burstKind(message Message) string {
	if message.Press != nil || message.Reaction != nil || message.Edited || message.Withdrawn || message.Stop || message.Spoken ||
		message.Private || message.opening || message.injected || message.taken != nil || message.held != nil {
		return ""
	}
	text := strings.TrimSpace(message.Text)
	if strings.HasPrefix(text, "/") {
		return ""
	}
	if len(message.Files) == 0 {
		if text == "" {
			return ""
		}
		return burstText
	}
	for _, file := range message.Files {
		if file.Kind != Image || file.Replied {
			return ""
		}
	}
	return burstPhoto
}

// joins reports whether next continues the burst head started: the same kind from the same sender, for the same profile, carrying no
// read-only context of its own, and not a reply to another message than the one head replies to, since the merged message keeps one.
func joins(kind string, head, next Message) bool {
	return burstKind(next) == kind && next.From.ID == head.From.ID && next.From.Bot == head.From.Bot && next.Profile == head.Profile &&
		next.Waits == head.Waits && len(next.Context) == 0 && !(head.Reply != nil && next.Reply != nil && head.Reply.ID != next.Reply.ID)
}

// caption joins a caption onto text unless text already holds that exact caption as one of its paragraphs, so an album whose every
// image repeats the caption shows it once.
func caption(text, more string) string {
	more = strings.TrimSpace(more)
	switch {
	case more == "":
		return text
	case strings.TrimSpace(text) == "":
		return more
	}
	for _, part := range strings.Split(text, "\n\n") {
		if strings.TrimSpace(part) == more {
			return text
		}
	}
	return strings.TrimSpace(text + "\n\n" + more)
}

// absorb merges more into the burst head started: text joins on a new line, images join the files under one caption, and the reply,
// mention and acknowledgement of each part carry over.
func absorb(kind string, head, more Message) Message {
	if kind == burstPhoto {
		head.Files = slices.Concat(head.Files, more.Files)
		head.Text = caption(head.Text, more.Text)
	} else {
		head.Text += "\n" + more.Text
	}
	if head.Reply == nil {
		head.Reply = more.Reply
	}
	head.Taken = bothTaken(head.Taken, more.Taken)
	head.merged = append(append(head.merged, more.ID), more.merged...)
	head.Mentioned = head.Mentioned || more.Mentioned
	head.Joined = head.Joined || more.Joined
	head.Others = head.Others && more.Others
	head.Time = more.Time
	return head
}

// stops reports whether message is a stop or a reset of the chat, which ends whatever a burst held before it would have started.
func (l *Link) stops(message Message) bool {
	if message.Stop {
		return true
	}
	word, _ := command(message.Text)
	return word == commandStop || resets(l.Config, message.Text)
}

// burst coalesces consecutive messages of one kind from one sender in the lane within the batch window: typed text, or images, such as
// an album the app delivers as separate messages, which one reply then answers whole. While a reply runs the busy interval and its
// limit apply. Each part is acknowledged only once the merged message reaches its session. A stop or reset that arrives behind the
// burst is returned first with the burst held on it: accepted, it drops the burst, which was the old chat's input; refused, it hands
// the burst back to the lane, ahead of what follows (receive).
func (l *Link) burst(lane string, message Message) Message {
	kind := burstKind(message)
	if kind == "" {
		return message
	}
	delay := l.Config.GetDuration(gatewayconfig.BatchDelay)
	split := max(l.Config.GetDuration(gatewayconfig.BatchSplitDelay), delay)
	// Use the busy-chat gap and total cap when a reply is already active.
	var deadline time.Time
	if l.busy(message) {
		delay = l.Config.GetDuration(gatewayconfig.BusyGap)
		split = max(split, delay)
		if most := l.Config.GetDuration(gatewayconfig.BusyCap); most > 0 {
			deadline = time.Now().Add(most)
		}
	}
	if delay <= 0 {
		return message
	}
	fit := l.fit(message.Chat)
	last := message.Text
	for {
		wait := delay
		// A part that nearly filled the limit, or a bot's reply split into paced parts, waits the longer split delay for its continuation.
		if kind == burstText && fit.Limit > 0 && fit.Measure(last) >= fit.Limit*9/10 || message.From.Bot {
			wait = split
		}
		if !deadline.IsZero() {
			if wait = min(wait, time.Until(deadline)); wait <= 0 {
				return message
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-l.ctx.Done():
			timer.Stop()
			return message
		}
		l.mu.Lock()
		queue := l.lanes[lane]
		if len(queue) == 0 {
			l.mu.Unlock()
			return message
		}
		next := queue[0]
		if l.stops(next) {
			l.lanes[lane] = queue[1:]
			l.mu.Unlock()
			next.held = &heldBurst{burst: message}
			return next
		}
		if !joins(kind, message, next) {
			l.mu.Unlock()
			return message
		}
		l.lanes[lane] = queue[1:]
		l.mu.Unlock()
		message, last = absorb(kind, message, next), next.Text
	}
}

// settleHeld finishes a burst held on a stop or reset once the message is handled: a stop or reset accepted in the chat drops the
// burst, and anything else, such as a refused or hook-dropped command, hands it back to the head of its lane, so it runs next as if
// the command had never come.
func (l *Link) settleHeld(held *heldBurst) {
	if held == nil {
		return
	}
	burst := held.burst
	if held.dropped {
		l.Log().Info().Str("chat", l.Hashed(burst.Chat.ID)).Int("parts", 1+len(burst.merged)).
			Msg("Dropped held messages that a stop or reset sent after them ended")
		burst.take(nil)
		return
	}
	lane := burst.Chat.ID + "\x00" + burst.Chat.Thread
	l.mu.Lock()
	if l.ctx.Err() == nil {
		l.lanes[lane] = append([]Message{burst}, l.lanes[lane]...)
		l.mu.Unlock()
		return
	}
	l.mu.Unlock()
	burst.take(errUnreached)
}

// drops marks the burst held on this stop or reset as dropped, now that the chat accepted the stop or reset.
func (m Message) drops() {
	if m.held != nil {
		m.held.dropped = true
	}
}
