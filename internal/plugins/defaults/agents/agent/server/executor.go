package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Calls of one batch running at once
	maxWorkers = 8
	// How long a call stopped by the user gets to finish before it is given up
	abandonGrace = 3 * time.Second
	// Fewest seconds between two progress reports of one call shown, the first and the last always shown
	progressGap = 500 * time.Millisecond
)

// Why calls were cut short when the user stopped the reply, as the model is told
const stopWording = "Explicit stop requested"

// One call of a reply as the agent runs it: the tool it names in the turn's tools, its arguments and the paths it holds while it runs
type pending struct {
	call *sessionsv1.ToolCall
	def  tools.Def
	// The tool is one the turn offers
	known bool
	args  map[string]any
	// Why its arguments could not be read, empty when they could
	invalid string
	// What a tool_call runs, each tool it names with its arguments or why that one does not run, and why it runs nothing at all. None for
	// any other call
	bridged []tools.Bridged
	refusal string
}

// What came of one call: the result the model reads, what the user is shown in its place, the images it hands over, whether it failed
type ran struct {
	text    string
	display string
	media   []*sessionsv1.Media
	failed  bool
	// Folder the call moved the session to, as the tool set the folder of its environment. Empty when it stayed
	cwd string
	// Given up after a stop or a timeout, the result the agent's own, though the call may have moved the session all the same
	abandoned bool
	// What the result says of the call's side effect for the store: unknown when the call timed out after it started, so its effect may
	// have happened, and none when the call never ran, blocked by a guard or skipped before it started. Empty otherwise
	effect string
	// What registrants of the tools add after the result, such as the instruction files of a folder the call first reached, kept apart so
	// no saving aside of a long result cuts it off
	added string
	// Tool the result is of when the call ran another under its own id, as a tool_call of one tool does. The call's own when empty
	tool string
	// What the scanner of injected instructions found in the result, kept on the message beside it
	injections []*sessionsv1.Injection
}

// Runs the tool calls of one reply: in turn, or several at once where they may, each under the time limit, the user's stop cutting the
// batch short, every result folded through the guardrails and stored in the order of the calls
type executor struct {
	a     *Agent
	r     *run
	env   *tools.Env
	tools map[string]tools.Def
	guard *guardrails
	// Stores one result as the session's next message
	commit func(message *sessionsv1.Message) error
	// Notes the turn adds to the last result of the batch, such as how much of its budget is spent
	tail func() string
	// Longest a batch of calls together, and one call alone, may take. Zero for no limit
	batch, single time.Duration
	// Characters the results of the reply stored so far take in the session, against the budget of all of them
	spent int
	// A result of the batch held a million characters of text or more, whose memory goes back to the system once the batch is done
	large bool
}

// toolLimits returns the batch and single call limits.
func toolLimits(settings *config.Config) (batch, single time.Duration) {
	return settings.GetDuration(agentconfig.ToolBatchTimeout), settings.GetDuration(agentconfig.ToolCallTimeout)
}

// Runs every call of the reply, storing a result for each. Once a call moved the session, such as into a project, the calls after it are
// planned again, so the paths they hold are read in the folder it moved to
func (x *executor) run(ctx context.Context, calls []*sessionsv1.ToolCall) error {
	batch := make([]*pending, len(calls))
	for i, call := range calls {
		def, known := x.tools[call.GetName()]
		p := &pending{call: call, def: def, known: known}
		if err := json.Unmarshal([]byte(cmp.Or(call.GetArguments(), "{}")), &p.args); err != nil {
			p.invalid = err.Error()
		}
		// A tool_call runs the tools it names, each checked against its schema before it runs, as they are called
		if known && p.invalid == "" && call.GetName() == tools.CallTool {
			p.bridged, p.refusal = x.a.tools.Bridged(x.env, call.GetArguments())
		}
		batch[i] = p
	}
	segments := x.plan(batch)
	for i := 0; i < len(segments); i++ {
		segment, last := segments[i], i == len(segments)-1
		cwd := x.env.Cwd
		var err error
		if segment.parallel {
			err = x.together(ctx, segment.calls, last)
		} else {
			err = x.inTurn(ctx, segment.calls, last)
		}
		if err != nil {
			return err
		}
		if x.env.Cwd != cwd && !last {
			var rest []*pending
			for _, later := range segments[i+1:] {
				rest = append(rest, later.calls...)
			}
			segments = append(segments[:i+1], x.plan(rest)...)
		}
	}
	if x.large && x.a.contexts != nil {
		x.large = false
		x.a.contexts.Trim(x.env.Config, contexts.Trimming{Reason: contexts.TrimLarge})
	}
	return nil
}

// Run of calls of a batch: several at once, or one after another
type segment struct {
	parallel bool
	calls    []*pending
}

type reserved struct {
	path   string
	writes bool
}

// Splits the batch into runs that keep the order of its calls: calls that may run alongside others gathered together until one touches a
// path another of them writes, every other call running on its own
func (x *executor) plan(batch []*pending) []segment {
	var segments []segment
	var current []*pending
	var held []reserved
	alone := func(calls ...*pending) {
		if n := len(segments); n > 0 && !segments[n-1].parallel {
			segments[n-1].calls = append(segments[n-1].calls, calls...)
			return
		}
		segments = append(segments, segment{calls: calls})
	}
	flush := func() {
		switch {
		case len(current) >= 2:
			segments = append(segments, segment{parallel: true, calls: current})
		case len(current) == 1:
			alone(current...)
		}
		current, held = nil, nil
	}
	for _, p := range batch {
		paths, writes, ok := x.admit(p)
		if !ok {
			flush()
			alone(p)
			continue
		}
		for _, path := range paths {
			if clash := func() bool {
				for _, h := range held {
					if (writes || h.writes) && overlap(path, h.path) {
						return true
					}
				}
				return false
			}(); clash {
				flush()
				break
			}
		}
		for _, path := range paths {
			held = append(held, reserved{path: path, writes: writes})
		}
		current = append(current, p)
	}
	flush()
	return segments
}

// Whether the call may run alongside others, and the paths it holds while it does
func (x *executor) admit(p *pending) ([]string, bool, bool) {
	if one, ok := peeled(p); ok {
		return x.admit(one)
	}
	def := p.def
	if !p.known || p.invalid != "" || p.args == nil || def.Timeout < 0 || x.batch > 0 && def.Timeout > x.batch {
		return nil, false, false
	}
	if def.Paths != nil {
		raw, writes := def.Paths(x.env, p.args)
		var paths []string
		for _, path := range raw {
			if strings.TrimSpace(path) != "" {
				paths = append(paths, canonicalPath(path, x.env.Cwd))
			}
		}
		return paths, writes, len(paths) > 0
	}
	return nil, false, def.Parallel
}

// Path made absolute against the session's folder, ~ expanded and links resolved where they exist. A relative one of a session with no
// folder stays relative, as no other folder is the session's
func canonicalPath(path, cwd string) string {
	if path = fsx.ExpandHome(path); !filepath.IsAbs(path) && cwd != "" {
		path = filepath.Join(cwd, path)
	}
	if !filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	// The part that exists resolved, the rest joined on, so a file about to be made is held where it will be
	return fsx.Resolved(path)
}

// Whether two paths may be the same file or one holds the other
func overlap(a, b string) bool {
	return a == b || fsx.Within(a, b) || fsx.Within(b, a)
}

// Runs the calls one after another, each under the single call limit. Once the user stops the reply, the calls not started are skipped
func (x *executor) inTurn(ctx context.Context, calls []*pending, last bool) error {
	for i, p := range calls {
		final := last && i == len(calls)-1
		if ctx.Err() != nil {
			x.a.tell(x.r, fmt.Sprintf("The reply was stopped, so %s did not run.", strs.Count(len(calls)-i, "tool call")))
			for j, rest := range calls[i:] {
				// Calls cut off before any ran were cancelled. Those after one that ran were never started
				text := fmt.Sprintf("[Tool execution cancelled: %s was skipped. %s]", toolName(rest), stopWording)
				if i > 0 {
					text = fmt.Sprintf("[Tool execution skipped: %s was not started. %s]", toolName(rest), stopWording)
				}
				if err := x.store(rest, ran{text: text, failed: true, effect: "none"}, last && i+j == len(calls)-1); err != nil {
					return err
				}
			}
			return nil
		}
		result := x.alone(ctx, p)
		x.moved(result)
		x.fit([]*pending{p}, []*ran{&result})
		if err := x.store(p, result, final); err != nil {
			return err
		}
	}
	return nil
}

// Has the calls after one that moved the session, such as into a project, work in the folder it moved to for the rest of the turn. It runs
// on the turn's goroutine, where every call's environment is copied, so no call reads the folder while it changes. A call given up after a
// stop or a timeout says nothing of where it left the session, so the folder the session's record holds then is taken, as the call may
// have moved it before it was given up
func (x *executor) moved(result ran) {
	switch {
	case result.cwd != "":
		x.env.Cwd = result.cwd
	case result.abandoned:
		if folder, _ := x.a.located(x.r); folder != "" {
			x.env.Cwd = folder
		}
	}
}

// Runs one call on its own under its deadline, the time spent waiting on the user left out of it. A call the user stops is given a
// little while to end, then given up, a result of the agent's put in place of its own
func (x *executor) alone(ctx context.Context, p *pending) ran {
	limit := x.limit(p, x.single)
	callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	waits := &waiting{}
	done := make(chan ran, 1)
	// The call's environment is copied here, on the turn's goroutine, the only one that changes the turn's
	env := *x.env
	go func() { done <- x.dispatch(callCtx, p, env, waits) }()
	stopped := ctx.Done()
	started := time.Now()
	for {
		var expire <-chan time.Time
		if limit > 0 {
			expire = time.After(max(time.Until(started.Add(limit+waits.total())), 0))
		}
		select {
		case result := <-done:
			return result
		case <-stopped:
			cancel()
			select {
			case result := <-done:
				return result
			case <-time.After(abandonGrace):
				return ran{text: fmt.Sprintf("[Tool execution cancelled: %s was abandoned (%s)]", toolName(p), "explicit stop requested"), failed: true,
					abandoned: true}
			}
		case <-expire:
			if waits.busy() {
				// The call waits on the user, which counts for nothing: the deadline moves on by what they took once they answer
				time.Sleep(time.Second)
				continue
			}
			cancel()
			return ran{text: fmt.Sprintf("Error executing tool '%s': timed out after %.1fs", toolName(p), limit.Seconds()), failed: true,
				abandoned: true, effect: "unknown"}
		}
	}
}

// Runs the calls at once, at most maxWorkers of them or fewer as a tool of the batch asks, starting in their order. Their results are
// stored in that order once every one finished, the batch limit ran out or the user stopped the reply
func (x *executor) together(ctx context.Context, calls []*pending, last bool) error {
	results := make([]*ran, len(calls))
	var mu sync.Mutex
	callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	waits := &waiting{}
	// Each call's environment is a copy of the turn's taken here, on the turn's goroutine, the only one that changes the turn's
	env := *x.env
	var wg sync.WaitGroup
	slots := make(chan struct{}, x.workers(calls))
	launched := make(chan struct{})
	go func() {
		defer close(launched)
		for i, p := range calls {
			select {
			case slots <- struct{}{}:
			case <-callCtx.Done():
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-slots }()
				result := x.dispatch(callCtx, p, env, waits)
				mu.Lock()
				results[i] = &result
				mu.Unlock()
			}()
		}
	}()
	finished := make(chan struct{})
	go func() {
		<-launched
		wg.Wait()
		close(finished)
	}()
	limit := x.batch
	started := time.Now()
	timedOut, stopped := false, false
	for waiting := true; waiting; {
		var expire <-chan time.Time
		if limit > 0 {
			expire = time.After(max(time.Until(started.Add(limit+waits.total())), 0))
		}
		select {
		case <-finished:
			waiting = false
		case <-ctx.Done():
			stopped = true
			cancel()
			select {
			case <-finished:
			case <-time.After(abandonGrace):
			}
			waiting = false
		case <-expire:
			if waits.busy() {
				time.Sleep(time.Second)
				continue
			}
			timedOut = true
			cancel()
			waiting = false
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for i, p := range calls {
		result := results[i]
		switch {
		case result != nil:
		case timedOut:
			result = &ran{text: fmt.Sprintf("Error executing tool '%s': timed out after %.1fs", toolName(p), limit.Seconds()), failed: true,
				abandoned: true, effect: "unknown"}
		case stopped:
			result = &ran{text: fmt.Sprintf("[Tool execution cancelled: %s was skipped. %s]", toolName(p), stopWording), failed: true,
				abandoned: true}
		default:
			result = &ran{text: fmt.Sprintf("Error executing tool '%s': thread did not return a result", toolName(p)), failed: true,
				abandoned: true}
		}
		results[i] = result
	}
	for _, result := range results {
		x.moved(*result)
	}
	x.fit(calls, results)
	for i, p := range calls {
		if err := x.store(p, *results[i], last && i == len(calls)-1); err != nil {
			return err
		}
	}
	return nil
}

// Calls of the batch that run at once: every one up to maxWorkers, fewer when a tool of the batch allows fewer alongside its calls
func (x *executor) workers(calls []*pending) int {
	n := min(len(calls), maxWorkers)
	for _, p := range calls {
		if p.def.Workers != nil {
			if most := p.def.Workers(x.env); most > 0 {
				n = min(n, most)
			}
		}
	}
	return n
}

// Saves the largest of the results to files, their start kept, until all the results of the reply fit the turn's budget. Those stored
// already are as they were
func (x *executor) fit(calls []*pending, results []*ran) {
	budget := tools.BudgetFor(x.env.Config, x.env.Window)
	sizes := make([]int, len(results))
	total := x.spent
	for i, result := range results {
		sizes[i] = utf8.RuneCountInString(result.text)
		total += sizes[i]
	}
	if total > budget.Turn {
		order := make([]int, 0, len(results))
		for i, result := range results {
			if !strings.Contains(result.text, tools.SpillTag) {
				order = append(order, i)
			}
		}
		slices.SortStableFunc(order, func(a, b int) int { return sizes[b] - sizes[a] })
		for _, i := range order {
			if total <= budget.Turn {
				break
			}
			id := cmp.Or(calls[i].call.GetId(), fmt.Sprintf("budget_%d", i))
			replacement := tools.Spill(x.env, results[i].text, "__budget_enforcement__", id, 0, budget.Preview)
			if replacement == results[i].text {
				continue
			}
			log.Info().Msgf("Budget enforcement: persisted tool result %s (%d chars)", id, sizes[i])
			total += utf8.RuneCountInString(replacement) - sizes[i]
			results[i].text = replacement
		}
	}
	x.spent = total
}

// Deadline of a call: the tool's own budget when longer, none for a tool watching its own liveness. For a tool_call, those of the tools it
// runs together
func (x *executor) limit(p *pending, base time.Duration) time.Duration {
	if p.bridged != nil {
		return x.allotted(p, base)
	}
	switch {
	case p.def.Timeout < 0:
		return 0
	case base > 0 && p.def.Timeout > base:
		return p.def.Timeout
	}
	return base
}

// Time calls of a batch spent waiting on the user, which no deadline counts
type waiting struct {
	mu    sync.Mutex
	spent time.Duration
	open  int
}

func (w *waiting) total() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.spent
}

func (w *waiting) busy() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.open > 0
}

// Runs fn, the time it takes counted as waiting on the user
func waitFor[T any](w *waiting, fn func() T) T {
	w.mu.Lock()
	w.open++
	w.mu.Unlock()
	started := time.Now()
	defer func() {
		w.mu.Lock()
		w.open--
		w.spent += time.Since(started)
		w.mu.Unlock()
	}()
	return fn()
}

// Runs one call: refused by the guardrails or a bad call, otherwise its tool on the environment given, the call's own copy of the turn's,
// whose questions to the user count as waiting, its progress shown as it goes. The result folded through the guardrails and, when it comes
// from outside, handed over as data, with the folder the call moved the session to
func (x *executor) dispatch(ctx context.Context, p *pending, env tools.Env, waits *waiting) ran {
	// The call counts as progress of the turn for as long as it runs, as upstream's heartbeat of a running tool does. A call past its time
	// or of a stopped turn counts no more, also while its tool has not let go yet
	running := x.r.progress.begin()
	defer running()
	defer context.AfterFunc(ctx, running)()
	name := p.call.GetName()
	switch {
	case !p.known:
		return ran{text: x.a.unoffered(&env, name, x.tools), failed: true}
	case p.invalid != "":
		return ran{text: fmt.Sprintf("Error: Invalid JSON arguments. %s. For tools with no required parameters, use an empty object: {}. "+
			"Please retry with valid JSON.", p.invalid), failed: true}
	case p.refusal != "":
		return ran{text: p.refusal, failed: true}
	case p.bridged != nil:
		return x.bridge(ctx, p, env, waits)
	}
	if paths := prunedArguments(p.def, p.args); len(paths) > 0 {
		blocked, _ := json.Marshal(map[string]any{"error": prunedArgumentsError, "message": prunedArgumentsMessage, "argument_paths": paths})
		return ran{text: string(blocked), failed: true, effect: "none"}
	}
	if v := x.guard.before(name, p.args); v.halts() {
		return ran{text: blockedResult(v), failed: true, effect: "none"}
	}
	if approve := env.Approve; approve != nil {
		env.Approve = func(ctx context.Context, action, reason string) error {
			return waitFor(waits, func() error { return approve(ctx, action, reason) })
		}
	}
	if gate := env.Gate; gate != nil {
		env.Gate = func(ctx context.Context, g tools.Gate) error {
			return waitFor(waits, func() error { return gate(ctx, g) })
		}
	}
	if command := env.Command; command != nil {
		env.Command = func(ctx context.Context, line string, isolated bool) tools.Verdict {
			return waitFor(waits, func() tools.Verdict { return command(ctx, line, isolated) })
		}
	}
	if clarify := env.Clarify; clarify != nil {
		env.Clarify = func(ctx context.Context, questions []tools.Question) (tools.Reply, error) {
			type answered struct {
				reply tools.Reply
				err   error
			}
			got := waitFor(waits, func() answered {
				reply, err := clarify(ctx, questions)
				return answered{reply, err}
			})
			return got.reply, got.err
		}
	}
	call := &tools.Call{Name: name, RawArgs: p.call.GetArguments(), ToolCallID: p.call.GetId(), SessionID: x.r.sessionID(), Env: &env,
		Progress: x.progress(p.call)}
	c := x.r.child
	c.toolStarted(name, p.call.GetArguments())
	began := time.Now()
	cwd := env.Cwd
	text := x.a.tools.Run(ctx, p.def, call)
	broke, _ := tools.Broke(name, text)
	broke = broke || tools.Failed(text)
	c.toolFinished(name, text, broke, time.Since(began))
	args := call.Args
	if args == nil {
		args = p.args
	}
	text = x.guard.fold(name, args, text, p.call.GetId(), broke)
	var injections []*sessionsv1.Injection
	if p.def.Untrusted {
		var threats []string
		if text, threats = untrusted(p.def, text); len(threats) > 0 {
			// Kept on the result, so a session read again and its exports show it, and told to every hearer, the session's notice among
			// them (heard.go)
			found := prompt.Found{Profile: env.Config.Profile(), Session: x.r.sessionID(), Source: prompt.SourceTool,
				From: "the result of " + p.def.Label(), Threats: threats, Did: prompt.DidFence, See: "Open the call's result in the session to read it."}
			injections = append(injections, &sessionsv1.Injection{From: found.From, Threats: threats, Did: found.Did})
			x.a.prompts.Report(ctx, found)
		}
	}
	result := ran{text: text, display: call.Display, media: call.Media, failed: broke, added: x.a.tools.Added(ctx, p.def, call, text),
		injections: injections}
	// A tool that moved the session, such as the projects tool, set the folder of its call's environment to the one it works in now
	if call.Env.Cwd != cwd {
		result.cwd = call.Env.Cwd
	}
	return result
}

// Refusal of a call whose arguments carry what a compression left in place of the text it cut, which written anywhere would destroy it
const (
	prunedArgumentsError   = "suspected_pruned_tool_arguments"
	prunedArgumentsMessage = "Tool was not executed because effect-capable arguments contain an Icebath context-compression artifact. Recover the " +
		"exact content from its durable source or re-read it, then issue a complete new call. Do not retry these arguments. To remove a marker " +
		"that already landed in a file, match it by its ICEBATH-CONTEXT-COMPRESSION prefix (e.g. a terminal sed on that line) instead of " +
		"quoting the full marker."
)

// Paths of the arguments of a call of a tool that may change something that carry a compression marker, in sorted key order
func prunedArguments(def tools.Def, args map[string]any) []string {
	if def.Effect == tools.ReadOnly || args == nil {
		return nil
	}
	var found []string
	var walk func(value any, path string)
	walk = func(value any, path string) {
		switch v := value.(type) {
		case string:
			if contexts.MarkerArtifact.MatchString(v) {
				found = append(found, path)
			}
		case map[string]any:
			for _, key := range slices.Sorted(maps.Keys(v)) {
				child := path + "[" + strconv.Quote(key) + "]"
				if identifier.MatchString(key) {
					child = path + "." + key
				}
				walk(v[key], child)
			}
		case []any:
			for i, item := range v {
				walk(item, fmt.Sprintf("%s[%d]", path, i))
			}
		}
	}
	walk(any(args), "$")
	return found
}

// Key that a path names after a dot
var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Reports the call's progress to the session's windows, at most one report each progressGap besides the first and the last
func (x *executor) progress(call *sessionsv1.ToolCall) func(float64, *float64, string) {
	var mu sync.Mutex
	var last time.Time
	return func(progress float64, total *float64, message string) {
		done := total != nil && *total > 0 && progress >= *total
		mu.Lock()
		if !last.IsZero() && !done && time.Since(last) < progressGap {
			mu.Unlock()
			return
		}
		last = time.Now()
		mu.Unlock()
		event := &agentv1.Progress{ToolCallId: call.GetId(), Name: call.GetName(), Progress: progress, Message: message}
		if total != nil && !math.IsNaN(*total) {
			event.Total = new(*total)
		}
		x.r.mu.Lock()
		defer x.r.mu.Unlock()
		x.r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Progress{Progress: event}})
	}
}

// Stores a call's result, the turn's notes added to the last of the batch
func (x *executor) store(p *pending, result ran, final bool) error {
	if len(result.media) == 0 && len(result.text) >= contexts.LargeResult && utf8.RuneCountInString(result.text) >= contexts.LargeResult {
		x.large = true
	}
	text := result.text + result.added
	if final && x.tail != nil {
		if note := x.tail(); note != "" {
			text += "\n\n" + note
		}
	}
	return x.commit(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: p.call.GetId(), ToolName: cmp.Or(result.tool, p.call.GetName()),
		Text: text, Failed: result.failed, EffectDisposition: result.effect, Media: result.media, Shown: result.display, Injections: result.injections})
}

func toolName(p *pending) string {
	return cmp.Or(p.call.GetName(), "tool")
}
