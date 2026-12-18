package tui

import (
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// JobContext is the keymap context for a job page's keys.
const JobContext = "job"

const (
	// jobKept caps buffered output items on a job page; jobDrop is the batch size evicted when exceeded.
	jobKept = 4000
	jobDrop = 1000
	// jobFrame throttles job output flushes to at most 30 Hz.
	jobFrame = time.Second / 30
)

// registerJobKeys registers the job page keys with the app's keymap.
func registerJobKeys(km *keys.Map) error {
	if keys.ContextDoc(JobContext) == "" {
		if err := keys.AddContext(JobContext, "job page"); err != nil {
			return err
		}
	}
	km.Register(keys.Action{ID: "job.copy", Context: JobContext, Label: "copy", Doc: "Copy the result, such as a file path", Default: []string{"c"}})
	km.Register(keys.Action{ID: "job.next", Context: JobContext, Label: "continue", Doc: "Run the next available action",
		Default: []string{"enter"}})
	return nil
}

// Tone controls the styling of a line in job output.
type Tone int

const (
	TonePlain Tone = iota
	// ToneStep styles a step heading separated by a blank gap.
	ToneStep
	ToneGood
	ToneWarn
	ToneBad
	// ToneDim styles secondary metadata such as file paths.
	ToneDim
	// ToneNote highlights callout lines.
	ToneNote
)

// Output receives structured progress and logs from a running job.
type Output interface {
	// Line appends a styled line.
	Line(text string, tone Tone)
	// Status updates the spinner text in the hub footer.
	Status(text string)
	// Table appends a formatted table.
	Table(columns []render.Column, rows [][]string)
	// Markdown appends formatted Markdown text.
	Markdown(text string)
	// Facts appends key-value rows rendered via render.Facts.
	Facts(facts []render.Fact)
}

// jobMarkdown renders Markdown in job output, cached per theme and width across job pages, made on first use.
var jobMarkdown = sync.OnceValue(render.NewMarkdown)

// Outcome describes the completion state and optional follow-up action of a job.
type Outcome struct {
	// Err records an unreported fatal error.
	Err error
	// Problems indicates warnings were logged in the output.
	Problems bool
	// Made is a copyable result value (such as a file path) described by MadeWhat.
	Made, MadeWhat string
	// Note overrides the default completion toast message.
	Note string
	// Info displays Note as an informational toast rather than a success toast.
	Info bool
	// Result optionally builds a replacement card on the UI loop when the job finishes while visible.
	Result func() wm.Card
	// Next defines an optional post-completion action offered on the job page.
	Next *Next
}

// Next defines a follow-up action shown on a completed job page, with an optional confirmation prompt.
type Next struct {
	Label    string
	Question *cards.Question
	Run      func() tea.Cmd
}

// Stream consumes events from receive until io.EOF or error, passing each to take to populate the Outcome.
func Stream[T any](receive func() (T, error), take func(event T, outcome *Outcome)) Outcome {
	var outcome Outcome
	for {
		event, err := receive()
		switch {
		case errors.Is(err, io.EOF):
			return outcome
		case err != nil:
			outcome.Err = err
			return outcome
		}
		take(event, &outcome)
		if outcome.Err != nil {
			return outcome
		}
	}
}

// Job runs run asynchronously on a new job page pushed onto hub, showing a completion toast and running ended on the UI loop when done.
func (k *Kit) Job(hub *cards.Hub, title string, run func(out Output) Outcome, ended func() tea.Cmd) tea.Cmd {
	return hub.Push(k.job(hub, title, run, ended).page)
}

// job creates a job page and starts run in a background goroutine.
func (k *Kit) job(hub *cards.Hub, title string, run func(out Output) Outcome, ended func() tea.Cmd) *job {
	j := &job{kit: k, hub: hub, title: title}
	j.page = cards.NewPage(k.Env, cards.PageSpec{
		Title:   title,
		Key:     "job",
		Follow:  true,
		Fitted:  true,
		Context: JobContext,
		Lines:   j.lines,
		Hints: func(*cards.Page) []wm.Hint {
			hints := []wm.Hint{}
			if next := j.outcome.Next; next != nil {
				hints = append(hints, wm.Hint{Action: "job.next", Label: next.Label})
			}
			if j.outcome.Made != "" {
				hints = append(hints, wm.Hint{Action: "job.copy"})
			}
			if j.closes && j.began() {
				hints = append(hints, wm.Hint{Action: "hub.back", Label: lang.T("close")})
			}
			return hints
		},
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"job.copy": func(*cards.Page) tea.Cmd {
				if j.outcome.Made == "" {
					return nil
				}
				return tea.Batch(clip.Copy(j.outcome.Made), hub.Done(lang.T("Copied the %s.", j.outcome.MadeWhat)))
			},
			"job.next": func(page *cards.Page) tea.Cmd {
				next := j.outcome.Next
				if next == nil || next.Run == nil {
					return nil
				}
				run := func() tea.Cmd {
					j.outcome.Next = nil
					return next.Run()
				}
				if next.Question != nil {
					page.Confirm(*next.Question, run)
					return nil
				}
				return run()
			},
		},
		Closed: func(*cards.Page) tea.Cmd {
			j.closed = true
			if j.left != nil {
				return j.left()
			}
			return nil
		},
	})
	j.doing()
	go func() {
		result := run(&jobOutput{job: j})
		k.Apply(func() tea.Cmd { return j.finish(result, ended) })
	}()
	return j
}

// said represents a single buffered job output entry.
type said struct {
	text     string
	tone     Tone
	markdown bool
	table    *table
	facts    []render.Fact
}

// table holds column definitions and rows for tabular job output.
type table struct {
	columns []render.Column
	rows    [][]string
}

// job tracks the execution and rendering state of a background job page.
type job struct {
	kit   *Kit
	hub   *cards.Hub
	title string
	page  *cards.Page

	// waiting buffers unflushed output entries and status updates produced under mu.
	mu      sync.Mutex
	waiting []said
	status  string
	told    bool
	queued  bool

	// said, dropped, and now hold flushed output, evicted entry count, and current footer status on the UI loop.
	said    []said
	dropped int
	now     string
	over    bool
	closed  bool
	outcome Outcome
	// busy holds the hub spinner token and shown holds its current status text.
	busy  int
	shown string
	// left runs on the UI loop when the page closes; closes indicates whether closing also dismisses the enclosing flow/dialog.
	left   func() tea.Cmd
	closes bool

	// drawn caches rendered output lines by theme ID and width to append new items incrementally.
	drawn struct {
		look    theme.ID
		width   int
		dropped int
		lines   []string
		counts  []int
		rows    int
		head    int
	}
}

// began reports whether the job produced output or completed without error.
func (j *job) began() bool {
	return len(j.said) > 0 || j.dropped > 0 || (j.over && j.outcome.Err == nil)
}

// tell buffers an output entry or status update and schedules a throttled page flush.
func (j *job) tell(s *said, status string) {
	j.mu.Lock()
	if s != nil {
		j.waiting = append(j.waiting, *s)
	}
	j.status, j.told = status, true
	queue := !j.queued
	j.queued = true
	j.mu.Unlock()
	if queue {
		time.AfterFunc(jobFrame, func() { j.kit.Env.Send(cards.PageChange{Page: j.page, Change: j.take}) })
	}
}

// take flushes pending output entries to the page, evicts old entries past jobKept, and updates the footer status.
func (j *job) take() tea.Cmd {
	j.mu.Lock()
	waiting, status, told := j.waiting, j.status, j.told
	j.waiting, j.told, j.queued = nil, false, false
	j.mu.Unlock()
	j.said = append(j.said, waiting...)
	if told {
		j.now = status
	}
	// Drop oldest entries in jobDrop chunks when exceeding jobKept.
	if len(j.said) > jobKept {
		gone := (len(j.said) - jobKept + jobDrop - 1) / jobDrop * jobDrop
		j.said = slices.Clone(j.said[gone:])
		j.dropped += gone
	}
	if !j.over {
		j.doing()
	}
	return nil
}

// doing updates the hub footer spinner with the current status (or "Starting" initially) when changed.
func (j *job) doing() {
	now := j.now
	if now == "" && len(j.said) == 0 && j.dropped == 0 {
		now = lang.T("Starting")
	}
	if j.busy != 0 && now == j.shown && j.hub.Waiting() {
		return
	}
	j.busy, j.shown = j.hub.Busy(now), now
}

// finish flushes final output, clears the footer spinner, displays the outcome toast, and swaps to Result if visible.
func (j *job) finish(result Outcome, ended func() tea.Cmd) tea.Cmd {
	j.take()
	j.over, j.outcome, j.now = true, result, ""
	j.hub.Over(j.busy)
	if result.Err != nil && j.kit.Env.Ctx.Err() != nil {
		return nil
	}
	cmds := []tea.Cmd{j.toast()}
	if ended != nil {
		cmds = append(cmds, ended())
	}
	if !j.closed && result.Result != nil && j.hub.Top() == j.page {
		cmds = append(cmds, j.hub.Swap(result.Result()))
	}
	return tea.Batch(cmds...)
}

// toast returns the notification command for the job outcome.
func (j *job) toast() tea.Cmd {
	o := j.outcome
	switch {
	case o.Err != nil:
		return j.hub.Fail(lang.Reason(o.Err))
	case o.Problems && o.Note != "":
		return wm.Notify(o.Note, wm.Warn)
	case o.Problems && j.closed:
		return wm.Notify(lang.T("%s finished with warnings. Run it again for details.", j.title), wm.Warn)
	case o.Problems:
		return wm.Notify(lang.T("%s finished with warnings.", j.title), wm.Warn)
	case o.Note != "" && o.Info:
		return j.hub.Say(o.Note, cards.NoteInfo)
	case o.Note != "":
		return j.hub.Done(o.Note)
	case o.Made != "":
		return j.hub.Done(lang.T("Done. %s: %s", o.MadeWhat, o.Made))
	}
	return j.hub.Done(lang.T("%s is done.", j.title))
}

// lines incrementally renders job output at width w, pruning evicted top entries and appending new ones.
func (j *job) lines(w int) []string {
	t := j.kit.Env.Theme
	d := &j.drawn
	gone := j.dropped - d.dropped
	switch {
	case d.look != t.ID() || d.width != w || gone < 0 || gone > d.rows:
		d.look, d.width, d.dropped, d.lines, d.counts, d.rows, d.head = t.ID(), w, j.dropped, nil, nil, 0, 0
		d.lines = append(d.lines, j.letGo(t)...)
		d.head = len(d.lines)
	case gone > 0:
		cut := 0
		for _, n := range d.counts[:gone] {
			cut += n
		}
		// lost tracks dropped top rows so scroll position remains anchored.
		lost := d.head + cut
		kept, counts := d.lines[d.head+cut:], d.counts[gone:]
		note := j.letGo(t)
		lines := make([]string, 0, len(note)+len(kept)+1)
		lines = append(lines, note...)
		d.head, d.rows, d.dropped = len(lines), d.rows-gone, j.dropped
		if d.rows > 0 {
			// Re-render the new first item without a leading gap.
			first := rowsOf(j.said[0], true, w, t)
			lost += counts[0] - len(first)
			lines = append(append(lines, first...), kept[counts[0]:]...)
			counts[0] = len(first)
		}
		d.lines, d.counts = lines, counts
		j.page.Dropped(lost - len(note))
	}
	for ; d.rows < len(j.said); d.rows++ {
		rows := rowsOf(j.said[d.rows], len(d.lines) == d.head, w, t)
		d.lines = append(d.lines, rows...)
		d.counts = append(d.counts, len(rows))
	}
	return d.lines
}

// letGo returns the truncation notice header when earlier output entries were dropped, or nil.
func (j *job) letGo(t theme.Theme) []string {
	if j.dropped == 0 {
		return nil
	}
	said := lang.N(j.dropped, "%s earlier line hidden.", "%s earlier lines hidden.", lang.Window().Number(j.dropped))
	return append([]string{render.Dim(said, t)}, make([]string, space.Gap)...)
}

// rowsOf renders a single output entry at width w.
func rowsOf(s said, first bool, w int, t theme.Theme) []string {
	switch {
	case s.table != nil:
		return strings.Split(render.Table(s.table.columns, s.table.rows, w, t), "\n")
	case s.markdown:
		return jobMarkdown().Lines(s.text, w, t)
	case s.facts != nil:
		return render.Facts(s.facts, w, t)
	}
	var out []string
	if s.tone == ToneStep && !first {
		out = append(out, make([]string, space.Gap)...)
	}
	if s.text == "" {
		return append(out, "")
	}
	return append(out, strings.Split(render.Wrap(toned(s.text, s.tone, t), w), "\n")...)
}

// toned styles text with the theme color and status glyph matching tone, preserving leading spaces.
func toned(text string, tone Tone, t theme.Theme) string {
	body := strings.TrimLeft(text, " ")
	indent := text[:len(text)-len(body)]
	g := t.Glyphs
	switch tone {
	case ToneStep:
		return indent + render.Heading(body, t)
	case ToneGood:
		return indent + render.Good(g.Success, t) + " " + body
	case ToneWarn:
		return indent + render.Warm(g.Warn+" "+body, t)
	case ToneBad:
		return indent + render.Bad(g.Fail+" "+body, t)
	case ToneDim:
		return indent + render.Dim(body, t)
	case ToneNote:
		return indent + render.Cool(body, t)
	}
	return text
}

// jobOutput implements Output for a job.
type jobOutput struct {
	job *job
}

// Line adds each line of text in its tone.
func (o *jobOutput) Line(text string, tone Tone) {
	for line := range strings.SplitSeq(strings.TrimRight(text, "\n"), "\n") {
		o.job.tell(&said{text: strings.TrimRight(line, "\r"), tone: tone}, "")
	}
}

// Status updates the job's footer spinner text.
func (o *jobOutput) Status(text string) { o.job.tell(nil, text) }

// Table appends a table to the job output.
func (o *jobOutput) Table(columns []render.Column, rows [][]string) {
	o.job.tell(&said{table: &table{columns: slices.Clone(columns), rows: slices.Clone(rows)}}, "")
}

// Markdown appends non-empty Markdown text.
func (o *jobOutput) Markdown(text string) {
	if text = strings.TrimSpace(text); text != "" {
		o.job.tell(&said{text: text, markdown: true}, "")
	}
}

// Facts appends non-empty key-value facts.
func (o *jobOutput) Facts(facts []render.Fact) {
	shown := slices.DeleteFunc(slices.Clone(facts), func(f render.Fact) bool { return strings.TrimSpace(f.Value) == "" })
	if len(shown) > 0 {
		o.job.tell(&said{facts: shown}, "")
	}
}
