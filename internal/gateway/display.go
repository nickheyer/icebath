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

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/spf13/cast"
)

// Least time between two answers to messages sent while the agent works on one reply
const ackEvery = 30 * time.Second

// Phrases a notice that the reply still runs says where the app's setting asks for a phrase alone
var stillPhrases = []string{"still on it", "still working through it", "this is taking a bit, still running", "still checking",
	"not stuck, just still running", "waiting on the slow part", "still alive, still working", "letting it finish", "still processing this",
	"one sec, this is still going", "still making progress", "waiting for the result", "still here, checking",
	"the slow bit is still running", "still working on the useful answer", "no result yet, still waiting", "still running the check",
	"waiting on the backend bit", "this one needs a minute", "still moving", "still going, not frozen", "waiting for the useful output",
	"still chewing through it", "one sec, long bit is still running", "still waiting on the result", "working through the slow step",
	"this is taking longer than usual", "still checking, no panic", "still in progress", "letting the slow thing finish"}

// How an answer to a message sent while the agent works begins and ends, by what became of the message
var ackWords = map[string][2]string{
	TakenQueued:     {"⏳ Queued for after this reply", ". Your message is answered after the current reply."},
	TakenSteered:    {"⏩ Steered into the current reply", ". The agent reads your message at its next step."},
	TakenRedirected: {"↪ Redirected the current reply", ". The agent takes your correction now."},
	TakenStopping:   {"⚡ Stopping the current reply", ". Your message is answered next."},
}

// What the reply under way does, as the notices of a long reply and the answers to messages sent meanwhile tell it
type work struct {
	mu sync.Mutex
	// When the reply began, and when a message sent meanwhile was last answered
	began, acked time.Time
	// Tool calls still running, the newest last, each by its id with what it is called, and what the agent last said it does beside them
	ids, titles []string
	activity    string
	// Model calls the reply made and the most it may make, zero for no limit, and the model its last call asked for with the one the
	// provider said served it
	step, steps   int
	asked, served string
	// The app's line of what the bot does says something now
	status bool
	// The notice that the reply still runs: the message that shows it, every message it posted, what ends its timer, and the phrases it
	// said lately
	notice string
	posted []string
	stop   context.CancelFunc
	said   []string
	// The reply failed, so its notices stay where they are
	failed bool
}

// Whether the setting of the leaf of how the chats of the link show the work on a reply is on, unset saying what an app whose section
// has no such setting does
func (l *Link) shows(leaf string, unset bool) bool {
	return gatewayconfig.ShownOn(l.Config, l.Platform.Name, leaf, unset)
}

// What the app of the connection shows while the agent thinks, for an app that shows words then (Has.Words), as the profile set them;
// empty for the app's own words
func (l *Link) ThinkingWords() string {
	return strings.TrimSpace(gatewayconfig.ShownText(l.Config, l.Platform.Name, gatewayconfig.LeafTypingText))
}

// Most phrases of the user's own the notice that a long reply still runs takes, and the longest each may be, as alpha bounds them
const (
	stillMost    = 80
	stillLongest = 160
)

// Phrases the notice that a long reply still runs says one of: the user's own set for the app, otherwise those set for every app, each
// once, with icebath's unless Only your words says theirs alone. Icebath's where the user set none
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

// What the setting of the leaf of how the chats of the link show the work on a reply says, unset where the app's section has no such
// setting
func (l *Link) says(leaf, unset string) string {
	return cmp.Or(gatewayconfig.ShownText(l.Config, l.Platform.Name, leaf), unset)
}

// Readies what the reply that begins does, and has the chat told every while the profile sets that it still runs, where the app's setting
// asks for that notice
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

// Tells the chat, each time the interval is over while the reply runs, that it still does, in one message changed each time where the
// app changes messages: how long it ran and what the agent does now, or a phrase that says the work goes on. A reply that may be left out
// is told nothing
func (g *Gateway) beat(ctx context.Context, link *Link, r *route, w *work, mode string, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		r.mu.Lock()
		quiet := r.Quiet
		r.mu.Unlock()
		if quiet {
			continue
		}
		detail := link.shows(gatewayconfig.LeafBusyDetail, true)
		w.mu.Lock()
		// How far the reply got where the app's setting asks for that detail, then the tool that runs or what the agent last said it does
		text := "⏳ Working — " + strconv.Itoa(int(time.Since(w.began).Minutes())) + " min"
		var parts []string
		if iteration := w.iteration(); detail && iteration != "" {
			parts = append(parts, iteration)
		}
		if doing := cmp.Or(latest(w.titles), w.activity); doing != "" {
			parts = append(parts, doing)
		}
		if len(parts) > 0 {
			text += " — " + strings.Join(parts, ", ")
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

// Shows the notice that the reply still runs: in its message where it was posted and the app changes messages, otherwise in a new one.
// What the agent said it does may quote a secret, which the notice masks as all text a chat is sent does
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
		link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("The notice that a long reply still runs could not be posted")
		return
	}
	w.mu.Lock()
	w.notice = sent.ID()
	w.posted = append(w.posted, sent.IDs...)
	w.mu.Unlock()
}

// The last of the texts, empty for none
func latest(texts []string) string {
	if len(texts) == 0 {
		return ""
	}
	return texts[len(texts)-1]
}

// Ends what the reply did: the notice that it still runs stops, the app's line of what the bot does is taken away, and where the reply
// ended here without failing and the profile has tool progress cleaned up, the notices it posted go too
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
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("The app's line of what the bot does could not be taken away")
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
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("A notice that a long reply still ran could not be taken away")
		}
	}
}

// doing tracks which of the current reply's tool calls still run, and shows the most recent one on the app's status line, as the profile's
// status line setting asks. The line clears when the call ends.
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
			// The line is text the chat is shown, so a secret in what the call works on is masked there
			phrase = terminal.RedactChat(link.Config, phrase+"...")
		}
		if err := liner.ShowStatus(ctx, f.route.chat(), phrase); err != nil {
			link.Log().Debug().Err(err).Msg("The app's line of what the bot does could not be changed")
			continue
		}
		w.mu.Lock()
		w.status = phrase != ""
		w.mu.Unlock()
	}
}

// Keeps how far the reply under way got, as the agent tells it with its messages, tool calls and what became of a message sent meanwhile
func (g *Gateway) paced(f *follow, event Event) {
	w := f.work
	if w == nil || event.Step == 0 && event.Served == "" && event.Model == "" {
		return
	}
	// Each carries what the reply holds now, the served model empty where the last call named none
	w.mu.Lock()
	defer w.mu.Unlock()
	w.step, w.steps, w.asked, w.served = event.Step, event.Steps, event.Model, event.Served
}

// How far the reply got in words, "iteration 3/90", or "iteration 3" where its model calls have no limit. Empty before the first.
// Called with the work held
func (w *work) iteration() string {
	switch {
	case w.step == 0:
		return ""
	case w.steps > 0:
		return fmt.Sprintf("iteration %d/%d", w.step, w.steps)
	}
	return fmt.Sprintf("iteration %d", w.step)
}

// Keeps what the agent last said it does beside the tool calls of the reply under way
func (g *Gateway) busied(f *follow, activity string) {
	if w := f.work; w != nil {
		w.mu.Lock()
		w.activity = activity
		w.mu.Unlock()
	}
}

// Answers a message the user sent while the agent worked on a reply with what became of it, as the profile's settings say: where the
// profile answers such messages at all, one that steers the reply only where the app's setting answers those, at most once in 30
// seconds, with how long the reply ran, how far it got against its limit and the tool it runs where the app's setting asks for that
// detail. The tip the agent gives with it is told the first time an answer goes on the profile, and never again: it is recorded first, and
// a record that could not be saved leaves the tip for the next answer. The session tells every chat and window that follows it what became
// of a message, so only a chat that sent a message since the reply began is answered
func (g *Gateway) acked(ctx context.Context, f *follow, taken, tip string) {
	link, w := f.link, f.work
	words, known := ackWords[taken]
	if w == nil || !known || !f.replying {
		return
	}
	f.route.mu.Lock()
	wrote := f.route.Updated
	f.route.mu.Unlock()
	w.mu.Lock()
	began := w.began
	w.mu.Unlock()
	if !wrote.After(began) {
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
		// The count of model calls is said only where they have a limit to count against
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
			link.Log().Debug().Err(err).Msg("The busy tip's shown-once record could not be saved, so the tip waits for the next answer")
		} else {
			text += "\n\n" + tip
		}
	}
	g.tell(ctx, link, f.route, text)
}

// thinks saves the model's thinking for the current reply, which an answer posted in one message shows above itself when the app's setting
// asks, and shows it among the tool progress lines when the app's setting asks for thinking lines and no task card replaces them.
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

// Counts a message of the session as sent to the chat without posting it, as what the agent writes on the way to its answer where the
// app's setting keeps that out, so the chat is never brought up to it later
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
		link.Log().Warn().Str("chat", r.chat().ID).Err(err).Msg("How far a chat was sent could not be kept")
	}
}

// dressed returns what goes above and below a reply's answer: the model's full thinking, when the app's setting shows it and the answer is
// posted in one message, and the footer line that says what answered, when the app's setting adds it. Interim messages and the silent
// marker get neither.
func (g *Gateway) dressed(ctx context.Context, f *follow, event Event) (above, below string) {
	if event.Interim || silent(event.Text) {
		return "", ""
	}
	link := f.link
	whole := f.stream == nil || len(f.stream.ids) == 0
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

// reasoned returns the model's full thinking for the top of an answer, in the style the app's setting picks: in a block of code, quoted,
// or in small type.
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

// Details the line under an answer gives where the app's setting names none
var footerFields = []string{gatewayconfig.FooterModel, gatewayconfig.FooterContext, gatewayconfig.FooterFolder}

// The line under an answer that says what answered, the details the app's setting names joined by a middle dot, each where it is known:
// the model, the one the provider said served it where that is another, how much of its context the session uses, how long the reply
// took, and the folder the session works in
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
			// The model asked for, short, and the one that served it, where the provider named another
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

// How long a reply took, as the line under its answer says it: under a second, in seconds, or in minutes and seconds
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

// The folder the chat's session works in, the home folder written as a tilde. Empty where it can't be told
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

// Has the chat app of the chat a session of the profile talks to add the line under each answer that says what answered, or not, as the
// argument says: on, off, status to tell how it stands, or nothing to turn it the other way. What the chat is told
func (g *Gateway) Footer(ctx context.Context, cfg *config.Config, session, argument string) (string, error) {
	link, r, ok := g.chatting(cfg.Profile(), session)
	if !ok {
		return "", ErrNoChat
	}
	name, title := link.Platform.Name, link.Platform.Title
	key := gatewayconfig.Display(name, gatewayconfig.LeafFooter)
	on := link.shows(gatewayconfig.LeafFooter, false)
	// The fields are said as the settings write them, never with the value of a variable they name, and those the line gives where the
	// settings name none
	fields := strings.Join(cast.ToStringSlice(gatewayconfig.ShownWritten(link.Config, name, gatewayconfig.LeafFooterFields)), ", ")
	switch word := strings.ToLower(strings.TrimSpace(argument)); word {
	case "status", "?":
		return fmt.Sprintf("The line under each answer in %s is %s, giving %s.", title, onOff(on),
			cmp.Or(fields, strings.Join(footerFields, ", "))), nil
	case "on", "off", "":
		on = word == "on" || word == "" && !on
	default:
		return "", errors.New("Usage: /footer [on|off|status]")
	}
	if err := link.Config.Change(key, on); err != nil {
		return "", fmt.Errorf("The line under each answer in %s was not changed. %s", title, strs.Full(err.Error()))
	}
	said := fmt.Sprintf("The footer under each answer in %s is now %s, starting with the next message.", title, onOff(on))
	// What the line will give that is known before a reply, such as the folder of the session
	if line := g.footer(ctx, &follow{link: link, route: r}); on && line != "" {
		said += " Such as: " + line
	}
	return said, nil
}

// On or off, as a setting is said to be
func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// Posts the line that says what answered below an answer the chat watched grow, which took its last form in place
func (g *Gateway) footnote(ctx context.Context, f *follow, line string) {
	link, r := f.link, f.route
	r.posting.Lock()
	defer r.posting.Unlock()
	if _, _, err := g.posts(ctx, link, r.chat(), strings.TrimSpace(line), sending{quiet: true}); err != nil {
		link.Log().Debug().Err(err).Msg("The line under an answer could not be posted")
	}
}
