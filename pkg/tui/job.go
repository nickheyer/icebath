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
	// jobKept is the output count that a job page keeps, and jobDrop is the count it drops at once past that, so it drops rarely
	jobKept = 4000
	jobDrop = 1000
	// jobFrame is the minimum time between two output draws on a job page, so heavy output draws once a frame at most
	jobFrame = time.Second / 30
)

// registerJobKeys registers the job page keys with the app's keymap.
func registerJobKeys(km *keys.Map) error {
	if keys.ContextDocs[JobContext] == "" {
		if err := keys.AddContext(JobContext, "job page"); err != nil {
			return err
		}
	}
	km.Register(keys.Action{ID: "job.copy", Context: JobContext, Label: "copy", Doc: "Copy the result, such as a file path", Default: []string{"c"}})
	km.Register(keys.Action{ID: "job.next", Context: JobContext, Label: "continue", Doc: "Run the next available action",
		Default: []string{"enter"}})
	return nil
}

// Tone is the kind of a line in a job's output, which sets the line's color.
type Tone int

const (
	TonePlain Tone = iota
	// ToneStep is a step's heading, set apart from the lines before it
	ToneStep
	ToneGood
	ToneWarn
	ToneBad
	// ToneDim is a side note, such as a file's location
	ToneDim
	// ToneNote is set apart for the user to read, such as the job's first line
	ToneNote
)

// Output is where a job reports its work to the user.
type Output interface {
	// Line adds a line of output in its tone
	Line(text string, tone Tone)
	// Status says what the job does now, shown beside a spinner in the hub's foot until the next line or status
	Status(text string)
	// Table adds rows under their column titles, drawn as a table at the page's width
	Table(columns []render.Column, rows [][]string)
	// Markdown adds markdown text, such as a file that the job read, drawn formatted at the page's width
	Markdown(text string)
	// Facts adds labeled values, drawn by render.Facts at the page's width.
	Facts(facts []render.Fact)
}

// jobMarkdown renders the markdown in job output, cached per theme and width across every job page.
var jobMarkdown = render.NewMarkdown()

// Outcome is how a job ended.
type Outcome struct {
	// Err is a failure that the job did not report as a line
	Err error
	// Problems says that the job ended with problems that it reported as lines
	Problems bool
	// Made is something the job made that the user may copy, such as a path, which the toast at the job's end names, and MadeWhat says
	// what it is
	Made, MadeWhat string
	// Note is what the toast at the job's end says, in place of the usual words
	Note string
	// Info marks the note as the next step for the user rather than a success, such as a step that the user must take by hand
	Info bool
	// Result builds the view that replaces the page on the UI loop when the job ends while the page shows, such as a list of the job's
	// results. It is nil when the page stays
	Result func() wm.Card
	// Next is the action that the page offers after the job ends. It is nil when the page offers nothing
	Next *Next
}

// Next is the action that a job page offers after the job ends, such as installing what the job read: its key's word, a question in the
// page's foot first when there is one, and the code that runs on the UI loop, once.
type Next struct {
	Label    string
	Question *cards.Question
	Run      func() tea.Cmd
}

// Stream reads a job's stream to its end and passes each event to take with the outcome to fill in. A service ends a stream after its last
// event, so the stream's end is the job's end with take's outcome, and a failed read is the job's failure.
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

// Job runs a job on a page pushed over the hub, which shows the job's output while it arrives. The job continues to its end when the page
// is closed. While the job runs, its status shows beside a spinner in the hub's foot, and its outcome is raised as one toast when it ends,
// whether or not the page still shows. ended runs on the UI loop once the job is over, such as to read a list again.
func (k *Kit) Job(hub *cards.Hub, title string, run func(out Output) Outcome, ended func() tea.Cmd) tea.Cmd {
	return hub.Push(k.job(hub, title, run, ended).page)
}

// job starts a job on a new job page for the hub, which the caller puts on the hub at once.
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

// said is one thing a job said: a line in its tone, text in markdown, a table, or labeled values.
type said struct {
	text     string
	tone     Tone
	markdown bool
	table    *table
	facts    []render.Fact
}

// table is a table in a job's output: its columns and rows.
type table struct {
	columns []render.Column
	rows    [][]string
}

// job is a job running on its page.
type job struct {
	kit   *Kit
	hub   *cards.Hub
	title string
	page  *cards.Page

	// waiting has the output that the page has not taken yet, and status is the job's current activity. The job writes both under mu as it
	// runs.
	mu      sync.Mutex
	waiting []said
	status  string
	told    bool
	queued  bool

	// said, dropped and now are what the job shows, on the UI loop: the job's output, the number of oldest lines dropped from it, and the
	// job's current activity, which shows in the hub's foot.
	said    []said
	dropped int
	now     string
	over    bool
	closed  bool
	outcome Outcome
	// busy is the number of the hub's note that shows the job's activity, and shown is that note's text.
	busy  int
	shown string
	// left runs on the UI loop when the page closes. It is nil when nothing follows the page's closing. closes reports whether the page's
	// closing closes the hub's dialog too once the job began, so the way out says close
	left   func() tea.Cmd
	closes bool

	// drawn caches the lines last drawn, keyed by look and width: a note on the dropped lines, then each output item's rows with its row
	// count.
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

// began reports, on the UI loop, whether the job did anything to answer for: the page took output from it, or it ended without failing.
func (j *job) began() bool {
	return len(j.said) > 0 || j.dropped > 0 || (j.over && j.outcome.Err == nil)
}

// tell keeps what the job said for the page, which takes it at most once a frame.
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

// take takes the job's output since the page last took it, drops the earliest output past the kept count, and shows the job's activity in
// the hub's foot.
func (j *job) take() tea.Cmd {
	j.mu.Lock()
	waiting, status, told := j.waiting, j.status, j.told
	j.waiting, j.told, j.queued = nil, false, false
	j.mu.Unlock()
	j.said = append(j.said, waiting...)
	if told {
		j.now = status
	}
	// A burst past the kept count drops whole drops until the output fits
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

// doing shows the job's activity beside the spinner in the hub's foot: its status, "Starting" before it said anything, and the spinner
// alone between statuses. The hub's note is given again only when its text changed or the hub's work in flight ended in the meantime.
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

// finish ends the job: the page takes what the job said last, the job's activity leaves the hub's foot, and the outcome is raised as a
// toast. A job that ended because the app is closing raises nothing. A page that still shows gives way to the job's result when there is
// one.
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

// toast returns the toast that says how the job ended: the failure, the problems, the job's own note, what it made, or that it is done.
func (j *job) toast() tea.Cmd {
	o := j.outcome
	switch {
	case o.Err != nil:
		return j.hub.Fail(Reason(o.Err))
	case o.Problems && o.Note != "":
		return wm.Notify(o.Note, wm.Warn)
	case o.Problems && j.closed:
		return wm.Notify(lang.T("%s ended with problems. Run it again to read them.", j.title), wm.Warn)
	case o.Problems:
		return wm.Notify(lang.T("%s ended with problems.", j.title), wm.Warn)
	case o.Note != "" && o.Info:
		return j.hub.Say(o.Note, cards.NoteInfo)
	case o.Note != "":
		return j.hub.Done(o.Note)
	case o.Made != "":
		return j.hub.Done(lang.T("Done. The %s is %s.", o.MadeWhat, o.Made))
	}
	return j.hub.Done(lang.T("%s is done.", j.title))
}

// lines returns the page's lines at the width: the lines drawn before, then the job's new output drawn after them. Dropped output leaves
// the front of the lines with its rows and the rest stays as drawn, so a job with thousands of output lines costs only each new line's
// rows, and the page never draws all its lines again.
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
		// lost counts the rows that leave the top, so a page that does not follow its end keeps the same lines visible
		lost := d.head + cut
		kept, counts := d.lines[d.head+cut:], d.counts[gone:]
		note := j.letGo(t)
		lines := make([]string, 0, len(note)+len(kept)+1)
		lines = append(lines, note...)
		d.head, d.rows, d.dropped = len(lines), d.rows-gone, j.dropped
		if d.rows > 0 {
			// The output that now comes first is drawn as the first, so a step loses the gap that set it apart from the output before it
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

// letGo returns the rows above the job's output that say how much of the earliest output the page dropped, set space.Gap blank rows
// apart. It returns none while nothing was dropped.
func (j *job) letGo(t theme.Theme) []string {
	if j.dropped == 0 {
		return nil
	}
	said := lang.N(j.dropped, "%s earlier line no longer shown.", "%s earlier lines no longer shown.", lang.Window().Number(j.dropped))
	return append([]string{render.Dim(said, t)}, make([]string, space.Gap)...)
}

// rowsOf returns the rows for one thing the job said at the width, styled by its tone. A step is set space.Gap blank rows apart from what
// came before it unless it comes first.
func rowsOf(s said, first bool, w int, t theme.Theme) []string {
	switch {
	case s.table != nil:
		return strings.Split(render.Table(s.table.columns, s.table.rows, w, t), "\n")
	case s.markdown:
		return jobMarkdown.Lines(s.text, w, t)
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

// toned returns text styled for its tone, with the theme's mark before a good, bad or warning line, after the text's own indent.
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

// jobOutput is a job's Output, which passes the output to the job's page.
type jobOutput struct {
	job *job
}

// Line adds each line of text in its tone.
func (o *jobOutput) Line(text string, tone Tone) {
	for line := range strings.SplitSeq(strings.TrimRight(text, "\n"), "\n") {
		o.job.tell(&said{text: strings.TrimRight(line, "\r"), tone: tone}, "")
	}
}

// Status shows what the job does now in the hub's foot.
func (o *jobOutput) Status(text string) { o.job.tell(nil, text) }

// Table adds a table of rows under their column titles.
func (o *jobOutput) Table(columns []render.Column, rows [][]string) {
	o.job.tell(&said{table: &table{columns: slices.Clone(columns), rows: slices.Clone(rows)}}, "")
}

// Markdown adds markdown text, and nothing for blank text.
func (o *jobOutput) Markdown(text string) {
	if text = strings.TrimSpace(text); text != "" {
		o.job.tell(&said{text: text, markdown: true}, "")
	}
}

// Facts adds the labeled values that have a value, and nothing when no value is set.
func (o *jobOutput) Facts(facts []render.Fact) {
	shown := slices.DeleteFunc(slices.Clone(facts), func(f render.Fact) bool { return strings.TrimSpace(f.Value) == "" })
	if len(shown) > 0 {
		o.job.tell(&said{facts: shown}, "")
	}
}
