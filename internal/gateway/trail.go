package gateway

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Least time between two posts or changes of the messages that show the lines of a reply's tool calls
const trailEvery = 1500 * time.Millisecond

// Room kept free in a message of lines under the most the app takes, so the count of a line that comes again still fits
const trailRoom = 64

// How long a tool call runs before the chat is told, once, that /verbose shows fewer lines
const longCall = 30 * time.Second

// Most the log of tool calls grows to before it is turned over, and how many of the logs before it are kept
const (
	callLogLimit = 5 << 20
	callLogsKept = 3
)

// What the lines of a trail are besides the modes of tool progress: the card of tasks shown as text
const trailCard = "card"

// The tip a chat is told once a tool ran long, where /verbose may change what it shows
const progressTip = "💡 That tool took a while, and each step of the work shows here. If the lines are too many, send /verbose: each time " +
	"it goes on to the next of off, new, all, verbose and log. This tip shows once."

// Modes /verbose goes through in a chat, each the next of the one before
var verbosities = []string{gatewayconfig.ProgressOff, gatewayconfig.ProgressNew, gatewayconfig.ProgressAll, gatewayconfig.ProgressVerbose,
	gatewayconfig.ProgressLog}

// What each mode of tool progress shows, as /verbose tells it
var progressSaid = map[string]string{
	gatewayconfig.ProgressOff:     "nothing of the tools the agent runs shows",
	gatewayconfig.ProgressNew:     "a line shows each time the agent goes on to another tool",
	gatewayconfig.ProgressAll:     "a line shows for each tool call",
	gatewayconfig.ProgressVerbose: "each tool call shows with what the agent called the tool with",
	gatewayconfig.ProgressLog:     "nothing shows in the chat, and each call goes to tool_calls.log in the logs folder of the profile",
}

// The lines the tool calls of a reply show as in its chat, as the profile's tool progress says, in messages of their own apart from the
// reply's: built up in one message that is changed as lines come, a new one begun below each message of the reply that lands, or each in
// a message of its own. A card of tasks an app could not show itself goes the same way, as text the host changes
type trail struct {
	mu sync.Mutex
	// The reply shows no lines
	none bool
	// The tool progress of the app, of which ProgressNew, ProgressAll and ProgressVerbose give lines of tool calls, or the card of tasks
	// as text; and whether the thinking of the model shows among the lines, and the tools by their titles rather than their names
	mode               string
	thinking, friendly bool
	// Each line goes in a message of its own, as the profile asks or as the app took no change of a message
	apart bool
	// Most characters a message of lines holds as the app counts them, none for zero, and most of what a call works on that a line shows,
	// zero for the built-in length, which leaves the arguments of a verbose line whole
	limit, subjects int
	// Lines of the message being built and how many of them it shows, the line that came last as it came and how many times it came again
	lines []string
	shown int
	last  string
	count int
	// The message that shows the lines, empty before it is posted, and the text it shows
	id, text string
	// Lines of a trail whose lines go apart that are still to be posted
	queued []string
	// Every message the trail posted, which a clean up takes away
	posted []string
	// When the chat was last shown a change, and what shows the change that waits for the gap since then to be long enough
	at    time.Time
	timer *time.Timer
	// Tool of the call that last got a line, whether that line showed a command, and when each call still running started
	tool  string
	shell bool
	begun map[string]time.Time
	// The reply was stopped, so no line comes any more, or failed, so nothing is taken away; done once the reply ended
	stopped, failed, done bool
}

// Whether the tool progress gives the chat lines of tool calls
func callLines(mode string) bool {
	return mode == gatewayconfig.ProgressNew || mode == gatewayconfig.ProgressAll || mode == gatewayconfig.ProgressVerbose
}

// The definition of the tool of the name as the host's tools know it, and whether they do: a bare one of that name where they know none
func (g *Gateway) toolOf(name string) (tools.Def, bool) {
	if g.guard != nil {
		if def, ok := g.guard.Def(name); ok {
			return def, true
		}
	}
	return tools.Def{Name: name}, false
}

// The trail of the reply under way, made at its first line, nil where its chat is shown no lines: the reply is one that may be left out,
// as the lines would stay whatever the reply comes to, neither the mode nor the app's thinking lines show anything in the chat, or the
// app changes no message, which the lines build up by. Mode is what the lines are, the profile's tool progress or the card of tasks
func (g *Gateway) trailOf(f *follow, mode string) *trail {
	if f.trail != nil {
		if f.trail.none {
			return nil
		}
		return f.trail
	}
	f.trail = &trail{none: true}
	link, r := f.link, f.route
	thinking := mode != trailCard && link.shows(gatewayconfig.LeafThinking, false)
	if !callLines(mode) && mode != trailCard && !thinking {
		return nil
	}
	r.mu.Lock()
	quiet := r.Quiet
	r.mu.Unlock()
	conn, err := link.connection()
	if err != nil || quiet {
		return nil
	}
	if _, edits := conn.(Editor); !edits {
		return nil
	}
	cfg, name := link.Config, link.Platform.Name
	t := f.trail
	t.none, t.mode, t.thinking, t.begun = false, mode, thinking, map[string]time.Time{}
	t.friendly = link.shows(gatewayconfig.LeafFriendly, true)
	t.apart = mode != trailCard && link.says(gatewayconfig.LeafGrouping, "") == gatewayconfig.ProgressApart
	t.subjects = max(gatewayconfig.ShownCount(cfg, name, gatewayconfig.LeafPreview), 0)
	if t.limit = link.Platform.limit(cfg); t.limit > 128 {
		t.limit -= trailRoom
	}
	return t
}

// Shows the tool calls of the reply under way as lines in its chat, as the profile's tool progress for the app says, where no card of
// tasks takes their place: a line for each call that starts, or one only as the reply goes on to another tool, with what the call works
// on or with all it was called with. The log mode writes each call to the log of tool calls instead. A tool that asks the person
// something gets no line, as the question shows itself, and a call that ran long has the chat told once that /verbose shows fewer
// lines, where the profile lets /verbose change them
func (g *Gateway) trailed(ctx context.Context, f *follow, calls []Call) {
	if !f.replying {
		return
	}
	link := f.link
	cfg := link.Config
	mode := link.says(gatewayconfig.LeafProgress, "")
	if mode == gatewayconfig.ProgressLog {
		for _, call := range calls {
			if !call.Ended {
				g.logCall(link, call)
			}
		}
		return
	}
	if f.card != nil && f.card.tasker != nil {
		return
	}
	t := g.trailOf(f, mode)
	if t == nil {
		return
	}
	tip := false
	t.mu.Lock()
	for _, call := range calls {
		if call.Ended {
			begun, ok := t.begun[call.ID]
			delete(t.begun, call.ID)
			if ok && !t.stopped && t.mode == gatewayconfig.ProgressAll && time.Since(begun) >= longCall &&
				cfg.GetBool(gatewayconfig.ProgressCommand) && !cfg.GetBool(gatewayconfig.ProgressTipped) && !tip {
				t.add(progressTip)
				tip = true
			}
			continue
		}
		def, _ := g.toolOf(call.Tool)
		if call.ID != "" {
			t.begun[call.ID] = time.Now()
		}
		if !callLines(t.mode) || t.stopped || def.Icon == tools.IconAsk || t.mode == gatewayconfig.ProgressNew && call.Tool == t.tool {
			continue
		}
		t.tool = call.Tool
		t.add(t.line(def, call.Arguments))
	}
	t.mu.Unlock()
	if tip {
		if err := cfg.Change(gatewayconfig.ProgressTipped, true); err != nil {
			link.Log().Debug().Err(err).Msg("That the tip of /verbose was told could not be kept")
		}
	}
	g.showLines(ctx, f, t, false)
}

// What a line of tool progress says of a call that starts: the sign and the title of its tool, then what the call works on, or in verbose
// mode all it was called with. The command a shell runs shows as code, its first line unless the mode is verbose, under the title of its
// tool only where the line before showed no command. Called with the trail held
func (t *trail) line(def tools.Def, arguments string) string {
	name := def.Label()
	if !t.friendly {
		name = def.Name
	}
	head := def.Sign() + " " + strs.Filled(name, "Tool")
	verbose := t.mode == gatewayconfig.ProgressVerbose
	// A line of a call shows the preview length the profile sets, the built-in one where it sets none
	most := cmp.Or(t.subjects, gatewayconfig.PreviewBuiltIn)
	if def.Icon == tools.IconShell {
		if command := strings.TrimRightFunc(argument(arguments, def.Subject), unicode.IsSpace); strings.TrimSpace(command) != "" {
			if !verbose {
				first, _, more := strings.Cut(command, "\n")
				switch {
				case len([]rune(first)) > most:
					first = strs.Fit(first, most, "...")
				case more:
					first += " ..."
				}
				command = first
			}
			line := "```\n" + command + "\n```"
			if !t.shell {
				line = head + "\n" + line
			}
			t.shell = true
			return line
		}
	}
	t.shell = false
	if verbose {
		if keys, given := arguedWith(arguments, t.subjects); len(keys) > 0 {
			return head + "(" + strings.Join(keys, ", ") + ")\n" + given
		}
	}
	subject := def.SubjectOf(arguments)
	if subject == "" {
		return head + "..."
	}
	return head + ": \"" + strs.Fit(subject, most, "...") + "\""
}

// The text of the argument of the name a call was called with as it was given, empty where it gave none; the first argument that is text
// where no name is given
func argument(arguments, name string) string {
	var given map[string]any
	if json.Unmarshal([]byte(arguments), &given) != nil {
		return ""
	}
	if name != "" {
		text, _ := given[name].(string)
		return text
	}
	for _, key := range slices.Sorted(maps.Keys(given)) {
		if text, ok := given[key].(string); ok && strings.TrimSpace(text) != "" {
			return text
		}
	}
	return ""
}

// Escapes of JSON whose letter a line of verbose tool progress shows as what it stands for inside the code
var escaped = regexp.MustCompile(`\\(.)`)

// The names of the arguments a call was called with, in order, and the arguments as a line of JSON shown as code, at most so many
// characters of it where most limits them; nothing for a call with no arguments
func arguedWith(arguments string, most int) ([]string, string) {
	var given map[string]any
	if json.Unmarshal([]byte(arguments), &given) != nil || len(given) == 0 {
		return nil, ""
	}
	keys := slices.Sorted(maps.Keys(given))
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, plainJSON(key)+": "+plainJSON(given[key]))
	}
	text := "{" + strings.Join(parts, ", ") + "}"
	if most > 0 {
		text = strs.Fit(text, most, "...")
	}
	if strings.Contains(text, "```") {
		return keys, text
	}
	// Line ends and tabs inside the arguments read as what they are
	text = escaped.ReplaceAllStringFunc(text, func(escape string) string {
		switch escape[1:] {
		case "n":
			return "\n"
		case "t":
			return "\t"
		}
		return escape
	})
	return keys, "```\n" + text + "\n```"
}

// The value as JSON on one line, with what HTML would read otherwise left as it is
func plainJSON(value any) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(value) != nil {
		return strconv.Quote(fmt.Sprint(value))
	}
	return strings.TrimRight(out.String(), "\n")
}

// The line with how many times it came, after a block of code it ends with on a line of its own
func repeated(line string, times int) string {
	count := "(×" + strconv.Itoa(times) + ")"
	if body := strings.TrimRight(line, "\r\n"); strings.HasSuffix(body, "```") {
		return body + "\n" + count
	}
	return line + " " + count
}

// Adds a line, one the same as the line that came last counting it again rather than coming twice. Called with the trail held
func (t *trail) add(line string) {
	if line == t.last && (t.apart || len(t.lines) > 0) {
		t.count++
		counted := repeated(line, t.count+1)
		if t.apart {
			t.queued = append(t.queued, counted)
		} else {
			t.lines[len(t.lines)-1] = counted
		}
		return
	}
	t.last, t.count = line, 0
	if t.apart {
		t.queued = append(t.queued, line)
		return
	}
	t.lines = append(t.lines, line)
}

// Shows the chat the lines that came since it was last shown them, once the gap since the last change is long enough, or at once where
// now says so, such as before a message of the reply lands below them; what waits for the gap is shown by a timer once it is over
func (g *Gateway) showLines(ctx context.Context, f *follow, t *trail, now bool) {
	link, r := f.link, f.route
	r.posting.Lock()
	defer r.posting.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done || len(t.queued) == 0 && (len(t.lines) == 0 || t.shown == len(t.lines) && t.id != "" &&
		t.text == link.Platform.render(strings.Join(t.lines, "\n"))) {
		return
	}
	if wait := trailEvery - time.Since(t.at); !now && !t.at.IsZero() && wait > 0 {
		if t.timer == nil {
			t.timer = time.AfterFunc(wait, func() {
				t.mu.Lock()
				t.timer = nil
				t.mu.Unlock()
				g.showLines(link.ctx, f, t, false)
			})
		}
		return
	}
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	conn, err := link.connection()
	if err != nil {
		return
	}
	chat := r.chat()
	quiet := link.Config.GetString(gatewayconfig.Notifications(link.Platform.Name)) == gatewayconfig.NotifyImportant
	if !t.apart {
		t.together(ctx, link, conn, chat, quiet)
	}
	if t.apart {
		t.alone(ctx, link, conn, chat, quiet)
	}
	t.at = time.Now()
	// An app that stops saying the bot writes once a message lands is told again, as the reply goes on
	if typer, ok := conn.(Typer); ok && link.shows(gatewayconfig.LeafTyping, true) {
		typer.Typing(ctx, chat)
	}
}

// Brings the messages of lines that build up in line with the lines: the message that shows them is changed, and lines past what one
// message holds go on in the next, the message they outgrew settled. An app that takes no change of a message, or tells no id of one, has
// each line that comes from then on go in a message of its own. Called with the chat's posting and the trail held
func (t *trail) together(ctx context.Context, link *Link, conn Connection, chat Chat, quiet bool) {
	if len(t.lines) == 0 {
		return
	}
	editor, _ := conn.(Editor)
	groups := t.groups(link)
	for i, group := range groups {
		text := link.Platform.render(strings.Join(group, "\n"))
		if t.limit > 0 && link.Platform.measure(text) > t.limit {
			if parts := Split(strings.Join(group, "\n"), t.limit, link.Platform.render, link.Platform.measure); len(parts) > 0 {
				text = parts[0]
			}
		}
		last := i == len(groups)-1
		if t.id != "" {
			if text != t.text {
				err := errFixed
				if editor != nil {
					err = editor.Edit(ctx, chat, t.id, Outgoing{Text: text, Silent: quiet, Growing: true, Role: Progress})
				}
				if err != nil {
					var later *Later
					if errors.As(err, &later) {
						return
					}
					link.Log().Debug().Str("chat", chat.ID).Err(err).
						Msg("The app took no change of a message of tool progress, so each line goes alone")
					t.apart = true
					t.queued = append(t.queued, t.unshown(groups[i:])...)
					settle(ctx, conn, chat, []string{t.id})
					t.id, t.text, t.lines, t.shown = "", "", nil, 0
					return
				}
				t.text = text
			}
			if !last {
				settle(ctx, conn, chat, []string{t.id})
				t.id, t.text = "", ""
			}
			continue
		}
		sent, err := conn.Send(ctx, chat, Outgoing{Text: text, Silent: quiet, Growing: true, Role: Progress})
		if err != nil {
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("A message of tool progress could not be posted")
			return
		}
		t.posted = append(t.posted, sent.IDs...)
		if sent.ID() == "" {
			t.apart = true
			t.queued = append(t.queued, slices.Concat(groups[i+1:]...)...)
			t.lines, t.shown = nil, 0
			return
		}
		if !last {
			settle(ctx, conn, chat, sent.IDs)
			continue
		}
		t.id, t.text = sent.ID(), text
	}
	t.lines = groups[len(groups)-1]
	t.shown = len(t.lines)
}

// Lines of the groups the message being changed does not show yet, its last line at least, as it may have come again since. Called with
// the trail held
func (t *trail) unshown(groups [][]string) []string {
	var out []string
	for i, group := range groups {
		from := 0
		if i == 0 {
			from = min(t.shown, len(group))
		}
		out = append(out, group[from:]...)
	}
	if len(out) == 0 && len(t.lines) > 0 {
		out = []string{t.lines[len(t.lines)-1]}
	}
	return out
}

// The lines of the message being built in the groups each message holds, as many lines to a message as fit what the app takes once
// rendered. Called with the trail held
func (t *trail) groups(link *Link) [][]string {
	if t.limit <= 0 {
		return [][]string{t.lines}
	}
	var out [][]string
	var current []string
	for _, line := range t.lines {
		candidate := append(slices.Clone(current), line)
		if len(current) > 0 && link.Platform.measure(link.Platform.render(strings.Join(candidate, "\n"))) > t.limit {
			out = append(out, current)
			candidate = []string{line}
		}
		current = candidate
	}
	return append(out, current)
}

// Posts each line still to be posted in a message of its own. A line the app would not take is dropped, so one that never goes holds no
// other back. Called with the chat's posting and the trail held
func (t *trail) alone(ctx context.Context, link *Link, conn Connection, chat Chat, quiet bool) {
	for len(t.queued) > 0 {
		line := t.queued[0]
		t.queued = t.queued[1:]
		text := link.Platform.render(line)
		if t.limit > 0 && link.Platform.measure(text) > t.limit {
			if parts := Split(line, t.limit, link.Platform.render, link.Platform.measure); len(parts) > 0 {
				text = parts[0]
			}
		}
		sent, err := conn.Send(ctx, chat, Outgoing{Text: text, Silent: quiet, Role: Progress})
		if err != nil {
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("A line of tool progress could not be posted")
			continue
		}
		t.posted = append(t.posted, sent.IDs...)
	}
}

// Parts the lines shown so far from those to come, as a message of the reply, a prompt or a notice is about to land below them: what
// waits is shown first, and the lines after go in a new message below what landed. A card of tasks shown as text stays the one message
// it is
func (g *Gateway) parted(ctx context.Context, f *follow) {
	t := f.trail
	if t == nil || t.none {
		return
	}
	g.showLines(ctx, f, t, true)
	if t.mode == trailCard {
		return
	}
	t.mu.Lock()
	id := t.id
	// Lines the app would not take yet, as it asked to wait, begin the next message rather than being lost
	waiting := slices.Clone(t.lines[min(t.shown, len(t.lines)):])
	t.id, t.text, t.lines, t.shown, t.last, t.count, t.shell = "", "", waiting, 0, "", 0, false
	t.mu.Unlock()
	if id == "" {
		return
	}
	if conn, err := f.link.connection(); err == nil {
		settle(ctx, conn, f.route.chat(), []string{id})
	}
}

// Marks a reply that was stopped, which shows no more lines, or that failed, whose lines and notices are never taken away
func (g *Gateway) halted(f *follow, stopped, failed bool) {
	if w := f.work; w != nil {
		w.mu.Lock()
		w.failed = w.failed || failed
		w.mu.Unlock()
	}
	t := f.trail
	if t == nil {
		return
	}
	t.mu.Lock()
	t.stopped = t.stopped || stopped
	t.failed = t.failed || failed
	t.mu.Unlock()
}

// Ends the trail of the reply that ended, or that the chat stopped hearing of: what waits is shown and the message that grew is settled.
// Where the reply ended here without failing and the profile has tool progress cleaned up, the messages of lines are taken away, where the
// app takes messages back
func (g *Gateway) untrail(ctx context.Context, f *follow, ended bool) {
	t := f.trail
	f.trail = nil
	if t == nil || t.none {
		return
	}
	g.showLines(ctx, f, t, true)
	t.mu.Lock()
	t.done = true
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	id, posted, failed := t.id, slices.Clone(t.posted), t.failed
	t.mu.Unlock()
	link, r := f.link, f.route
	conn, err := link.connection()
	if err != nil {
		return
	}
	chat := r.chat()
	if id != "" {
		settle(ctx, conn, chat, []string{id})
	}
	deleter, ok := conn.(Deleter)
	if !ok || !ended || failed || !link.shows(gatewayconfig.LeafCleanup, false) {
		return
	}
	r.posting.Lock()
	defer r.posting.Unlock()
	for _, message := range posted {
		if err := deleter.Delete(ctx, chat, message); err != nil {
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("A message of tool progress could not be taken away")
		}
	}
}

// File of the log of the tool calls the chats of the profile of the settings saw, tool_calls.log in its logs folder
func CallsLog(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", "tool_calls.log")
}

// Writes a call that starts to the log of tool calls of the profile, tool_calls.log in its logs folder, turned over once it grows past
// its limit: the time, the tool and what the call works on, with what reads as a secret masked
func (g *Gateway) logCall(link *Link, call Call) {
	def, _ := g.toolOf(call.Tool)
	line := time.Now().Format("2006-01-02 15:04:05") + "  " + strs.Filled(call.Tool, "tool") + ":"
	if subject := def.SubjectOf(call.Arguments); subject != "" {
		line += " \"" + subject + "\""
	}
	line = redact.Logged(line) + "\n"
	path := CallsLog(link.Config.In(link.Profile()))
	g.logging.Lock()
	defer g.logging.Unlock()
	if g.trails == nil {
		g.trails = map[string]*logx.File{}
	}
	file, ok := g.trails[path]
	if !ok {
		file = logx.NewFile(path, callLogLimit, callLogsKept)
		g.trails[path] = file
	}
	if _, err := file.Write([]byte(line)); err != nil {
		link.Log().Warn().Err(err).Msg("The log of tool calls could not be written")
	}
}

// Closes the logs of tool calls the chats wrote to
func (g *Gateway) closeTrails() {
	g.logging.Lock()
	defer g.logging.Unlock()
	for path, file := range g.trails {
		file.Close()
		delete(g.trails, path)
	}
}

// Has the chat app of the chat a session of the profile talks to show the next mode of tool progress, where the profile lets /verbose
// change it: what the chat is told
func (g *Gateway) Verbose(ctx context.Context, cfg *config.Config, session string) (string, error) {
	link, _, ok := g.chatting(cfg.Profile(), session)
	if !ok {
		return "", ErrNoChat
	}
	if !link.Config.GetBool(gatewayconfig.ProgressCommand) {
		return "", errors.New("/verbose is off for chat apps. Turn on Progress command in /settings chat apps to use it.")
	}
	name := link.Platform.Name
	at := slices.Index(verbosities, link.says(gatewayconfig.LeafProgress, ""))
	if at < 0 {
		at = slices.Index(verbosities, gatewayconfig.ProgressAll)
	}
	next := verbosities[(at+1)%len(verbosities)]
	if err := link.Config.Change(gatewayconfig.Progress(name), next); err != nil {
		return "", fmt.Errorf("Tool progress of %s was not changed. %s", link.Platform.Title, strs.Full(err.Error()))
	}
	return fmt.Sprintf("Tool progress in %s is %s now: %s. It holds from the next message on.", link.Platform.Title, next,
		progressSaid[next]), nil
}
