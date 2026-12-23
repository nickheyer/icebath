package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// trailEvery is the minimum interval between tool progress message updates.
const trailEvery = 1500 * time.Millisecond

// trailRoom reserves space below the platform message limit for repeat-count suffixes.
const trailRoom = 64

// longCall is the call duration after which the one-time /verbose tip is shown.
const longCall = 30 * time.Second

// callLogLimit and callLogsKept bound rotation of tool_calls.log.
const (
	callLogLimit = 5 << 20
	callLogsKept = 3
)

// trailCard identifies text-fallback task card trails.
const trailCard = "card"

// progressTip is shown once after a long tool call when /verbose is enabled.
const progressTip = "💡 That tool took a while. Use /verbose to cycle progress output (off, new, all, verbose, log). This tip appears once."

// verbosities lists /verbose progress modes in cycle order.
var verbosities = []string{gatewayconfig.ProgressOff, gatewayconfig.ProgressNew, gatewayconfig.ProgressAll, gatewayconfig.ProgressVerbose,
	gatewayconfig.ProgressLog}

// progressSaid returns the description of a progress mode for /verbose responses, and an empty string when the mode is unknown.
func progressSaid(mode string) string {
	switch mode {
	case gatewayconfig.ProgressOff:
		return "tool calls are hidden"
	case gatewayconfig.ProgressNew:
		return "shows a line when switching to a different tool"
	case gatewayconfig.ProgressAll:
		return "shows a line for each tool call"
	case gatewayconfig.ProgressVerbose:
		return "shows each tool call with its arguments"
	case gatewayconfig.ProgressLog:
		return "hidden in chat and logged to tool_calls.log in the profile logs folder"
	}
	return ""
}

// trail manages tool progress messages for a reply, either editing a single message or posting per line.
// It is also used for text-fallback task cards when native task cards are unsupported.
type trail struct {
	mu sync.Mutex
	// True when progress display is disabled for this reply.
	none bool
	// Progress mode (ProgressNew/All/Verbose or trailCard), thinking display flag, and friendly tool-name flag.
	mode               string
	thinking, friendly bool
	// True when each line is posted as its own message rather than edited into one message.
	apart bool
	// Maximum size per progress message after rendering (zero if unlimited), measured by measure.
	limit   int
	measure func(text string) int
	// Buffered lines for the active message, displayed line count, last line text, and repeat count.
	lines []string
	shown int
	last  string
	count int
	// Active editable progress message ID and its last rendered text.
	id, text string
	// Queued lines waiting to be posted individually when apart is true.
	queued []string
	// Message IDs posted by this trail, tracked for optional post-reply cleanup.
	posted []string
	// Timestamp of the last display update and debounce timer.
	at    time.Time
	timer *time.Timer
	// Last tool name, shell block state, and start times of active calls.
	tool  string
	shell bool
	begun map[string]time.Time
	// Lifecycle flags for stopping updates or skipping cleanup on failure.
	stopped, failed, done bool
}

// callLines reports whether mode renders tool calls as chat lines.
func callLines(mode string) bool {
	return mode == gatewayconfig.ProgressNew || mode == gatewayconfig.ProgressAll || mode == gatewayconfig.ProgressVerbose
}

// toolOf returns the registered tool definition for name, or a bare fallback.
func (g *Gateway) toolOf(name string) (tools.Def, bool) {
	if g.guard != nil {
		if def, ok := g.guard.Def(name); ok {
			return def, true
		}
	}
	return tools.Def{Name: name}, false
}

// trailOf initializes and returns the reply's progress trail, or nil if disabled or unsupported.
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
	fit := link.fit(r.chat())
	if t.limit, t.measure = fit.Limit, fit.Measure; t.limit > 128 {
		t.limit -= trailRoom
	}
	return t
}

// trailed renders tool call progress lines or logs calls according to the platform progress mode.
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
		if !callLines(t.mode) || t.stopped || def.Interactive || t.mode == gatewayconfig.ProgressNew && call.Tool == t.tool {
			continue
		}
		t.tool = call.Tool
		t.add(cfg, t.line(def, call.Arguments))
	}
	t.mu.Unlock()
	// Persist the tip flag before displaying so a failed write retries on the next long call.
	if tip {
		if err := cfg.Change(gatewayconfig.ProgressTipped, true); err != nil {
			link.Log().Debug().Err(err).Msg("Failed to save /verbose tip flag; will retry on next long call")
		} else {
			t.mu.Lock()
			t.add(cfg, progressTip)
			t.mu.Unlock()
		}
	}
	g.showLines(ctx, f, t, false)
}

// line formats a tool call progress entry (shell code block, verbose arguments, or tool subject).
// Must be called with t.mu held.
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

// argument extracts the named string argument, or the first non-empty string argument if name is empty.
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

// escaped matches JSON newline and tab escape sequences for readable verbose output.
var escaped = lazyRegexp(`\\(.)`)

// arguedWith formats sorted argument keys and a JSON code block for verbose progress lines.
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
	// Render escaped newlines and tabs literally inside code blocks.
	text = escaped().ReplaceAllStringFunc(text, func(escape string) string {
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

// plainJSON encodes value as single-line JSON without HTML escaping.
func plainJSON(value any) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(value) != nil {
		return strconv.Quote(fmt.Sprint(value))
	}
	return strings.TrimRight(out.String(), "\n")
}

// repeated appends a repeat multiplier suffix to a progress line.
func repeated(line string, times int) string {
	count := "(×" + strconv.Itoa(times) + ")"
	if body := strings.TrimRight(line, "\r\n"); strings.HasSuffix(body, "```") {
		return body + "\n" + count
	}
	return line + " " + count
}

// add redacts secrets from line and appends it, collapsing consecutive duplicates under t.mu.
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

// showLines flushes pending progress lines immediately or schedules a debounced update.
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
				defer g.sparedOn(link, f.route, "showing a reply's progress lines")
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
	// Refresh typing indicator since posting clears it on some platforms.
	if typer, ok := conn.(Typer); ok && link.shows(gatewayconfig.LeafTyping, true) {
		typer.Typing(ctx, chat)
	}
}

// together updates or splits the combined progress message, falling back to per-line posts on edit failure.
// Must be called with r.posting and t.mu held.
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
						Msg("Progress edit rejected; switching to separate messages per line")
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
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Failed to post tool progress message")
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
	// Reset repeat tracking when the last line was split across messages.
	if last := groups[len(groups)-1]; len(last) == 0 || last[len(last)-1] != t.lines[len(t.lines)-1] {
		t.last, t.count = "", 0
	}
	t.lines = groups[len(groups)-1]
	t.shown = len(t.lines)
}

// unshown returns lines not yet posted in the current progress message. Must be called with t.mu held.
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

// measured returns how the trail measures a message for its limit: the chat's own measure, or the platform's before one was set.
func (t *trail) measured(link *Link) func(text string) int {
	if t.measure != nil {
		return t.measure
	}
	return link.Platform.measure
}

// groups batches lines into platform-sized messages, splitting oversized lines. Must be called with t.mu held.
func (t *trail) groups(link *Link) [][]string {
	if t.limit <= 0 {
		return [][]string{t.lines}
	}
	render, measure := link.Platform.render, t.measured(link)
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

// alone posts each queued progress line as separate messages. Must be called with r.posting and t.mu held.
func (t *trail) alone(ctx context.Context, link *Link, conn Connection, chat Chat, quiet bool) {
	for len(t.queued) > 0 {
		line := t.queued[0]
		t.queued = t.queued[1:]
		for _, text := range Split(line, t.limit, link.Platform.render, t.measured(link)) {
			sent, err := conn.Send(ctx, chat, Outgoing{Text: text, Silent: quiet, Role: Progress})
			if err != nil {
				link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Failed to post tool progress line")
				continue
			}
			t.posted = append(t.posted, sent.IDs...)
		}
	}
}

// parted flushes pending progress lines and starts a new trail message below subsequent reply posts.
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
	// Carry over unposted lines to the next message instead of dropping them.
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

// halted marks the reply as stopped or failed so progress updates and cleanup behave accordingly.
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

// untrail flushes remaining progress lines, finalizes the reply message, and deletes progress posts if cleanup is enabled.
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
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Failed to delete tool progress message")
		}
	}
}

// CallsLog returns the path to tool_calls.log for cfg's active profile.
func CallsLog(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", "tool_calls.log")
}

// logCall appends a redacted tool call entry to the profile's rotating tool_calls.log.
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
		link.Log().Warn().Err(err).Msg("Failed to write tool_calls.log")
	}
}

// closeTrails closes all open tool call log files.
func (g *Gateway) closeTrails() {
	g.logging.Lock()
	defer g.logging.Unlock()
	for path, file := range g.trails {
		file.Close()
		delete(g.trails, path)
	}
}

// Verbose cycles the platform tool progress mode for /verbose.
func (g *Gateway) Verbose(ctx context.Context, cfg *config.Config, session string) (string, error) {
	link, _, ok := g.chatting(cfg.Profile(), session)
	if !ok {
		return "", ErrNoChat
	}
	if !link.Config.GetBool(gatewayconfig.ProgressCommand) {
		return "", errors.New("/verbose is turned off for chat apps. Turn it on with /settings " + gatewayconfig.ProgressCommand + ".")
	}
	name := link.Platform.Name
	at := slices.Index(verbosities, link.says(gatewayconfig.LeafProgress, ""))
	if at < 0 {
		at = slices.Index(verbosities, gatewayconfig.ProgressAll)
	}
	next := verbosities[(at+1)%len(verbosities)]
	if err := link.Config.Change(gatewayconfig.Progress(name), next); err != nil {
		return "", fmt.Errorf("Failed to update tool progress in %s. %s", link.Platform.Title, strs.Full(err.Error()))
	}
	return fmt.Sprintf("Tool progress in %s set to %s: %s. Applies from the next message.", link.Platform.Title, next,
		progressSaid(next)), nil
}
