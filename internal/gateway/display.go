package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/spf13/cast"
)

// ackEvery is the minimum interval between busy-acknowledgment notices during an active reply.
const ackEvery = 30 * time.Second

// stillPhrases lists fallback status messages when long-running generic mode is selected.
var stillPhrases = []string{"still on it", "still working through it", "this is taking a bit, still running", "still checking",
	"not stuck, just still running", "waiting on the slow part", "still alive, still working", "letting it finish", "still processing this",
	"one sec, this is still going", "still making progress", "waiting for the result", "still here, checking",
	"the slow bit is still running", "still working on the useful answer", "no result yet, still waiting", "still running the check",
	"waiting on the backend bit", "this is taking a minute", "still moving", "still going, not frozen", "waiting for the useful output",
	"still chewing through it", "one sec, long bit is still running", "still waiting on the result", "working through the slow step",
	"this is taking longer than usual", "still checking, no panic", "still in progress", "letting the slow thing finish"}

// ackWords returns the prefix and suffix text of the busy message for outcome taken, and whether taken is an outcome with a busy message.
func ackWords(taken string) ([2]string, bool) {
	switch taken {
	case TakenQueued:
		return [2]string{"⏳ Queued for after this reply", ". Your message will be answered after the current reply."}, true
	case TakenSteered:
		return [2]string{"⏩ Steered into the current reply", ". The agent will read your message at its next step."}, true
	case TakenRedirected:
		return [2]string{"↪ Redirected the current reply", ". The agent will apply your correction now."}, true
	case TakenStopping:
		return [2]string{"⚡ Stopping the current reply", ". Your message will be answered next."}, true
	}
	return [2]string{}, false
}

// work tracks timing, active tool calls, step counts, and long-running status notices for an in-flight reply.
type work struct {
	mu sync.Mutex
	// Reply start time and last busy-acknowledgment timestamp.
	began, acked time.Time
	// Active tool calls in start order and the latest agent activity label.
	ids, titles []string
	activity    string
	// Current step count, step limit (0 if unlimited), requested model, and provider-reported model.
	step, steps   int
	asked, served string
	// True while the platform status line is populated.
	status bool
	// Message ID and posted IDs for the long-running status notice, cancellation hook, and recent generic phrases.
	notice string
	posted []string
	stop   context.CancelFunc
	said   []string
	// Set when the reply fails so progress notices are preserved.
	failed bool
}

// shows reports whether a display leaf setting is enabled for link.
func (l *Link) shows(leaf string, unset bool) bool {
	return gatewayconfig.ShownOn(l.Config, l.Platform.Name, leaf, unset)
}

// ThinkingWords returns the configured thinking indicator text for link, or "" to use the platform default.
func (l *Link) ThinkingWords() string {
	return strings.TrimSpace(gatewayconfig.ShownText(l.Config, l.Platform.Name, gatewayconfig.LeafTypingText))
}

// Bounds on user-configured long-running status phrases.
const (
	stillMost    = 80
	stillLongest = 160
)

// stills returns long-running status phrases for link, combining configured phrases with defaults unless StillOnly is enabled.
func (l *Link) stills() []string {
	given := gatewayconfig.ShownList(l.Config, l.Platform.Name, gatewayconfig.LeafStill)
	var own []string
	for _, phrase := range given {
		if phrase = strings.TrimSpace(phrase); phrase != "" && utf8.RuneCountInString(phrase) <= stillLongest && !slices.Contains(own, phrase) &&
			len(own) < stillMost {
			own = append(own, phrase)
		}
	}
	if len(own) > 0 && l.Config.GetBool(gatewayconfig.StillOnly) {
		return own
	}
	return append(own, stillPhrases...)
}

// says returns the configured string value for a display leaf setting, or unset if not configured.
func (l *Link) says(leaf, unset string) string {
	return cmp.Or(gatewayconfig.ShownText(l.Config, l.Platform.Name, leaf), unset)
}

// began initializes reply progress tracking and starts the long-running status ticker when enabled.
func (g *Gateway) began(f *follow) {
	link, r := f.link, f.route
	w := &work{began: time.Now()}
	f.work = w
	every := link.Config.GetDuration(gatewayconfig.NotifyInterval)
	mode := link.says(gatewayconfig.LeafLongRunning, gatewayconfig.LongOn)
	if every <= 0 || mode == gatewayconfig.LongOff {
		return
	}
	ctx, stop := context.WithCancel(link.ctx)
	w.stop = stop
	g.background(func() { g.beat(ctx, link, r, w, mode, every) })
}

// beat periodically posts or updates a long-running status notice while the reply is running.
func (g *Gateway) beat(ctx context.Context, link *Link, r *route, w *work, mode string, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// A chat that was just told icebath is stopping is not told right after that the reply is still being worked on.
		if g.winding() {
			return
		}
		r.mu.Lock()
		quiet := r.Quiet
		r.mu.Unlock()
		if quiet {
			continue
		}
		detail := link.shows(gatewayconfig.LeafBusyDetail, true)
		w.mu.Lock()
		// Format elapsed minutes, optional step count, and current tool or activity.
		text := "⏳ Working: " + strconv.Itoa(int(time.Since(w.began).Minutes())) + " min"
		var parts []string
		if iteration := w.iteration(); detail && iteration != "" {
			parts = append(parts, iteration)
		}
		if doing := cmp.Or(latest(w.titles), w.activity); doing != "" {
			parts = append(parts, doing)
		}
		if len(parts) > 0 {
			text += " - " + strings.Join(parts, ", ")
		}
		if mode == gatewayconfig.LongGeneric {
			phrases := link.stills()
			fresh := slices.DeleteFunc(slices.Clone(phrases), func(phrase string) bool { return slices.Contains(w.said, phrase) })
			if len(fresh) == 0 {
				fresh = phrases
			}
			text = fresh[rand.IntN(len(fresh))]
			if w.said = append(w.said, text); len(w.said) > 5 {
				w.said = w.said[1:]
			}
		}
		id := w.notice
		w.mu.Unlock()
		g.still(ctx, link, r, w, id, text)
	}
}

// still sends or edits the long-running status notice in the chat, redacting any secrets.
func (g *Gateway) still(ctx context.Context, link *Link, r *route, w *work, id, text string) {
	conn, err := link.connection()
	if err != nil {
		return
	}
	r.posting.Lock()
	defer r.posting.Unlock()
	chat := r.chat()
	out := Outgoing{Text: link.Platform.render(terminal.RedactChat(link.Config, text)), Silent: true}
	if editor, ok := conn.(Editor); ok && id != "" && editor.Edit(ctx, chat, id, out) == nil {
		return
	}
	sent, err := conn.Send(ctx, chat, out)
	if err != nil {
		link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Could not post long-running status notice")
		return
	}
	w.mu.Lock()
	w.notice = sent.ID()
	w.posted = append(w.posted, sent.IDs...)
	w.mu.Unlock()
}

// latest returns the last element of texts, or empty if texts is empty.
func latest(texts []string) string {
	if len(texts) == 0 {
		return ""
	}
	return texts[len(texts)-1]
}

// unwork stops the long-running ticker, clears the status line, and deletes progress notices if cleanup is enabled.
func (g *Gateway) unwork(ctx context.Context, f *follow, ended bool) {
	w := f.work
	f.work = nil
	if w == nil {
		return
	}
	link, r := f.link, f.route
	w.mu.Lock()
	stop, status, posted, failed := w.stop, w.status, slices.Clone(w.posted), w.failed
	w.mu.Unlock()
	if stop != nil {
		stop()
	}
	conn, err := link.connection()
	if err != nil {
		return
	}
	chat := r.chat()
	if liner, ok := conn.(StatusLine); ok && status {
		if err := liner.ShowStatus(ctx, chat, ""); err != nil {
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Could not clear platform status line")
		}
	}
	deleter, ok := conn.(Deleter)
	if !ok || !ended || failed || len(posted) == 0 || !link.shows(gatewayconfig.LeafCleanup, false) {
		return
	}
	r.posting.Lock()
	defer r.posting.Unlock()
	for _, id := range posted {
		if err := deleter.Delete(ctx, chat, id); err != nil {
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Could not delete long-running status notice")
		}
	}
}

// doing updates active tool call tracking and the platform status line for the latest call.
func (g *Gateway) doing(ctx context.Context, f *follow, calls []Call) {
	w := f.work
	if w == nil || !f.replying {
		return
	}
	link := f.link
	friendly := link.shows(gatewayconfig.LeafFriendly, true)
	mode := link.says(gatewayconfig.LeafLiveStatus, gatewayconfig.StatusFull)
	conn, err := link.connection()
	liner, lines := conn.(StatusLine)
	lines = lines && err == nil && friendly && mode != gatewayconfig.StatusOff
	for _, call := range calls {
		def, _ := g.toolOf(call.Tool)
		title := strs.Filled(def.Label(), "a tool")
		if !friendly {
			title = strs.Filled(def.Name, "a tool")
		}
		w.mu.Lock()
		if at := slices.Index(w.ids, call.ID); call.Ended && at >= 0 {
			w.ids, w.titles = slices.Delete(w.ids, at, at+1), slices.Delete(w.titles, at, at+1)
		} else if !call.Ended {
			w.ids, w.titles = append(w.ids, call.ID), append(w.titles, title)
		}
		w.mu.Unlock()
		if !lines {
			continue
		}
		phrase := ""
		if !call.Ended {
			phrase = "is using " + title
			if subject := def.SubjectOf(call.Arguments); mode == gatewayconfig.StatusFull && subject != "" {
				phrase += ": " + subject
			}
			// Redact secrets before displaying the status line in chat.
			phrase = terminal.RedactChat(link.Config, phrase+"...")
		}
		if err := liner.ShowStatus(ctx, f.route.chat(), phrase); err != nil {
			link.Log().Debug().Err(err).Msg("Could not update platform status line")
			continue
		}
		w.mu.Lock()
		w.status = phrase != ""
		w.mu.Unlock()
	}
}

// paced records the latest model step count and model names on the active reply.
func (g *Gateway) paced(f *follow, event Event) {
	w := f.work
	if w == nil || event.Step == 0 && event.Served == "" && event.Model == "" {
		return
	}
	// Each event contains the current step state (Served is empty when unreported).
	w.mu.Lock()
	defer w.mu.Unlock()
	w.step, w.steps, w.asked, w.served = event.Step, event.Steps, event.Model, event.Served
}

// iteration formats the current model step count (for example "iteration 3/90"). Caller must hold w.mu.
func (w *work) iteration() string {
	switch {
	case w.step == 0:
		return ""
	case w.steps > 0:
		return fmt.Sprintf("iteration %d/%d", w.step, w.steps)
	}
	return fmt.Sprintf("iteration %d", w.step)
}

// busied updates the current non-tool activity label for the in-flight reply.
func (g *Gateway) busied(f *follow, activity string) {
	if w := f.work; w != nil {
		w.mu.Lock()
		w.activity = activity
		w.mu.Unlock()
	}
}

// acked posts a rate-limited acknowledgment for a message received while a reply is in flight.
func (g *Gateway) acked(ctx context.Context, f *follow, taken, tip string) {
	link, w := f.link, f.work
	words, known := ackWords(taken)
	if w == nil || !known || !f.replying {
		return
	}
	f.route.mu.Lock()
	wrote, bot := f.route.Updated, f.route.User.Bot
	f.route.mu.Unlock()
	w.mu.Lock()
	began := w.began
	w.mu.Unlock()
	// A bot that wrote behind a running reply is told nothing icebath says by itself: it would answer the acknowledgement.
	if !wrote.After(began) || bot {
		return
	}
	if busy := link.Config.Get(gatewayconfig.BusyAck); busy != nil && !cast.ToBool(busy) {
		return
	}
	if taken == TakenSteered && !link.shows(gatewayconfig.LeafSteerAck, true) {
		return
	}
	w.mu.Lock()
	if time.Since(w.acked) < ackEvery {
		w.mu.Unlock()
		return
	}
	w.acked = time.Now()
	var parts []string
	if link.shows(gatewayconfig.LeafBusyDetail, true) {
		if minutes := int(time.Since(w.began).Minutes()); minutes > 0 {
			parts = append(parts, strconv.Itoa(minutes)+" min in")
		}
		// Only display step progress when a step limit is configured.
		if w.steps > 0 {
			parts = append(parts, w.iteration())
		}
		if title := latest(w.titles); title != "" {
			parts = append(parts, "running: "+title)
		}
	}
	w.mu.Unlock()
	text := words[0]
	if len(parts) > 0 {
		text += " (" + strings.Join(parts, ", ") + ")"
	}
	text += words[1]
	if tip != "" && !link.Config.GetBool(gatewayconfig.BusyTipped) {
		if err := link.Config.Change(gatewayconfig.BusyTipped, true); err != nil {
			link.Log().Debug().Err(err).Msg("Could not save busy-tip shown state: tip will show on the next acknowledgment")
		} else {
			text += "\n\n" + tip
		}
	}
	g.tell(ctx, link, f.route, text)
}

// thinks saves model reasoning for the final reply and posts it to the progress trail when thinking lines are enabled.
func (g *Gateway) thinks(ctx context.Context, f *follow, reasoning string) {
	if !f.replying || reasoning == "" {
		return
	}
	f.thought = reasoning
	link := f.link
	if !link.shows(gatewayconfig.LeafThinking, false) {
		return
	}
	if f.card == nil {
		f.card = g.carded(f)
	}
	if f.card.tasker != nil {
		return
	}
	t := g.trailOf(f, link.says(gatewayconfig.LeafProgress, ""))
	if t == nil {
		return
	}
	t.mu.Lock()
	t.add(link.Config, "💬 "+reasoning)
	t.shell = false
	t.mu.Unlock()
	g.showLines(ctx, f, t, false)
}

// passed advances the chat's sent cursor past a suppressed interim message.
func (g *Gateway) passed(ctx context.Context, f *follow, id int64) {
	link, r := f.link, f.route
	r.posting.Lock()
	defer r.posting.Unlock()
	r.mu.Lock()
	if id > r.Sent {
		r.Sent = id
	}
	r.mu.Unlock()
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Warn().Str("chat", r.chat().ID).Err(err).Msg("Could not save chat sent cursor")
	}
}

// dressed returns reasoning prefix and footer suffix blocks for a complete reply message.
func (g *Gateway) dressed(ctx context.Context, f *follow, event Event) (above, below string) {
	if event.Interim || silent(event.Text) {
		return "", ""
	}
	link := f.link
	whole := !f.stream.posted()
	if whole && f.thought != "" && link.shows(gatewayconfig.LeafReasoning, false) {
		above = reasoned(f.thought, link.says(gatewayconfig.LeafReasoningStyle, gatewayconfig.ReasoningCode)) + "\n\n"
	}
	if link.shows(gatewayconfig.LeafFooter, false) {
		if line := g.footer(ctx, f); line != "" {
			below = "\n\n" + line
		}
	}
	return above, below
}

// reasoned formats model reasoning according to the configured style (code block, quote, or subtext).
func reasoned(thought, style string) string {
	shown := strings.ReplaceAll(strings.TrimSpace(thought), "\r\n", "\n")
	label, mark, blank := "", "", ""
	switch style {
	case gatewayconfig.ReasoningQuote:
		label, mark, blank = "> 💭 **Reasoning:**", "> ", ">"
	case gatewayconfig.ReasoningSubtext:
		label, mark, blank = "-# 💭 Reasoning", "-# ", "-#"
	default:
		return "💭 **Reasoning:**\n```\n" + strings.ReplaceAll(shown, "```", "\\`\\`\\`") + "\n```"
	}
	var quoted []string
	for _, line := range strings.Split(shown, "\n") {
		if line == "" {
			quoted = append(quoted, blank)
			continue
		}
		quoted = append(quoted, mark+line)
	}
	return label + "\n" + strings.Join(quoted, "\n")
}

// footerFields lists the default metadata fields shown in reply footers.
var footerFields = []string{gatewayconfig.FooterModel, gatewayconfig.FooterContext, gatewayconfig.FooterFolder}

// footer builds the reply footer line from configured metadata fields.
func (g *Gateway) footer(ctx context.Context, f *follow) string {
	link, r := f.link, f.route
	fields := gatewayconfig.ShownList(link.Config, link.Platform.Name, gatewayconfig.LeafFooterFields)
	if len(fields) == 0 {
		fields = footerFields
	}
	var parts []string
	for _, field := range fields {
		value := ""
		switch field {
		case gatewayconfig.FooterModel:
			value = f.standing.Model[strings.LastIndex(f.standing.Model, "/")+1:]
		case gatewayconfig.FooterServed:
			// Show "requested -> served" when the provider routed to a different model.
			if w := f.work; w != nil {
				w.mu.Lock()
				asked, served := cmp.Or(w.asked, f.standing.Model), w.served
				w.mu.Unlock()
				if short := asked[strings.LastIndex(asked, "/")+1:]; asked != "" && served != "" && served != short && served != asked {
					value = short + " → " + served
				}
			}
		case gatewayconfig.FooterContext:
			if used, window := f.standing.Used, f.standing.Window; window > 0 && used >= 0 {
				value = fmt.Sprintf("%d%%", min(max(int(math.RoundToEven(float64(used)/float64(window)*100)), 0), 100))
			}
		case gatewayconfig.FooterLatency:
			if w := f.work; w != nil {
				value = took(time.Since(w.began))
			}
		case gatewayconfig.FooterFolder:
			value = g.folder(ctx, link, r)
		}
		if value != "" {
			parts = append(parts, value)
		}
	}
	return strings.Join(parts, " · ")
}

// took formats a reply duration for the footer.
func took(length time.Duration) string {
	seconds := int(math.RoundToEven(length.Seconds()))
	switch {
	case length < time.Second:
		return "<1s"
	case seconds < 60:
		return fmt.Sprintf("%ds", seconds)
	}
	return fmt.Sprintf("%dm%02ds", seconds/60, seconds%60)
}

// folder returns the session working directory formatted with a leading tilde for the user's home directory.
func (g *Gateway) folder(ctx context.Context, link *Link, r *route) string {
	store, err := g.store(link.Config)
	if err != nil {
		return ""
	}
	r.mu.Lock()
	id := r.Session
	r.mu.Unlock()
	session, err := store.Get(ctx, id)
	if err != nil || session.GetDirectory() == "" {
		return ""
	}
	folder := filepath.Clean(session.GetDirectory())
	if home, err := os.UserHomeDir(); err == nil && (folder == home || strings.HasPrefix(folder, home+string(os.PathSeparator))) {
		return "~" + folder[len(home):]
	}
	return folder
}

// Footer enables, disables, toggles, or reports the reply footer setting for session's linked chat app.
func (g *Gateway) Footer(ctx context.Context, cfg *config.Config, session, argument string) (string, error) {
	link, r, ok := g.chatting(cfg.Profile(), session)
	if !ok {
		return "", ErrNoChat
	}
	name, title := link.Platform.Name, link.Platform.Title
	key := gatewayconfig.Display(name, gatewayconfig.LeafFooter)
	on := link.shows(gatewayconfig.LeafFooter, false)
	// Report unexpanded config entries so variable references stay unrevealed.
	fields := strings.Join(cast.ToStringSlice(gatewayconfig.ShownWritten(link.Config, name, gatewayconfig.LeafFooterFields)), ", ")
	switch word := strings.ToLower(strings.TrimSpace(argument)); word {
	case "status", "?":
		return fmt.Sprintf("The footer under each answer in %s is %s, giving %s.", title, onOff(on),
			cmp.Or(fields, strings.Join(footerFields, ", "))), nil
	case "on", "off", "":
		on = word == "on" || word == "" && !on
	default:
		return "", errors.New("Usage: /footer [on|off|status]")
	}
	if err := link.Config.Change(key, on); err != nil {
		return "", fmt.Errorf("Could not update footer setting for %s. %s", title, strs.Full(err.Error()))
	}
	said := fmt.Sprintf("The footer under each answer in %s is now %s, starting with the next message.", title, onOff(on))
	// Include a preview of pre-known fields such as the session working directory.
	if line := g.footer(ctx, &follow{link: link, route: r}); on && line != "" {
		said += " Example: " + line
	}
	return said, nil
}

// onOff returns "on" or "off" for a boolean setting.
func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// footnote posts the reply footer as a follow-up message after a streamed reply finishes.
func (g *Gateway) footnote(ctx context.Context, f *follow, line string) {
	link, r := f.link, f.route
	r.posting.Lock()
	defer r.posting.Unlock()
	if _, _, err := g.posts(ctx, link, r.chat(), strings.TrimSpace(line), sending{quiet: true}); err != nil {
		link.Log().Debug().Err(err).Msg("Could not post reply footer")
	}
}
