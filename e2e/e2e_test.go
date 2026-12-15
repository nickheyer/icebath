//go:build linux

package e2e

import (
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

func TestMain(m *testing.M) {
	Seated()
	os.Exit(m.Run())
}

// exchange defines a user prompt and the mock server's scripted response, optional tool command, and follow-up reply.
type exchange struct {
	say       string
	thought   string
	reply     string
	command   string
	after     string
	pace      time.Duration
	midstream string
	approve   bool
}

var talk = []exchange{
	{say: "Hello, who are you?", reply: "I am the local mock model. How can I help?"},
	{say: "Show me your formatting", reply: "# Formatting sample\n\nHere is **bold**, *italic*, `code` and a [link](https://icebath.app).\n\n" +
		"## A list\n\n1. First the install\n2. Then the first run\n   - with a nested point\n   - and another\n3. Then the tour\n\n" +
		"## Code\n\n```go\nfunc main() {\n\tfmt.Println(\"hello from the tour\")\n}\n```\n\n" +
		"## A table\n\n| Screen | Opens with | Shows |\n|---|---|---|\n| Commands | a key | Every command |\n| Settings | a command | Every setting |\n\n" +
		"> A quote, to close.\n\nEnd of formatting sample."},
	{say: "Think it through first", thought: "The user wants to see reasoning. I work out what is asked, what I know, and the short answer. " +
		"Then I answer in one line.", reply: "The short answer is yes."},
	{say: "Tell me a long story", reply: story(), pace: 25 * time.Millisecond, midstream: "Part 2"},
	{say: "List the files here", reply: "I will list them.", command: "ls -la", after: "The listing is above."},
	{say: "Delete the build folder", reply: "I will remove it.", command: "rm -rf ./build", after: "The folder was deleted.", approve: true},
}

func story() string {
	var parts []string
	for part := 1; part <= 12; part++ {
		lines := []string{fmt.Sprintf("## Part %d\n\n", part)}
		for line := 1; line <= 6; line++ {
			lines = append(lines, fmt.Sprintf("This is sentence %d of part %d, written so the reply runs past the bottom of the window. ", line, part))
		}
		parts = append(parts, strings.Join(lines, ""))
	}
	return strings.Join(parts, "\n\n") + "\n\nThe story ends here."
}

// last returns the final sentence of a reply.
func last(reply string) string {
	return reply[max(strings.LastIndex(reply, "\n"), strings.LastIndex(reply, ". ")+1)+1:]
}

// provider serves mock OpenAI-compatible /v1/models and /v1/chat/completions endpoints.
type provider struct{ say func(string, ...any) }

var models = []string{"tour-large", "tour-small"}

func (p provider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.say("%s %s", r.Method, r.URL.Path)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		var listed []map[string]any
		for _, id := range models {
			listed = append(listed, map[string]any{"id": id, "object": "model", "owned_by": "tour", "context_length": 200000})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": listed})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
		p.chat(w, r)
	default:
		http.NotFound(w, r)
	}
}

type asked struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Tools  []offered `json:"tools"`
	Format struct {
		Schema struct {
			Schema map[string]any `json:"schema"`
		} `json:"json_schema"`
	} `json:"response_format"`
}

type offered struct {
	Function struct {
		Name string `json:"name"`
	} `json:"function"`
}

// said extracts plain text from a string or content-part array.
func said(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	var parts []struct {
		Text string `json:"text"`
	}
	json.Unmarshal(content, &parts)
	for _, part := range parts {
		text += part.Text
	}
	return text
}

// fill synthesizes a sample value matching a JSON schema for structured-output requests.
func fill(schema map[string]any) any {
	kind, _ := schema["type"].(string)
	switch kind {
	case "object":
		value := map[string]any{}
		properties, _ := schema["properties"].(map[string]any)
		required, _ := schema["required"].([]any)
		for _, name := range required {
			property, _ := properties[fmt.Sprint(name)].(map[string]any)
			value[fmt.Sprint(name)] = fill(property)
		}
		return value
	case "array":
		items, _ := schema["items"].(map[string]any)
		return []any{fill(items)}
	case "integer", "number":
		return 1
	case "boolean":
		return true
	}
	if choices, _ := schema["enum"].([]any); len(choices) > 0 {
		return choices[0]
	}
	return "An icebath tour"
}

// answer selects the mock response for body based on any response schema, the latest user message, and tool execution state.
func answer(body asked) (thought, text, command string, pace time.Duration) {
	if body.Format.Schema.Schema != nil {
		filled, _ := json.Marshal(fill(body.Format.Schema.Schema))
		return "", string(filled), "", 0
	}
	user, ran := "", false
	for _, message := range body.Messages {
		switch message.Role {
		case "user":
			user, ran = said(message.Content), false
		case "tool":
			ran = true
		}
	}
	runs := slices.ContainsFunc(body.Tools, func(tool offered) bool { return tool.Function.Name == "terminal" })
	for _, each := range talk {
		switch {
		case !strings.Contains(user, each.say):
		case ran:
			return "", each.after, "", 0
		case each.command != "" && runs:
			return "", each.reply, each.command, 0
		default:
			return each.thought, each.reply, "", max(each.pace, 4*time.Millisecond)
		}
	}
	return "", "ok", "", 0
}

func (p provider) chat(w http.ResponseWriter, r *http.Request) {
	var body asked
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	thought, text, command, pace := answer(body)
	p.say("  answered %.40q %s", text, command)
	usage := map[string]any{"prompt_tokens": 1200 + 40*len(body.Messages), "completion_tokens": max(len(text)/4, 8)}
	usage["total_tokens"] = usage["prompt_tokens"].(int) + usage["completion_tokens"].(int)
	var calls []map[string]any
	finish := "stop"
	if command != "" {
		arguments, _ := json.Marshal(map[string]string{"command": command})
		calls = []map[string]any{{"index": 0, "id": "call_tour", "type": "function",
			"function": map[string]any{"name": "terminal", "arguments": string(arguments)}}}
		finish = "tool_calls"
	}
	whole := map[string]any{"id": "chatcmpl-tour", "created": 0, "model": body.Model}
	if !body.Stream {
		message := map[string]any{"role": "assistant", "content": text}
		if thought != "" {
			message["reasoning_content"] = thought
		}
		if calls != nil {
			message["tool_calls"] = calls
		}
		whole["object"], whole["usage"] = "chat.completion", usage
		whole["choices"] = []map[string]any{{"index": 0, "message": message, "finish_reason": finish}}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(whole)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	whole["object"] = "chat.completion.chunk"
	send := func(delta map[string]any, finish any) {
		whole["choices"] = []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}}
		data, _ := json.Marshal(whole)
		fmt.Fprintf(w, "data: %s\n\n", data)
		w.(http.Flusher).Flush()
	}
	pieces := func(field, text string) {
		for len(text) > 0 {
			cut := min(24, len(text))
			for cut < len(text) && text[cut]&0xc0 == 0x80 {
				cut++
			}
			send(map[string]any{field: text[:cut]}, nil)
			text = text[cut:]
			time.Sleep(pace)
		}
	}
	send(map[string]any{"role": "assistant", "content": ""}, nil)
	pieces("reasoning_content", thought)
	pieces("content", text)
	if calls != nil {
		send(map[string]any{"tool_calls": calls}, nil)
	}
	send(map[string]any{}, finish)
	whole["choices"], whole["usage"] = []any{}, usage
	data, _ := json.Marshal(whole)
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
}

// step represents a single UI action in the tour: invoking a command palette entry or pressing a button on a row.
type step struct {
	Command *Command
	Row     string
	Nth     int
	At      int
	Button  string
}

func (s step) String() string {
	switch {
	case s.Command != nil:
		return "command " + s.Command.Title
	case s.Row != "":
		return s.Button + " on " + s.Row
	}
	return s.Button
}

// tour coordinates parallel workers exploring every view and command in the program.
type tour struct {
	t        *testing.T
	out      string
	kept     string
	binary   string
	deadline time.Time
	log      *os.File

	mu      sync.Mutex
	ways    map[string][]string
	led     map[string][2]int
	used    map[string]bool
	lost    map[string]bool
	workers []*worker
	waiting *sync.Cond
	busy    int
	spent   map[string]int
	micro   map[string]time.Duration
	told    time.Time
	titles  map[string]string
	notes   []string
}

// worker executes tour tasks on an isolated Seat and Machine.
type worker struct {
	*tour
	name    string
	seat    *Seat
	machine *Machine
	c       *Controller
	state   string
	serving net.Listener
	home    *View
	clean   bool
	own     []task
	working bool
	shots   int
}

const (
	deepest = 8
	lived   = "lived"
)

func (t *tour) say(format string, args ...any) {
	fmt.Fprintf(t.log, time.Now().Format("15:04:05 ")+format+"\n", args...)
}

func (t *tour) note(format string, args ...any) {
	t.mu.Lock()
	t.notes = append(t.notes, fmt.Sprintf(format, args...))
	t.mu.Unlock()
	t.say("! "+format, args...)
}

func (t *tour) late() bool { return !t.deadline.IsZero() && time.Now().After(t.deadline) }

// slug converts name into a safe filename component.
func slug(name string) string {
	var out strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			out.WriteRune(r)
		case out.Len() > 0 && !strings.HasSuffix(out.String(), "-"):
			out.WriteByte('-')
		}
	}
	if name := strings.Trim(out.String(), "-"); name != "" {
		return name[:min(len(name), 60)]
	}
	return "x"
}

func walked(path []step) string {
	words := make([]string, len(path))
	for i, each := range path {
		words[i] = each.String()
	}
	return strings.Join(words, " → ")
}

// claim records a navigation path to a screenshot and returns its relative path and whether it is newly discovered.
func (t *tour) claim(title string, path []step, parts ...string) (string, bool) {
	slugs := make([]string, len(parts))
	for i, part := range parts {
		slugs[i] = slug(part)
	}
	file := filepath.Join(slugs...)
	t.mu.Lock()
	defer t.mu.Unlock()
	_, seen := t.ways[file]
	t.ways[file] = append(t.ways[file], walked(path))
	if !seen {
		t.titles[file] = title
	}
	return file, !seen
}

func (w *worker) shot(file string) {
	defer w.took("pictures", time.Now())
	if err := w.c.Shot(filepath.Join(w.out, file)); err != nil {
		w.note("failed to write screenshot %s: %v", file, err)
	}
	w.shots++
}

// start resets the machine to w.state (or a fresh state if empty) and launches icebath.
func (w *worker) start(why string) error {
	began := time.Now()
	defer func() {
		w.say("%s started icebath in %s %s", w.name, time.Since(began).Round(100*time.Millisecond), why)
	}()
	w.seat.Stop()
	err := w.machine.Fresh()
	if w.state != "" {
		err = w.machine.Restore(w.state)
	}
	if err != nil {
		return err
	}
	if w.serving != nil {
		w.serving.Close()
	}
	if w.serving, err = w.seat.Run(w.machine, "icebath"); err != nil {
		return err
	}
	go http.Serve(w.serving, provider{func(format string, args ...any) { w.say(w.name+" "+format, args...) }})
	if !w.c.Until(30*time.Second, func(s *Screen) bool { return s.Alt && s.Front() != nil }) {
		return fmt.Errorf("icebath did not open a window; screen:\n%s", w.c.Screen())
	}
	wait(10*time.Second, func() bool { return w.seat.Quiet(600*time.Millisecond, 0) })
	w.home, w.clean = w.c.Front(), true
	return nil
}

// ended reports whether the program exited or left the alternate screen.
func (w *worker) ended() bool {
	return !w.seat.Running() || !w.c.Screen().Alt
}

// differs reports whether two snapshots of a view differ outside any overlaid boxes.
func differs(a, b *View) bool {
	if a == nil || b == nil || a.Box != b.Box {
		return a != b
	}
	var over []Box
	for _, view := range []*View{a, b} {
		for _, box := range view.screen.Boxes() {
			if box.Inside(view.Box) {
				over = append(over, box)
			}
		}
	}
	for y := a.Y + 1; y < a.Y+a.H-1; y++ {
		for x := a.X + 1; x < a.X+a.W-1; x++ {
			if slices.ContainsFunc(over, func(box Box) bool { return x >= box.X && x < box.X+box.W && y >= box.Y && y < box.Y+box.H }) {
				continue
			}
			was, now := a.screen.at(x, y).Content, b.screen.at(x, y).Content
			if was != now && !(volatile(a, was) && volatile(b, now)) {
				return true
			}
		}
	}
	return false
}

// volatile reports whether content is a digit or spinner glyph that changes independently.
func volatile(v *View, content string) bool {
	return content != "" && (unicode.IsDigit([]rune(content)[0]) || slices.Contains(v.screen.c.glyphs.Spinner, content))
}

// alike reports whether two view snapshots represent the same page (at least 60% shared trimmed lines).
func alike(a, b *View) bool {
	if a == nil || b == nil {
		return false
	}
	lines := func(v *View) map[string]bool {
		set := map[string]bool{}
		g := v.screen.c.glyphs
		for _, line := range strings.Split(v.Text(), "\n") {
			for _, part := range strings.Split(line, "│") {
				if part = stripRail(strings.TrimSpace(part), g); part != "" {
					set[part] = true
				}
			}
		}
		return set
	}
	was, now := lines(a), lines(b)
	shared := 0
	for line := range was {
		if now[line] {
			shared++
		}
	}
	return 5*shared >= 3*max(len(was), len(now))
}

// stripRail strips trailing scrollbar glyphs so thumb movement does not trigger false diffs.
func stripRail(part string, g theme.Glyphs) string {
	for _, glyph := range []string{g.Track, g.Heavy, g.Tick, g.HeavyTick, g.Hit, g.Up, g.Down, g.Chords["pgup"], g.Chords["pgdown"]} {
		if glyph == "" {
			continue
		}
		if part == glyph {
			return ""
		}
		if before, ok := strings.CutSuffix(part, " "+glyph); ok {
			return strings.TrimRight(before, " ")
		}
	}
	return part
}

// task represents a pending UI exploration item for a command or view row.
type task struct {
	entry  *Command
	path   []step
	names  []string
	above  []string
	id     string
	file   string
	origin *View
	rows   []Row
	row    int
}

// push adds tasks to the front of the worker's LIFO queue in order.
func (w *worker) push(tasks ...task) {
	w.mu.Lock()
	defer w.mu.Unlock()
	slices.Reverse(tasks)
	w.own = append(w.own, tasks...)
	w.waiting.Broadcast()
}

// next pops the next task from this worker or steals the oldest task from the busiest peer, returning false when all work is done.
func (w *worker) next() (task, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.working {
		w.working = false
		w.busy--
		w.waiting.Broadcast()
	}
	for !w.late() {
		if time.Since(w.told) > 30*time.Second {
			left := 0
			for _, other := range w.workers {
				left += len(other.own)
			}
			w.told = time.Now()
			w.say("%d pictures, %d tasks waiting, %d workers busy, seconds spent %v", len(w.ways), left, w.busy, w.spent)
		}
		if n := len(w.own); n > 0 {
			next := w.own[n-1]
			w.own = w.own[:n-1]
			w.working = true
			w.busy++
			return next, true
		}
		most := w
		for _, other := range w.workers {
			if len(other.own) > len(most.own) {
				most = other
			}
		}
		if len(most.own) > 0 {
			w.own, most.own = append(w.own, most.own[0]), most.own[1:]
			continue
		}
		if w.busy == 0 {
			break
		}
		w.waiting.Wait()
	}
	w.waiting.Broadcast()
	return task{}, false
}

// learn tracks whether activating label opened a new view, both globally and per screen.
func (t *tour) learn(file, label string, opened bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, key := range []string{label, file + "\n" + label} {
		count := t.led[key]
		if opened {
			count[0]++
		} else {
			count[1]++
		}
		t.led[key] = count
	}
}

// settled reports whether a button label consistently opens no new view (3 times globally or 2 times in this view).
func (t *tour) settled(file, label string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	everywhere, here := t.led[label], t.led[file+"\n"+label]
	return everywhere[0] == 0 && everywhere[1] >= 3 || here[0] == 0 && here[1] >= 2
}

// firstUse reports whether label has not yet been tested in file.
func (t *tour) firstUse(file, label string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	key := file + "\n" + label
	used := t.used[key]
	t.used[key] = true
	return !used
}

// result captures a screenshot after an action that stayed on the current view.
func (w *worker) result(title string, path []step, names []string) {
	if file, first := w.claim(title, path, names...); first {
		w.shot(file)
	}
}

// highlight navigates to the row targeted by s, matching by name/occurrence or falling back to index.
func (w *worker) highlight(s step) bool {
	name, nth := s.Row, s.Nth
	if row, ok := w.c.Front().Selected(); ok && row.Name == name && nth == 0 {
		return true
	}
	seen := 0
	rows := w.c.Rows(nil, func(row Row) bool {
		if row.Name == name {
			seen++
		}
		return seen > nth
	})
	if seen > nth && len(rows) > 0 {
		return true
	}
	passed := 0
	rows = w.c.Rows(nil, func(Row) bool {
		passed++
		return passed > s.At
	})
	return len(rows) == s.At+1
}

// do executes a single navigation step.
func (w *worker) do(s step) bool {
	if s.Command != nil {
		return w.c.Command(s.Command.Title, s.Command.Detail)
	}
	if s.Row != "" && !w.highlight(s) {
		return false
	}
	return w.c.Do(s.Button)
}

// backOut dismisses the front view and reports whether the screen changed.
func (w *worker) backOut(front *View) bool {
	if out, ok := front.Out(); ok {
		w.c.Push(out)
	} else if !w.c.Close() {
		w.c.Press(w.c.back())
	}
	return differs(front, w.c.Front())
}

// at ensures the front view matches t, walking from an ancestor view if possible or restarting icebath and replaying t.path.
func (w *worker) at(t task) bool {
	defer w.took("getting to views", time.Now())
	there := func() bool {
		front := w.c.Front()
		return !w.ended() && front.ID() == t.id && (t.origin.ID() != t.id || !alike(t.origin, front))
	}
	walk := func(path []step) bool {
		for _, each := range path {
			before := w.c.Look()
			if !w.do(each) {
				return false
			}
			w.c.After(before)
		}
		return there()
	}
	w.mu.Lock()
	lost := w.lost[walked(t.path)]
	w.mu.Unlock()
	if lost {
		return false
	}
	for range 2 * deepest {
		if !w.clean || w.ended() {
			break
		}
		if there() {
			return true
		}
		front := w.c.Front()
		if from := lastIndex(t.above, front.ID()); from >= 0 && front.ID() != t.id {
			if walk(t.path[from:]) {
				return true
			}
			break
		}
		if front == nil || !w.backOut(front) {
			break
		}
	}
	why := fmt.Sprintf("to reach %q: untouched %v, ended %v, at %q", t.id, w.clean, w.ended(), w.c.Front().ID())
	for range 2 {
		if err := w.start(why); err != nil {
			w.note("%s: %v", w.name, err)
			return false
		}
		if walk(t.path) {
			return true
		}
	}
	w.mu.Lock()
	w.lost[walked(t.path)] = true
	w.mu.Unlock()
	w.note("%s did not lead back to %q: %s", walked(t.path), t.id, w.c.Describe())
	w.shot(filepath.Join("lost", slug(walked(t.path))))
	w.clean = false
	return false
}

// leave backs out of nested views until was is focused and unchanged.
func (w *worker) leave(was *View) bool {
	defer w.took("backing out", time.Now())
	for range deepest {
		now := w.c.Front()
		if w.ended() || now == nil {
			return false
		}
		if now.ID() == was.ID() && now.Box == was.Box && !differs(was, now) {
			return true
		}
		w.backOut(now)
	}
	return false
}

// explore screenshots the focused view and queues tasks for its rows (skipping unselected radio choices until selection opens a subview).
func (w *worker) explore(path []step, names []string, above []string, origin *View) {
	view := w.c.Front()
	if view == nil {
		return
	}
	file, first := w.claim(strings.Join(names[1:], " › "), path, names...)
	if !first {
		return
	}
	w.shot(file)
	if len(above) >= deepest || w.late() {
		return
	}
	pages := 1
	defer w.took("reading rows", time.Now())
	rows := w.c.Rows(func() {
		pages++
		w.shot(fmt.Sprintf("%s--page-%d", file, pages))
	}, nil)
	whole := task{path: path, names: names, above: above, id: view.ID(), file: file, origin: origin, rows: rows}
	if len(rows) == 0 {
		w.push(whole)
		return
	}
	var tasks []task
	for i, row := range rows {
		if choice, chosen := w.c.Choice(row); !choice || chosen {
			each := whole
			each.row = i
			tasks = append(tasks, each)
		}
	}
	w.push(tasks...)
}

// work exercises all eligible buttons on t's row and recursively explores any views they open.
func (w *worker) work(t task) {
	if t.entry != nil {
		w.visit(*t.entry)
		return
	}
	pressed := map[string]bool{}
	chose := false
	for !w.late() && w.worth(t, pressed) {
		if !w.at(t) || len(t.rows) > 0 && !w.c.Select(t.rows, t.row) {
			break
		}
		before := w.c.Front()
		var button *Button
		out, leaves := before.Out()
		for at, each := range before.Buttons {
			if leaves && each == out || pressed[each.Label] || w.settled(t.file, each.Label) || at > 0 && !w.firstUse(t.file, each.Label) {
				continue
			}
			button = &each
			break
		}
		if button == nil {
			break
		}
		pressed[button.Label] = true
		move := step{Button: button.Label}
		if len(t.rows) > 0 {
			move.Row, move.At = t.rows[t.row].Name, t.row
			for _, row := range t.rows[:t.row] {
				if row.Name == move.Row {
					move.Nth++
				}
			}
		}
		next := append(slices.Clone(t.path), move)
		result := append(slices.Clone(t.names), move.String())
		above := append(slices.Clone(t.above), t.id)
		w.c.Push(*button)
		after := w.c.After(before.screen)
		if after.ID() == t.id && differs(before, after) && !alike(before, after) {
			// Wait for async page updates or spinners to finish before evaluating the transition.
			if after.Working() {
				wait(15*time.Second, func() bool {
					now := w.c.Screen().Front()
					return w.ended() || now == nil || now.ID() != t.id || !now.Working() || alike(before, now)
				})
			} else {
				time.Sleep(400 * time.Millisecond)
			}
			after = w.c.Front()
		}
		same := after != nil && after.ID() == t.id && after.Box == before.Box
		opened := false
		switch {
		case w.ended() || after == nil:
			w.result(move.String(), next, append(result, "ended"))
			w.clean = false
		case same && !differs(before, after):
		case same && alike(before, after):
			w.result(move.String(), next, result)
			w.clean = w.undo(before, after, *button)
		case same && t.origin.ID() == t.id && alike(t.origin, after), slices.Contains(t.above, after.ID()):
			w.result(move.String(), next, result)
			w.clean = after.ID() != t.origin.ID() || !differs(t.origin, after)
		case same:
			opened = true
			w.explore(next, result, above, before)
			w.clean = w.clean && w.leave(before)
		default:
			opened = true
			w.explore(next, append([]string{t.names[0]}, after.Trail...), above, before)
			w.clean = w.clean && w.leave(before)
		}
		w.learn(t.file, button.Label, opened)
		chose = chose || opened && button.Label == before.Buttons[0].Label
	}
	if len(t.rows) == 0 || !chose {
		return
	}
	if _, chosen := w.c.Choice(t.rows[t.row]); chosen {
		var others []task
		for i, row := range t.rows {
			if choice, chosen := w.c.Choice(row); choice && !chosen {
				each := t
				each.row = i
				others = append(others, each)
			}
		}
		w.push(others...)
	}
}

// visit runs a command palette entry from the home view and explores the resulting view.
func (w *worker) visit(entry Command) {
	path := []step{{Command: &entry}}
	for w.clean && !w.ended() && differs(w.home, w.c.Front()) && w.backOut(w.c.Front()) {
	}
	if !w.clean || w.ended() || differs(w.home, w.c.Front()) {
		if err := w.start(fmt.Sprintf("for the command %s: untouched %v, ended %v, at %q", entry.Title, w.clean, w.ended(), w.c.Front().ID())); err != nil {
			w.note("%s: %v", w.name, err)
			return
		}
	}
	home, before := w.home, w.c.Look()
	if !w.c.Command(entry.Title, entry.Detail) {
		w.note("command palette failed to run %q: %s", entry.Title, w.c.Describe())
		w.shot(filepath.Join("lost", slug(walked(path))))
		w.clean = false
		return
	}
	after := w.c.After(before)
	names := []string{"commands", entry.Group, entry.Title}
	switch {
	case w.ended() || after == nil:
		w.result(entry.Title, path, append(names, "ended"))
		w.clean = false
	case after.ID() == home.ID() && after.Box == home.Box:
		w.result(entry.Title, path, names)
		w.clean = !differs(home, after) && w.c.Look().String() == home.screen.String()
	default:
		w.explore(path, append([]string{"views"}, after.Trail...), []string{home.ID()}, home)
	}
}

// need aborts the tour if ok is false, saving diagnostics and the current screen.
func (w *worker) need(ok bool, what string) {
	if !ok {
		w.shot("journey/failed")
		os.MkdirAll(filepath.Join(w.out, "journey", "failed-home"), 0o755)
		copyTree(filepath.Join(w.machine.dir, "home"), filepath.Join(w.out, "journey", "failed-home"))
		exec.Command("cp", filepath.Join(w.seat.dir, "trace.log"), filepath.Join(w.seat.dir, "program.log"), filepath.Join(w.out, "journey")).Run()
		w.t.Fatalf("%s: %s\n%s", what, w.c.Describe(), w.c.Screen())
	}
}

// toWindow backs out of any open dialogs until the main session window is focused.
func (w *worker) toWindow() {
	w.need(wait(30*time.Second, func() bool {
		view := w.c.Look().Front()
		if view != nil && !view.Dialog() {
			return true
		}
		w.c.Back()
		return false
	}), "did not return to main window")
}

// slash runs a slash command from the main session composer.
func (w *worker) slash(cmd string) {
	w.toWindow()
	// A trailing space closes slash-name completion so Enter sends immediately.
	if !strings.Contains(cmd, " ") {
		cmd += " "
	}
	w.c.Type(cmd)
	w.c.Act("composer.send")
}

// connectProvider adds the local mock OpenAI-compatible server as a provider without assuming a fixed first-run layout.
func (w *worker) connectProvider(shot func(string)) {
	c := w.c
	isCustom := func(row Row) bool { return strings.Contains(strings.ToLower(row.Name), "custom") }
	pickCustom := func() bool {
		before := c.Look()
		if !c.ChooseWhere(isCustom) {
			return false
		}
		c.After(before)
		return true
	}

	// Prefer the first-run dialog's primary action if one is shown; otherwise fall back to /providers.
	picked := false
	if view := c.WaitReady(15 * time.Second); view != nil && view.Dialog() {
		if button, ok := view.Primary(); ok {
			before := c.Look()
			c.Push(button)
			c.After(before)
			if view := c.WaitReady(15 * time.Second); view != nil {
				if _, hasRow := view.Selected(); hasRow {
					shot("provider kinds")
					picked = pickCustom()
				}
			}
		}
	}
	if !picked {
		w.slash("/providers")
		w.need(c.Until(30*time.Second, func(s *Screen) bool { view := s.Front(); return view != nil && view.Dialog() && !view.Working() }), "providers screen did not open")
		if !pickCustom() {
			before := c.Look()
			if button, ok := c.Front().ButtonWhere(func(b Button) bool { return strings.Contains(strings.ToLower(b.Label), "add") }); ok {
				c.Push(button)
			} else {
				w.need(c.ChooseWhere(func(row Row) bool { return strings.Contains(strings.ToLower(row.Name), "add") }), "providers screen missing add action")
			}
			c.After(before)
			c.WaitReady(15 * time.Second)
			shot("provider kinds")
			w.need(wait(30*time.Second, pickCustom), "provider kinds list missing custom endpoint")
		}
	}

	form := c.WaitReady(15 * time.Second)
	w.need(form != nil, "provider address form did not open")
	c.Type("http://" + providerAddress + "/v1")
	shot("provider address")
	submit, ok := c.Front().Primary()
	w.need(ok, "provider address form missing submit button")
	c.Push(submit)
	w.need(c.Until(30*time.Second, func(s *Screen) bool {
		now := s.Front()
		return now != nil && !now.Working() && (!now.Dialog() || now.ID() != form.ID() || !alike(form, now))
	}), "provider was not added")
	c.WaitReady(15 * time.Second)
	shot("provider added")
}

// selectModel selects models[0], using an already-open model picker when offered or opening /model otherwise.
func (w *worker) selectModel(shot func(string)) {
	c := w.c
	showsModel := func(s *Screen) bool { return s.Has(models[0]) }
	if !c.Until(5*time.Second, showsModel) {
		w.slash("/model")
		w.need(c.Until(30*time.Second, showsModel), "model picker did not list "+models[0])
		c.WaitReady(15 * time.Second)
		shot("choose a model")
	}
	before := c.Look()
	w.need(wait(30*time.Second, func() bool {
		return c.ChooseWhere(func(row Row) bool {
			return strings.EqualFold(row.Name, models[0]) || strings.Contains(row.Text, models[0])
		})
	}), "model list missing "+models[0])
	c.After(before)
	c.WaitReady(15 * time.Second)
	shot("model chosen")
	w.toWindow()
	shot("window")
}

// approve waits for an approval prompt, screenshots it, and approves it once (retrying across any arm delay).
func (w *worker) approve(shot func(string), command string) {
	c := w.c
	prompted := func(s *Screen) bool {
		view := s.Front()
		return view != nil && view.Dialog() && len(view.Buttons) > 1
	}
	w.need(c.Until(60*time.Second, prompted), "agent did not prompt for approval before "+command)
	shot("approval")
	w.need(wait(15*time.Second, func() bool {
		view := c.Screen().Front()
		if view == nil || !view.Dialog() {
			return true
		}
		button, ok := view.ButtonWhere(func(b Button) bool {
			label := strings.ToLower(b.Label)
			return strings.Contains(label, "allow") && strings.Contains(label, "once")
		})
		if !ok {
			button, ok = view.ButtonWhere(func(b Button) bool {
				label := strings.ToLower(b.Label)
				return strings.Contains(label, "allow") || strings.Contains(label, "approve")
			})
		}
		if ok {
			c.Push(button)
		} else {
			c.Press("y")
		}
		time.Sleep(250 * time.Millisecond)
		now := c.Screen().Front()
		return now == nil || !now.Dialog()
	}), "approval dialog did not accept approval for "+command)
}

// journey runs a generic first-run walkthrough: launch fresh, connect the mock provider, pick a model,
// exercise chat features, mark setup finished, quit cleanly, and snapshot the state for the command tour.
func (w *worker) journey() {
	c := w.c
	taken := 0
	shot := func(name string) {
		taken++
		file := fmt.Sprintf("journey/%02d-%s", taken, slug(name))
		w.claim(name, nil, "journey", fmt.Sprintf("%02d-%s", taken, name))
		w.shot(file)
	}
	shows := func(text string) func(*Screen) bool { return func(s *Screen) bool { return s.Has(text) } }

	if err := w.start("for the first time"); err != nil {
		w.t.Fatal(err)
	}
	c.WaitReady(15 * time.Second)
	shot("first start")

	w.connectProvider(shot)
	w.selectModel(shot)

	for _, each := range talk {
		c.Type(each.say)
		shot("typed " + each.say)
		c.Act("composer.send")
		if each.midstream != "" {
			w.need(c.Until(60*time.Second, shows(each.midstream)), "streaming reply did not start")
			shot("streaming reply")
		}
		if each.approve {
			w.approve(shot, each.command)
		}
		done := last(each.reply)
		if each.after != "" {
			done = each.after
		}
		w.need(c.Until(90*time.Second, shows(done)), "model reply to "+strconv.Quote(each.say)+" did not appear")
		shot(each.say)
	}

	// Mark first-run setup finished so subsequent tour workers open directly onto the chat window.
	w.slash("/setup finish")
	c.Settle(3 * time.Second)

	c.Act(keys.QuitID)
	w.need(wait(30*time.Second, func() bool { return !w.seat.Running() }), "icebath did not quit")
	shot("after quit")
	if err := w.machine.Keep(lived); err != nil {
		w.t.Fatal(err)
	}
}

// TestTour runs the onboarding flow on a clean environment and explores every command, row, and button, saving screenshots under shots/.
func TestTour(t *testing.T) {
	only := os.Getenv("ICEBATH_E2E")
	if only == "" {
		t.Skip("Set ICEBATH_E2E=1 to run the full tour, ICEBATH_E2E=journey for the walkthrough only, or a regex to filter commands.")
	}
	journeyOnly := only == "journey"
	if only == "1" || journeyOnly {
		only = ""
	}
	wanted, err := regexp.Compile(only)
	if err != nil {
		t.Fatalf("invalid ICEBATH_E2E regex: %v", err)
	}
	if missing := Tools(); len(missing) > 0 {
		t.Fatalf("missing required tools for TestTour: %s", strings.Join(missing, ", "))
	}
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(here)
	build := exec.Command("make", "build")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("make build failed: %v\n%s", err, out)
	}
	out := filepath.Join(here, "shots")
	old, _ := os.ReadDir(out)
	for _, each := range old {
		os.RemoveAll(filepath.Join(out, each.Name()))
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(cache, "icebath", "e2e")
	stale, _ := os.ReadDir(runs)
	for _, each := range stale {
		if pid, err := strconv.Atoi(each.Name()); err == nil && syscall.Kill(pid, 0) != nil {
			scrub(filepath.Join(runs, each.Name()))
		}
	}
	work := filepath.Join(runs, strconv.Itoa(os.Getpid()))
	defer scrub(work)
	log, err := os.Create(filepath.Join(out, "tour.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	all := &tour{t: t, out: out, kept: filepath.Join(work, "kept"), binary: filepath.Join(root, "dist", "icebath"), log: log,
		ways: map[string][]string{}, titles: map[string]string{}, led: map[string][2]int{}, used: map[string]bool{}, lost: map[string]bool{}, spent: map[string]int{}, micro: map[string]time.Duration{}}
	all.waiting = sync.NewCond(&all.mu)
	if deadline, ok := t.Deadline(); ok {
		all.deadline = deadline.Add(-time.Minute)
	}

	seatCount := max(1, min(12, runtime.NumCPU()/2))
	if journeyOnly {
		seatCount = 1
	}
	workers := make([]*worker, seatCount)
	var opening sync.WaitGroup
	failed := make([]error, len(workers))
	for i := range workers {
		opening.Go(func() {
			name := fmt.Sprintf("seat-%d", i+1)
			seat, err := OpenSeat(filepath.Join(work, name), 1920, 1080)
			if err != nil {
				failed[i] = err
				return
			}
			workers[i] = &worker{tour: all, name: name, seat: seat, c: NewController(seat),
				machine: NewMachine(filepath.Join(work, name, "computer"), all.kept, all.binary)}
		})
	}
	opening.Wait()
	defer func() {
		for _, each := range workers {
			if each != nil {
				each.seat.Close()
			}
		}
	}()
	for _, err := range failed {
		if err != nil {
			t.Fatal(err)
		}
	}
	first := workers[0]
	all.workers = workers
	all.say("%d seats of %dx%d cells", len(workers), first.seat.Cols, first.seat.Rows)

	first.journey()
	if !journeyOnly {
		all.walkCommands(first, wanted)
	}
	all.writeIndex()
	for _, each := range all.notes {
		t.Error(each)
	}
}

// walkCommands restores the lived snapshot across workers, reads the command palette, and explores matching commands.
func (all *tour) walkCommands(first *worker, wanted *regexp.Regexp) {
	for _, each := range all.workers {
		each.state = lived
	}
	if err := first.start("to list its commands"); err != nil {
		all.t.Fatal(err)
	}
	listed := first.c.Commands()
	// Skip duplicate recent-command entries shown at the top of the palette.
	repeats := func(entry Command) bool {
		return slices.ContainsFunc(listed, func(other Command) bool { return other.Title == entry.Title && other.Group != entry.Group })
	}
	recent := len(listed) > 0 && !slices.ContainsFunc(listed, func(entry Command) bool { return entry.Group == listed[0].Group && !repeats(entry) })
	var entries []Command
	for i, entry := range listed {
		again := slices.ContainsFunc(listed[i+1:], func(later Command) bool { return later.Title == entry.Title && later.Detail == entry.Detail })
		if !again && !(recent && entry.Group == listed[0].Group) && wanted.MatchString(entry.Group+" › "+entry.Title) {
			entries = append(entries, entry)
		}
	}
	if len(entries) == 0 {
		all.t.Fatalf("command palette did not open: %s\n%s", first.c.Describe(), first.c.Screen())
	}
	all.say("%d commands", len(entries))
	for i, entry := range entries {
		all.say("  %s › %s (%s) %s", entry.Group, entry.Title, entry.Detail, entry.Key)
		all.workers[i%len(all.workers)].push(task{entry: &entry})
	}
	var walking sync.WaitGroup
	for _, each := range all.workers {
		walking.Go(func() {
			for {
				next, ok := each.next()
				if !ok {
					return
				}
				each.work(next)
			}
		})
	}
	walking.Wait()
	left := 0
	for _, each := range all.workers {
		left += len(each.own)
	}
	if left > 0 {
		all.note("tour timed out with %d tasks remaining; increase -timeout", left)
	}
}

// writeIndex writes index.md listing every captured screenshot and the navigation paths that reached it.
func (all *tour) writeIndex() {
	files := slices.Sorted(maps.Keys(all.ways))
	var index strings.Builder
	fmt.Fprintf(&index, "# icebath tour\n\n%d pictures, taken %s.\n\n", len(files), time.Now().Format("2006-01-02 15:04"))
	for _, file := range files {
		ways := slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(all.ways[file]))), func(way string) bool { return way == "" })
		fmt.Fprintf(&index, "- [%s](%s.png)", all.titles[file], file)
		if len(ways) > 0 {
			fmt.Fprintf(&index, ": %s", strings.Join(ways, ". Or "))
		}
		index.WriteString("\n")
	}
	if err := os.WriteFile(filepath.Join(all.out, "index.md"), []byte(index.String()), 0o644); err != nil {
		all.t.Fatal(err)
	}
}

func lastIndex(list []string, item string) int {
	for i := len(list) - 1; i >= 0; i-- {
		if list[i] == item {
			return i
		}
	}
	return -1
}

// took accumulates elapsed duration under category kind for summary logging.
func (t *tour) took(kind string, since time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.micro[kind] += time.Since(since)
	t.spent[kind] = int(t.micro[kind].Seconds())
}

// undo reverts an in-view state change by toggling the button again if buttons are unchanged, or backing out of the prompt.
func (w *worker) undo(before, after *View, button Button) bool {
	keys := func(view *View) (shown []string) {
		for _, each := range view.Buttons {
			shown = append(shown, each.Key)
		}
		return shown
	}
	if !slices.Equal(keys(before), keys(after)) {
		return w.leave(before)
	}
	w.c.Push(button)
	return !differs(before, w.c.After(after.screen))
}

// worth reports whether t's row still has any untried or unsettled buttons.
func (w *worker) worth(t task, pressed map[string]bool) bool {
	if len(t.rows) == 0 {
		return true
	}
	for at, label := range t.rows[t.row].Offers {
		w.mu.Lock()
		used := w.used[t.file+"\n"+label]
		w.mu.Unlock()
		if !pressed[label] && !w.settled(t.file, label) && (at == 0 || !used) {
			return true
		}
	}
	return false
}
