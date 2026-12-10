package gateway

import (
	"bytes"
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
	"github.com/nickheyer/icebath/v2/internal/terminal"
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
const progressTip = "💡 That tool took a while, and each step shows here. If that is too noisy, send /verbose to cycle through " +
	"off, new, all, verbose and log. This tip shows once."

// Modes /verbose goes through in a chat, each the next of the one before
var verbosities = []string{gatewayconfig.ProgressOff, gatewayconfig.ProgressNew, gatewayconfig.ProgressAll, gatewayconfig.ProgressVerbose,
	gatewayconfig.ProgressLog}

// What each mode of tool progress shows, as /verbose tells it
var progressSaid = map[string]string{
	gatewayconfig.ProgressOff:     "tool calls are hidden",
	gatewayconfig.ProgressNew:     "a line shows each time the agent goes on to another tool",
	gatewayconfig.ProgressAll:     "a line shows for each tool call",
	gatewayconfig.ProgressVerbose: "each tool call shows with its arguments",
	gatewayconfig.ProgressLog:     "nothing shows in the chat, and each call is written to tool_calls.log in the profile's logs folder",
}

// trail is the line set that shows a reply's tool calls in its chat, following the profile's tool progress setting, in messages apart from
// the reply messages: built up in one message that is edited as lines arrive, with a new one started below each reply message that lands,
// or each line in its own message. A task card that an app could not show goes the same way, as text the host edits.
type trail struct {
	mu sync.Mutex
	// The reply shows no lines
	none bool
	// The tool progress of the app, of which ProgressNew, ProgressAll and ProgressVerbose give lines of tool calls, or the card of tasks
	// as text. And whether the thinking of the model shows among the lines, and the tools by their titles rather than their names
	mode               string
	thinking, friendly bool
	// Each line goes in a message of its own, as the profile asks or as the app took no change of a message
	apart bool
	// limit is the most characters a message of lines can have, counted the app's way. It is zero when the app has no limit.
	limit int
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
	// The reply was stopped, so no line comes any more, or failed, so nothing is taken away. Done once the reply ended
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

// trailOf returns the current reply's trail, made at its first line. It is nil when the chat is shown no lines: the reply may be left out,
// because the lines would stay whatever the reply's outcome, neither the mode nor the app's thinking lines show anything in the chat, or
// the app can't edit messages, which building up lines needs. Mode says what the lines are: the profile's tool progress or the task card.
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
	t := f.trail
	t.none, t.mode, t.thinking, t.begun = false, mode, thinking, map[string]time.Time{}
	t.friendly = link.shows(gatewayconfig.LeafFriendly, true)
	t.apart = mode != trailCard && link.says(gatewayconfig.LeafGrouping, "") == gatewayconfig.ProgressApart
	if t.limit = link.Platform.limit(link.Config); t.limit > 128 {
		t.limit -= trailRoom
	}
	return t
}

// trailed shows the current reply's tool calls as lines in its chat, following the app's tool progress setting, when no task card replaces
// them: a line for each call that starts, or only when the reply moves to another tool, with the call's subject or every argument. The log
// mode writes each call to the tool call log instead. A tool that asks the user something has no line because the question shows itself,
// and after a long call the chat gets a one-time note that /verbose shows fewer lines, when the profile lets /verbose change them.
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
				cfg.GetBool(gatewayconfig.ProgressCommand) && !cfg.GetBool(gatewayconfig.ProgressTipped) {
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
		t.add(cfg, t.line(def, call.Arguments))
	}
	t.mu.Unlock()
	// The tip is recorded before it shows, and a record that could not be saved leaves it for the next long call
	if tip {
		if err := cfg.Change(gatewayconfig.ProgressTipped, true); err != nil {
			link.Log().Debug().Err(err).Msg("The /verbose tip's shown-once record could not be saved, so the tip waits for the next long call")
		} else {
			t.mu.Lock()
			t.add(cfg, progressTip)
			t.mu.Unlock()
		}
	}
	g.showLines(ctx, f, t, false)
}

// line returns what a tool progress line says about a call that starts: the sign and the title of its tool, then the call's full subject,
// or in verbose mode every argument. The full command a shell runs shows as code, under its tool's title only when the line before did not
// show a command. It is called with the trail held.
func (t *trail) line(def tools.Def, arguments string) string {
	name := def.Label()
	if !t.friendly {
		name = def.Name
	}
	head := def.Sign() + " " + strs.Filled(name, "Tool")
	verbose := t.mode == gatewayconfig.ProgressVerbose
	if def.Icon == tools.IconShell {
		if command := strings.TrimRightFunc(argument(arguments, def.Subject), unicode.IsSpace); strings.TrimSpace(command) != "" {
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
		if keys, given := arguedWith(arguments); len(keys) > 0 {
			return head + "(" + strings.Join(keys, ", ") + ")\n" + given
		}
	}
	subject := def.SubjectOf(arguments)
	if subject == "" {
		return head + "..."
	}
	return head + ": \"" + subject + "\""
}

// The text of the argument of the name a call was called with as it was given, empty where it gave none. The first argument that is text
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

// escaped matches the JSON escapes that a verbose tool progress line shows as the characters they stand for inside the code.
var escaped = regexp.MustCompile(`\\(.)`)

// arguedWith returns the names of a call's arguments, in order, and the full arguments as a line of JSON shown as code. A call without
// arguments gives empty results.
func arguedWith(arguments string) ([]string, string) {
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

// Adds a line with every secret in it masked, as all text a chat is sent has, one the same as the line that came last counting it again
// rather than coming twice. The line is masked whole as it comes, before the app's markup is written and before a line too long for one
// message is cut, so no secret is cut in two halves a mask would each miss. The messages of lines send what the lines hold. Called with
// the trail held
func (t *trail) add(cfg *config.Config, line string) {
	line = terminal.RedactChat(cfg, line)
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
// now says so, such as before a message of the reply lands below them. What waits for the gap is shown by a timer once it is over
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

// together brings the growing line messages up to date with the lines: the message that shows them is edited, and lines past one message's
// limit continue in the next, after the full message is settled. When the app refuses an edit or does not return a message id, each line after
// that goes in its own message. It is called with the chat's posting and the trail held.
func (t *trail) together(ctx context.Context, link *Link, conn Connection, chat Chat, quiet bool) {
	if len(t.lines) == 0 {
		return
	}
	editor, _ := conn.(Editor)
	groups := t.groups(link)
	for i, group := range groups {
		text := link.Platform.render(strings.Join(group, "\n"))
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
						Msg("The app rejected a tool progress edit, so each line is posted separately")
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
	// When the last line was split into pieces, add does not count its repeat, so the same line coming again is posted in full.
	if last := groups[len(groups)-1]; len(last) == 0 || last[len(last)-1] != t.lines[len(t.lines)-1] {
		t.last, t.count = "", 0
	}
	t.lines = groups[len(groups)-1]
	t.shown = len(t.lines)
}

// unshown returns the lines in the groups that the message being edited does not show yet, and at least its last line, because that line
// may have repeated since. It is called with the trail held.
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

// groups returns the lines of the message being built, grouped as many to a message as fit the app's limit once rendered. A line over one
// message's limit is split into pieces, each in its own message except the last, so none of its characters are lost. It is called with the
// trail held.
func (t *trail) groups(link *Link) [][]string {
	if t.limit <= 0 {
		return [][]string{t.lines}
	}
	render, measure := link.Platform.render, link.Platform.measure
	fits := func(lines []string) bool { return measure(render(strings.Join(lines, "\n"))) <= t.limit }
	var out [][]string
	var current []string
	for _, line := range t.lines {
		if !fits([]string{line}) {
			if len(current) > 0 {
				out = append(out, current)
			}
			parts := pieces(line, t.limit, render, measure)
			for _, part := range parts[:len(parts)-1] {
				out = append(out, []string{part})
			}
			current = []string{parts[len(parts)-1]}
			continue
		}
		candidate := append(slices.Clone(current), line)
		if len(current) > 0 && !fits(candidate) {
			out = append(out, current)
			candidate = []string{line}
		}
		current = candidate
	}
	return append(out, current)
}

// alone posts each waiting line in its own message, and a line over one message's limit in several messages, so none of its characters are
// lost. When the app refuses a message, the message is dropped, so it never delays the others. It is called with the chat's posting and the
// trail held.
func (t *trail) alone(ctx context.Context, link *Link, conn Connection, chat Chat, quiet bool) {
	for len(t.queued) > 0 {
		line := t.queued[0]
		t.queued = t.queued[1:]
		for _, text := range Split(line, t.limit, link.Platform.render, link.Platform.measure) {
			sent, err := conn.Send(ctx, chat, Outgoing{Text: text, Silent: quiet, Role: Progress})
			if err != nil {
				link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("A line of tool progress could not be posted")
				continue
			}
			t.posted = append(t.posted, sent.IDs...)
		}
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
		return "", fmt.Errorf("Tool progress in %s was not changed. %s", link.Platform.Title, strs.Full(err.Error()))
	}
	return fmt.Sprintf("Tool progress in %s is now %s: %s. It applies from the next message.", link.Platform.Title, next,
		progressSaid[next]), nil
}
