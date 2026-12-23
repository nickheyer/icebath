package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// maxWorkers is the maximum number of concurrent tool calls in one batch.
	maxWorkers = 8
	// progressGap is the minimum interval between intermediate progress updates for a call.
	progressGap = 500 * time.Millisecond
)

// abandonGrace is how long an interrupted tool call or adviser has to finish before being abandoned, unless the agent's abandoning says
// otherwise.
const abandonGrace = 3 * time.Second

// abandonAfter returns how long an interrupted tool call or adviser has to finish: the agent's abandoning, else abandonGrace.
func (a *Agent) abandonAfter() time.Duration {
	return cmp.Or(a.abandoning, abandonGrace)
}

// skipWording formats the interrupt reason for skipped tool results so internal stops
// are distinct from user interrupts (upstream interrupt_skip_wording).
func skipWording(halt string) string {
	switch halt {
	case "":
		return "Turn interrupted"
	case hooks.StopAsked:
		return "Explicit stop requested"
	case hooks.StopInterrupted:
		return "User sent a new message"
	case hooks.StopNewSession:
		return "Session reset requested"
	case hooks.StopCancelled:
		return "User interrupt"
	}
	// Fall back to the raw cause name (with underscores replaced by spaces) if no message is mapped.
	words := hooks.StopReason(halt)
	if words == halt && !strings.Contains(halt, " ") {
		words = strings.ReplaceAll(halt, "_", " ")
	}
	return "Turn aborted: " + strs.Lower(words)
}

// stopWords returns the interruption message from the run's halt reason, shutdown state, or context cause.
func (x *executor) stopWords(ctx context.Context) string {
	x.r.mu.Lock()
	halt := x.r.halt
	x.r.mu.Unlock()
	if halt == "" {
		switch cause := context.Cause(ctx); {
		case x.a.ctx.Err() != nil:
			halt = hooks.StopShutdown
		case cause != nil && !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded):
			halt = cause.Error()
		}
	}
	return skipWording(halt)
}

// halt records an internal stop reason so pending tool calls are skipped.
func (x *executor) halt(cause string) {
	x.r.mu.Lock()
	defer x.r.mu.Unlock()
	x.r.halts(cause)
}

// pending represents a parsed tool call waiting to execute.
type pending struct {
	call *sessionsv1.ToolCall
	def  tools.Def
	// True if the tool is registered for this turn.
	known bool
	args  map[string]any
	// JSON parse error message, empty if valid.
	invalid string
	// Bridged calls and refusal reason for tool_call, or nil for other tools.
	bridged []tools.Bridged
	refusal string
	// Pre-resolved approval for sequential runs (prepare.go), or nil.
	preparation *preparation
}

// ran holds the result of executing a single tool call.
type ran struct {
	text    string
	display string
	media   []*sessionsv1.Media
	failed  bool
	// Updated working directory if the tool changed it.
	cwd string
	// True if the call timed out or was abandoned on interrupt.
	abandoned bool
	// Side-effect disposition for the store: "unknown" on timeout, "none" if never started, empty otherwise.
	effect string
	// Extra context appended after spill or truncation (for example, directory instruction files).
	added string
	// Actual tool name when bridged through tool_call, or empty otherwise.
	tool string
	// Prompt-injection findings detected in the tool output.
	injections []*sessionsv1.Injection
	// Sorted data-use restrictions attached to the result (for example, no_training).
	use []string
	// Files the tool made for the person, and whether their audio goes out as a voice message (tools.Call.Made).
	made  []string
	voice bool
}

// executor runs a batch of tool calls sequentially or in parallel, applying timeouts, guardrails, and output budgets.
type executor struct {
	a     *Agent
	r     *run
	env   *tools.Env
	tools map[string]tools.Def
	guard *guardrails
	// Persists a tool result message to the session.
	commit func(message *sessionsv1.Message) error
	// Optional turn note appended to the last result in the batch.
	tail func() string
	// Timeouts for a parallel batch and a single call (zero means unlimited).
	batch, single time.Duration
	// Total characters stored across results in this turn.
	spent int
	// True if any result exceeded contexts.LargeResult and triggered a memory trim.
	large bool
	// Tracks attempted and refused tool calls (tally.go), or nil.
	tally *tally
	// Approval context used to pre-prompt sequential calls when an interactive user is present.
	asking approvals.Context
}

// toolLimits returns the batch and single call limits.
func toolLimits(settings *config.Config) (batch, single time.Duration) {
	return settings.GetDuration(agentconfig.ToolBatchTimeout), settings.GetDuration(agentconfig.ToolCallTimeout)
}

// run executes every tool call in the reply and replans remaining segments if a call changes the working directory.
func (x *executor) run(ctx context.Context, calls []*sessionsv1.ToolCall) error {
	x.a.cacheTools(x.r, true)
	defer x.a.cacheTools(x.r, false)
	batch := make([]*pending, len(calls))
	for i, call := range calls {
		def, known := x.tools[call.GetName()]
		p := &pending{call: call, def: def, known: known}
		if err := json.Unmarshal([]byte(cmp.Or(call.GetArguments(), "{}")), &p.args); err != nil {
			p.invalid = err.Error()
		}
		// Validate bridged tool_call targets against their schemas.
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

// segment is a group of calls executed either sequentially or concurrently.
type segment struct {
	parallel bool
	calls    []*pending
}

type reserved struct {
	path   string
	writes bool
}

// plan groups consecutive parallelizable calls that do not conflict on write paths into parallel segments.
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

// admit reports whether a call can run in parallel and returns its canonical paths and write flag.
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

// canonicalPath expands ~, resolves relative paths against cwd when set, and resolves existing symlinks.
func canonicalPath(path, cwd string) string {
	if path = fsx.ExpandHome(path); !filepath.IsAbs(path) && cwd != "" {
		path = filepath.Join(cwd, path)
	}
	if !filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	// This resolves the existing prefix so a target file not yet created resolves to its future location.
	return fsx.Resolved(path)
}

// overlap reports whether two paths refer to the same file or one contains the other.
func overlap(a, b string) bool {
	return a == b || fsx.Within(a, b) || fsx.Within(b, a)
}

// inTurn runs calls sequentially under the per-call timeout, batching pre-approvals when possible (prepare.go).
func (x *executor) inTurn(ctx context.Context, calls []*pending, last bool) error {
	spans := approvalRuns(calls)
	var batch *preparing
	defer func() { batch.end(errBatchEnded) }()
	for i, p := range calls {
		final := last && i == len(calls)-1
		if len(spans) > 0 && spans[0][0] == i {
			batch.end(errBatchEnded)
			batch = x.prepare(ctx, calls[spans[0][0]:spans[0][1]])
			spans = spans[1:]
		}
		if ctx.Err() != nil {
			why := x.stopWords(ctx)
			x.a.tell(x.r, fmt.Sprintf("The reply was stopped, so %s did not run.", strs.Count(len(calls)-i, "tool call")))
			for j, rest := range calls[i:] {
				// Distinguish calls cancelled before any ran from those skipped mid-batch.
				text := fmt.Sprintf("[Tool execution cancelled: %s was skipped. %s]", toolName(rest), why)
				if i > 0 {
					text = fmt.Sprintf("[Tool execution skipped: %s was not started. %s]", toolName(rest), why)
				}
				if err := x.store(rest, ran{text: text, failed: true, effect: "none"}, last && i+j == len(calls)-1); err != nil {
					return err
				}
			}
			return nil
		}
		result := x.alone(ctx, p)
		x.moved(result)
		x.fit(ctx, []*pending{p}, []*ran{&result})
		if err := x.store(p, result, final); err != nil {
			return err
		}
		batch.committed(p, result)
	}
	return nil
}

// moved updates the executor's working directory after a call completes or falls back to the stored directory if abandoned.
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

// alone executes a single call under its timeout, excluding time spent waiting on user input.
func (x *executor) alone(ctx context.Context, p *pending) ran {
	limit := x.limit(p, x.single)
	callCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	defer cancel(nil)
	waits := &waiting{}
	finished := make(chan struct{})
	var result ran
	// Copy env on the turn goroutine to avoid concurrent reads while updating cwd.
	env := *x.env
	go func() {
		defer close(finished)
		result = x.shielded(callCtx, p, env, waits)
	}()
	switch waits.await(finished, ctx.Done(), time.Now(), limit) {
	case waitDone:
		return result
	case waitStopped:
		// It forwards the parent cancellation cause to the running tool.
		cancel(context.Cause(ctx))
		select {
		case <-finished:
			return result
		case <-time.After(x.a.abandonAfter()):
			return ran{text: fmt.Sprintf("[Tool execution cancelled: %s was abandoned (%s)]", toolName(p), x.stopWords(ctx)), failed: true,
				abandoned: true}
		}
	}
	cancel(nil)
	return ran{text: fmt.Sprintf("Error executing tool '%s': timed out after %.1fs", toolName(p), limit.Seconds()), failed: true,
		abandoned: true, effect: "unknown"}
}

// together runs calls concurrently up to the worker limit and stores results in call order.
func (x *executor) together(ctx context.Context, calls []*pending, last bool) error {
	results := make([]*ran, len(calls))
	var mu sync.Mutex
	callCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	defer cancel(nil)
	waits := &waiting{}
	// Copy env on the turn goroutine before launching workers.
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
			// Do not start new calls if the batch was cancelled or timed out while waiting for a worker slot.
			if callCtx.Err() != nil || ctx.Err() != nil {
				<-slots
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-slots }()
				result := x.shielded(callCtx, p, env, waits)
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
	limit := x.batchLimit(calls)
	timedOut, stopped := false, false
	var settled []*ran
	switch waits.await(finished, ctx.Done(), time.Now(), limit) {
	case waitStopped:
		stopped = true
		// It forwards the parent cancellation cause to active workers.
		cancel(context.Cause(ctx))
		select {
		case <-finished:
		case <-time.After(x.a.abandonAfter()):
		}
	case waitExpired:
		timedOut = true
		mu.Lock()
		settled = slices.Clone(results)
		mu.Unlock()
		cancel(nil)
	}
	why := ""
	if stopped {
		why = x.stopWords(ctx)
	}
	mu.Lock()
	defer mu.Unlock()
	if !timedOut {
		settled = results
	}
	for i, p := range calls {
		result := settled[i]
		switch {
		case result != nil:
		case timedOut:
			result = &ran{text: fmt.Sprintf("Error executing tool '%s': timed out after %.1fs", toolName(p), limit.Seconds()), failed: true,
				abandoned: true, effect: "unknown"}
		case stopped:
			result = &ran{text: fmt.Sprintf("[Tool execution cancelled: %s was skipped. %s]", toolName(p), why), failed: true,
				abandoned: true}
		default:
			result = &ran{text: fmt.Sprintf("Error executing tool '%s': thread did not return a result", toolName(p)), failed: true,
				abandoned: true}
		}
		settled[i] = result
	}
	for _, result := range settled {
		x.moved(*result)
	}
	x.fit(ctx, calls, settled)
	for i, p := range calls {
		if err := x.store(p, *settled[i], last && i == len(calls)-1); err != nil {
			return err
		}
	}
	return nil
}

// workers returns the concurrency cap for the batch, bounded by maxWorkers and per-tool limits.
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

// fit spills the largest non-spilled results to disk until the total fits the turn output budget.
func (x *executor) fit(ctx context.Context, calls []*pending, results []*ran) {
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
			replacement := tools.SpillContext(ctx, x.env, results[i].text, "__budget_enforcement__", id, 0, budget.Preview)
			if replacement == results[i].text {
				continue
			}
			log.Info().Msgf("Budget enforcement: persisted tool result %s (%d chars)", id, sizes[i])
			total += utf8.RuneCountInString(replacement) - sizes[i]
			results[i].text = replacement
			// Tools that remember what they served forget a result the model receives only as a preview.
			x.a.tools.Replaced(x.env.Config, x.r.sessionID(), calls[i].call.GetId(), replacement)
			x.guard.kept(calls[i].call.GetId(), replacement)
		}
	}
	x.spent = total
}

// limit returns the timeout for a call, honoring per-tool overrides and bridged tool_call sums.
func (x *executor) limit(p *pending, base time.Duration) time.Duration {
	if p.bridged != nil {
		return x.allotted(p, base)
	}
	limit := base
	switch {
	case p.def.Timeout < 0:
		return 0
	case base > 0 && p.def.Timeout > base:
		limit = p.def.Timeout
	}
	// A call's own blocking window, such as a process wait, raises the generic deadline so its own timeout fires first and returns
	// the output it collected. A disabled limit stays unbounded: a floor only lengthens a deadline.
	if limit > 0 {
		limit = max(limit, x.a.tools.Floor(p.def.Name, x.env, p.args))
	}
	return limit
}

// batchLimit returns the deadline of a concurrent batch: the batch timeout, raised to the longest blocking window any of its calls
// declares, so one slow but valid wait never times out its siblings. A disabled batch timeout stays unbounded.
func (x *executor) batchLimit(calls []*pending) time.Duration {
	limit := x.batch
	if limit <= 0 {
		return limit
	}
	for _, p := range calls {
		if one, ok := peeled(p); ok {
			p = one
		}
		if p.known && p.args != nil {
			limit = max(limit, x.a.tools.Floor(p.def.Name, x.env, p.args))
		}
	}
	return limit
}

// waiting tracks cumulative wall time spent blocked on user prompts so timeouts exclude user wait time.
type waiting struct {
	mu    sync.Mutex
	spent time.Duration
	open  int
	// Start time of the current wait and channel closed when open reaches zero (nil when idle).
	since time.Time
	quiet chan struct{}
}

// Reasons waiting.await can return.
const (
	waitDone = iota
	waitStopped
	waitExpired
)

// await blocks until done closes, stopped closes, or active execution time exceeds limit (excluding user wait time).
func (w *waiting) await(done, stopped <-chan struct{}, started time.Time, limit time.Duration) int {
	for {
		quiet, left := w.remaining(started, limit)
		var expire <-chan time.Time
		var timer *time.Timer
		switch {
		case limit <= 0:
			quiet = nil
		case quiet != nil:
		case left <= 0:
			return waitExpired
		default:
			timer = time.NewTimer(left)
			expire = timer.C
		}
		outcome := -1
		select {
		case <-done:
			outcome = waitDone
		case <-stopped:
			outcome = waitStopped
		case <-quiet:
		case <-expire:
		}
		if timer != nil {
			timer.Stop()
		}
		if outcome >= 0 {
			return outcome
		}
	}
}

// remaining returns the active wait channel if paused, or the remaining timeout duration.
func (w *waiting) remaining(started time.Time, limit time.Duration) (<-chan struct{}, time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.quiet == nil {
		return nil, time.Until(started.Add(limit + w.spent))
	}
	return w.quiet, 0
}

// waitFor runs fn while pausing the execution timeout clock.
func waitFor[T any](w *waiting, fn func() T) T {
	w.mu.Lock()
	if w.open == 0 {
		w.since, w.quiet = time.Now(), make(chan struct{})
	}
	w.open++
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.open--; w.open == 0 {
			w.spent += time.Since(w.since)
			close(w.quiet)
			w.quiet = nil
		}
	}()
	return fn()
}

// asks wraps env prompt callbacks to pause timeouts while waiting on the user and invoke denied on non-cancelled refusals.
func (w *waiting) asks(env *tools.Env, denied func()) {
	deny := func(ctx context.Context, refusal *tools.Refusal) {
		if denied != nil && refusal != nil && ctx.Err() == nil {
			denied()
		}
	}
	if approve := env.Approve; approve != nil {
		env.Approve = func(ctx context.Context, action, reason string) error {
			err := waitFor(w, func() error { return approve(ctx, action, reason) })
			deny(ctx, denial(err))
			return err
		}
	}
	if gate := env.Gate; gate != nil {
		env.Gate = func(ctx context.Context, g tools.Gate) error {
			err := waitFor(w, func() error { return gate(ctx, g) })
			deny(ctx, denial(err))
			return err
		}
	}
	if command := env.Command; command != nil {
		env.Command = func(ctx context.Context, line, cwd string, isolated bool, carried string) tools.Verdict {
			verdict := waitFor(w, func() tools.Verdict { return command(ctx, line, cwd, isolated, carried) })
			deny(ctx, verdict.Refusal)
			return verdict
		}
	}
	if clarify := env.Clarify; clarify != nil {
		env.Clarify = func(ctx context.Context, questions []tools.Question) (tools.Reply, error) {
			type answered struct {
				reply tools.Reply
				err   error
			}
			got := waitFor(w, func() answered {
				reply, err := clarify(ctx, questions)
				return answered{reply, err}
			})
			return got.reply, got.err
		}
	}
}

// dispatch validates, guards, and executes a single tool call, recording metrics, injection checks, and directory changes.
func (x *executor) dispatch(ctx context.Context, p *pending, env tools.Env, waits *waiting) ran {
	// Report progress while the call context is active, stopping when the call finishes or times out.
	running := x.r.progress.begin()
	defer running()
	defer context.AfterFunc(ctx, running)()
	name := p.call.GetName()
	// Skip execution if the turn was already stopped.
	skipped := func() ran {
		return ran{text: fmt.Sprintf("[Tool execution skipped: %s was not started. %s]", toolName(p), x.stopWords(ctx)), failed: true,
			effect: "none"}
	}
	if ctx.Err() != nil {
		return skipped()
	}
	// Each offered tool call (or bridged sub-call) counts as an attempt.
	if p.known && len(p.bridged) == 0 {
		x.tally.attempt()
	}
	switch {
	case !p.known:
		return ran{text: x.a.unoffered(&env, name, x.tools), failed: true}
	case p.invalid != "":
		text := fmt.Sprintf("Error: Invalid JSON arguments. %s. For tools with no required parameters, use an empty object: {}. "+
			"Please retry with valid JSON.", p.invalid)
		x.a.tools.Malformed(ctx, &tools.Call{Name: name, RawArgs: p.call.GetArguments(), ToolCallID: p.call.GetId(),
			SessionID: x.r.sessionID(), Env: &env}, text)
		return ran{text: text, failed: true}
	case p.refusal != "":
		return ran{text: p.refusal, failed: true}
	case p.bridged != nil:
		return x.bridge(ctx, p, env, waits)
	}
	// Track whether a non-cancelled approval prompt refused the call.
	var denied atomic.Bool
	waits.asks(&env, func() { denied.Store(true) })
	// Run compression-marker and guardrail checks inside the tools host after pre_tool_call hooks.
	steered := false
	screen := x.guard.screen(p.def, name, &steered)
	// Consume any pre-resolved approval once checks pass and arguments match.
	c := x.r.child
	def, handler := p.def, p.def.Handler
	started, stopped, began := false, false, time.Time{}
	def.Handler = func(ctx context.Context, call *tools.Call) string {
		if ahead := p.preparation; ahead != nil {
			call.Prepared = waitFor(waits, func() *tools.Prepared { return ahead.takeFor(ctx, call.RawArgs) })
		}
		// Abort if cancelled while waiting for a pre-resolved approval.
		if ctx.Err() != nil {
			stopped = true
			return skipped().text
		}
		started, began = true, time.Now()
		c.toolStarted(name, call.RawArgs)
		return handler(ctx, call)
	}
	call := &tools.Call{Name: name, RawArgs: p.call.GetArguments(), ToolCallID: p.call.GetId(), SessionID: x.r.sessionID(), Env: &env,
		Progress: x.progress(p.call), Screen: screen}
	cwd := env.Cwd
	// Run the tool and get the unspilled result so failure checks and guardrails see the full text.
	text := x.a.tools.Whole(ctx, def, call)
	if stopped {
		return ran{text: text, failed: true, effect: "none"}
	}
	broke, _ := tools.Failure(p.def, text)
	broke = broke || tools.Failed(text)
	if call.Refused || tools.Refused(p.def, text) || broke && denied.Load() {
		x.tally.refuse(name)
	}
	// Refused calls never ran, so skip guardrail accounting.
	if call.Refused {
		return ran{text: text, failed: !steered, effect: "none"}
	}
	args := call.Args
	if args == nil {
		args = p.args
	}
	reference, after := x.guard.fold(name, args, text, p.call.GetId(), broke, len(call.Media) > 0)
	if reference != "" {
		text = reference
		x.a.tools.Replaced(x.env.Config, x.r.sessionID(), p.call.GetId(), text)
	} else {
		kept := tools.KeptContext(ctx, p.def, call, text)
		if kept != text {
			x.a.tools.Replaced(x.env.Config, x.r.sessionID(), p.call.GetId(), kept)
		}
		text = kept
		x.guard.kept(p.call.GetId(), text)
	}
	if started {
		c.toolFinished(name, text, broke, time.Since(began))
	}
	text += after
	var injections []*sessionsv1.Injection
	if p.def.Untrusted {
		var threats []string
		if text, threats = untrusted(x.a.prompts.Scanner(), p.def, text); len(threats) > 0 {
			// Record findings on the message and notify listeners (heard.go).
			found := prompt.Found{Profile: env.Config.Profile(), Session: x.r.sessionID(), Source: prompt.SourceTool,
				From: "output from " + p.def.Label(), Threats: threats, Did: prompt.DidFence, See: "Open the call's result in the session to read it."}
			injections = append(injections, &sessionsv1.Injection{From: found.From, Threats: threats, Did: found.Did})
			x.a.prompts.Report(ctx, found)
		}
	}
	result := ran{text: text, display: call.Display, media: call.Media, failed: broke, added: x.a.tools.Added(ctx, p.def, call, text),
		injections: injections, use: dataUse(nil, call.DataUse)}
	if !broke {
		result.made, result.voice = call.Made, call.Voice
	}
	// Propagate working-directory changes made by the tool.
	if call.Env.Cwd != cwd {
		result.cwd = call.Env.Cwd
	}
	// Record data-use restrictions on the helper context (upstream record_data_use).
	env.Aux.Read(result.use)
	return result
}

// Refusal strings for tool calls with arguments containing a context-compression marker.
const (
	prunedArgumentsError   = "suspected_pruned_tool_arguments"
	prunedArgumentsMessage = "Tool was not executed because effect-capable arguments contain an Icebath context-compression artifact. Recover the " +
		"exact content from its durable source or re-read it, then issue a complete new call. Do not retry these arguments. To remove a marker " +
		"that already landed in a file, match it by its ICEBATH-CONTEXT-COMPRESSION prefix (e.g. a terminal sed on that line) instead of " +
		"quoting the full marker."
)

// prunedArguments returns sorted JSONPaths to string arguments containing a compression marker for mutating tools.
func prunedArguments(def tools.Def, args map[string]any) []string {
	if def.Effect == tools.ReadOnly || args == nil {
		return nil
	}
	var found []string
	dotted := identifier()
	var walk func(value any, path string)
	walk = func(value any, path string) {
		switch v := value.(type) {
		case string:
			if contexts.MarkerArtifact().MatchString(v) {
				found = append(found, path)
			}
		case map[string]any:
			for _, key := range slices.Sorted(maps.Keys(v)) {
				child := path + "[" + strconv.Quote(key) + "]"
				if dotted.MatchString(key) {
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

// Matches keys that can be formatted with dot notation in JSONPath.
var identifier = lazyRegexp(`^[A-Za-z_][A-Za-z0-9_]*$`)

// progress returns a throttled callback that publishes tool progress events.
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

// store commits a tool result message and appends any end-of-turn note to the final result.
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
	// A chat following the session reads the files the call made when the result is published (madefiles.go).
	x.r.made(p.call.GetId(), result.made, result.voice)
	return x.commit(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: p.call.GetId(), ToolName: cmp.Or(result.tool, p.call.GetName()),
		Text: text, Failed: result.failed, EffectDisposition: result.effect, Media: result.media, Shown: result.display, Injections: result.injections,
		DataUse: result.use})
}

func toolName(p *pending) string {
	return cmp.Or(p.call.GetName(), "tool")
}

// denial extracts a *tools.Refusal from err, or returns nil.
func denial(err error) *tools.Refusal {
	var refusal *tools.Refusal
	if errors.As(err, &refusal) {
		return refusal
	}
	return nil
}

// dataUse merges, trims, sorts, and deduplicates data-use restriction tags.
func dataUse(kept []string, more []string) []string {
	var joined []string
	for _, use := range slices.Concat(kept, more) {
		if use = strings.TrimSpace(use); use != "" {
			joined = append(joined, use)
		}
	}
	slices.Sort(joined)
	return slices.Compact(joined)
}
