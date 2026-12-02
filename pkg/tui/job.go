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
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keys of the page of a job
const JobContext = "job"

const (
	// What a job page keeps of what the job said, and how much of the oldest it lets go of at once past that, so it lets go seldom
	jobKept = 4000
	jobDrop = 1000
	// Least time between two draws of what a job said, so a job that says much draws once a frame however fast it talks
	jobFrame = time.Second / 30
)

// Registers the keys of job pages with the keymap of the app
func registerJobKeys(km *keys.Map) error {
	if keys.ContextDocs[JobContext] == "" {
		if err := keys.AddContext(JobContext, "the page of a job"); err != nil {
			return err
		}
	}
	km.Register(keys.Action{ID: "job.copy", Context: JobContext, Label: "copy", Doc: "Copy what the job made, such as a path", Default: []string{"c"}})
	km.Register(keys.Action{ID: "job.next", Context: JobContext, Label: "continue", Doc: "Go on with what the job offers once it ended, such as installing what it read",
		Default: []string{"enter"}})
	return nil
}

// How a line of a job's output reads, which the page colors it by
type Tone int

const (
	TonePlain Tone = iota
	// The heading of a step, set apart from the lines before it
	ToneStep
	ToneGood
	ToneWarn
	ToneBad
	// Said by the way, such as where a file is
	ToneDim
	// Set apart for the person to read, such as what the job leads with
	ToneNote
)

// Where a job tells the person what it does
type Output interface {
	// A line of what happened, in its tone
	Line(text string, tone Tone)
	// What goes on now, shown under the lines with a spinner until the next
	Status(text string)
	// Rows under the titles of their columns, drawn as a table at the width of the page
	Table(columns []render.Column, rows [][]string)
	// Text written in markdown, such as a file the job read, drawn formatted at the width of the page
	Markdown(text string)
}

// Renderer of the markdown jobs say, kept per theme and width across every job page
var jobMarkdown = render.NewMarkdown()

// How a job ended
type Outcome struct {
	// A failure the job did not say as a line
	Err error
	// Ended with problems it said as lines
	Problems bool
	// Something the job made that the person may copy, such as a path, said on the last line
	Made, MadeWhat string
	// What the job says of how it ended, in place of the usual words: the last line, and the note of the hub once the page closed
	Note string
	// The note tells how to go on rather than that the job went well, such as what to do by hand that the job could not
	Info bool
	// Builds, on the UI loop, what takes the place of the page once the job ended while the page shows, such as a list of what the job
	// came to; nil keeps the page
	Result func() wm.Card
	// What the page offers once the job ended, nil for nothing
	Next *Next
}

// What the page of a job offers once the job ended, such as installing what it read: the word on its key, a question asked along the
// bottom of the page first when there is one, and what it runs on the UI loop, once
type Next struct {
	Label    string
	Question *cards.Question
	Run      func() tea.Cmd
}

// Reads the stream of a job to its end, each event handed to take with the outcome to fill in. A service ends a stream once it said
// everything, so its end is the job done as take found it, and a failure to read is the job's failure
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

// Runs a job on a page pushed over the hub that shows what it says as it comes, carried on to its end when the page is closed. How it
// ended is the last line while the page shows, and the note of the hub once the page closed. ended runs on the UI loop once the job is
// over, such as to read a list again
func (k *Kit) Job(hub *cards.Hub, title string, run func(out Output) Outcome, ended func() tea.Cmd) tea.Cmd {
	j := &job{kit: k, hub: hub, title: title, start: time.Now()}
	j.page = cards.NewPage(k.Env, cards.PageSpec{
		Title:   title,
		Key:     "job",
		Follow:  true,
		Fitted:  true,
		Context: JobContext,
		Lines:   j.lines,
		Frame: func() (int, bool) {
			if j.over {
				return -1, false
			}
			return j.spin(), true
		},
		Hints: func(*cards.Page) []wm.Hint {
			hints := []wm.Hint{}
			if next := j.outcome.Next; next != nil {
				hints = append(hints, wm.Hint{Action: "job.next", Label: next.Label})
			}
			if j.outcome.Made != "" {
				hints = append(hints, wm.Hint{Action: "job.copy"})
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
			if j.over && !j.replaced {
				return j.note()
			}
			return nil
		},
	})
	go func() {
		result := run(&jobOutput{job: j})
		k.Apply(func() tea.Cmd { return j.finish(result, ended) })
	}()
	return hub.Push(j.page)
}

// One thing a job said: a line in its tone, text in markdown, or a table
type said struct {
	text     string
	tone     Tone
	markdown bool
	table    *table
}

type table struct {
	columns []render.Column
	rows    [][]string
}

// A job on its page
type job struct {
	kit   *Kit
	hub   *cards.Hub
	title string
	page  *cards.Page
	start time.Time

	// What the job said that the page has not taken yet, and what it says goes on now, written by the job as it runs
	mu      sync.Mutex
	waiting []said
	status  string
	told    bool
	queued  bool

	// What the page shows, on the UI loop: what the job said, how much of its oldest was let go of, and what goes on now
	said    []said
	dropped int
	now     string
	over    bool
	closed  bool
	outcome Outcome
	// The page gave way to what the job came to, which says how it went in its place
	replaced bool

	// Lines last drawn with the look and width they were drawn at: a note of what was let go of, the rows of each thing said with how many
	// rows each took, and the rows under them of what goes on now
	drawn struct {
		look    theme.ID
		width   int
		dropped int
		lines   []string
		counts  []int
		rows    int
		head    int
		tail    int
	}
	// Rows of what goes on now as last styled, with the spinner frame, the words and the look they were styled for
	spun struct {
		ok    bool
		frame int
		now   string
		look  theme.ID
		rows  []string
	}
}

// Frame of the spinner now
func (j *job) spin() int { return cards.SpinFrame(j.start) }

// Keeps what the job said for the page, which takes it at most once a frame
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

// Takes what the job said since the page last took it, letting go of the oldest past what the page keeps
func (j *job) take() tea.Cmd {
	j.mu.Lock()
	waiting, status, told := j.waiting, j.status, j.told
	j.waiting, j.told, j.queued = nil, false, false
	j.mu.Unlock()
	j.said = append(j.said, waiting...)
	if told {
		j.now = status
	}
	// A burst of more than a drop past what the page keeps lets go of as many drops as it takes
	if len(j.said) > jobKept {
		gone := (len(j.said) - jobKept + jobDrop - 1) / jobDrop * jobDrop
		j.said = slices.Clone(j.said[gone:])
		j.dropped += gone
	}
	return nil
}

// Ends the job: what it said last, then how it went, and once the page closed the note of the hub
func (j *job) finish(result Outcome, ended func() tea.Cmd) tea.Cmd {
	j.take()
	j.over, j.outcome, j.now = true, result, ""
	end := func(text string, tone Tone) { j.said = append(j.said, said{}, said{text: text, tone: tone}) }
	switch {
	case result.Err != nil && j.kit.Env.Ctx.Err() == nil:
		end(Reason(result.Err), ToneBad)
	case result.Err != nil:
		return nil
	case result.Problems && result.Note != "":
		end(result.Note, ToneBad)
	case result.Problems:
		end(lang.T("Done, with the problems above."), ToneWarn)
	case result.Note != "" && result.Info:
		end(result.Note, TonePlain)
	case result.Note != "":
		end(result.Note, ToneGood)
	case result.Made != "":
		end(lang.T("Done. The %s is %s.", result.MadeWhat, result.Made), ToneGood)
	default:
		end(lang.T("Done."), ToneGood)
	}
	var then tea.Cmd
	if ended != nil {
		then = ended()
	}
	switch {
	case j.closed:
		return tea.Batch(j.note(), then)
	case result.Result != nil && j.hub.Top() == j.page:
		j.replaced = true
		return tea.Batch(j.hub.Swap(result.Result()), then)
	}
	return then
}

// Note of the hub saying how the job went, once its page closed
func (j *job) note() tea.Cmd {
	switch {
	case j.outcome.Err != nil:
		return j.hub.Fail(Reason(j.outcome.Err))
	case j.outcome.Problems && j.outcome.Note != "":
		return j.hub.Fail(j.outcome.Note)
	case j.outcome.Problems:
		return j.hub.Fail(lang.T("%s ended with problems. Run it again to read them.", j.title))
	case j.outcome.Note != "" && j.outcome.Info:
		return j.hub.Say(j.outcome.Note, cards.NoteInfo)
	case j.outcome.Note != "":
		return j.hub.Done(j.outcome.Note)
	}
	return j.hub.Done(lang.T("%s is done.", j.title))
}

// Lines of the page at the width: what was drawn before kept, only what the job said since drawn, and what goes on now under them. What the
// page lets go of leaves the front of the lines with the rows it took, the rest kept as drawn, so a job that says thousands of lines costs
// the rows of each new line and never a drawing of all of them again
func (j *job) lines(w int) []string {
	t := j.kit.Env.Theme
	d := &j.drawn
	gone := j.dropped - d.dropped
	switch {
	case d.look != t.ID() || d.width != w || gone < 0 || gone > d.rows:
		d.look, d.width, d.dropped, d.lines, d.counts, d.rows, d.head, d.tail = t.ID(), w, j.dropped, nil, nil, 0, 0, 0
		d.lines = append(d.lines, j.letGo(t)...)
		d.head = len(d.lines)
	case gone > 0:
		cut := 0
		for _, n := range d.counts[:gone] {
			cut += n
		}
		kept, counts := d.lines[d.head+cut:len(d.lines)-d.tail], d.counts[gone:]
		note := j.letGo(t)
		lines := make([]string, 0, len(note)+len(kept)+1)
		lines = append(lines, note...)
		d.head, d.rows, d.dropped, d.tail = len(lines), d.rows-gone, j.dropped, 0
		if d.rows > 0 {
			// What now comes first is drawn as the first, a step losing the blank row that set it apart from what came before it
			first := rowsOf(j.said[0], true, w, t)
			lines = append(append(lines, first...), kept[counts[0]:]...)
			counts[0] = len(first)
		}
		d.lines, d.counts = lines, counts
	}
	d.lines = d.lines[:len(d.lines)-d.tail]
	for ; d.rows < len(j.said); d.rows++ {
		rows := rowsOf(j.said[d.rows], len(d.lines) == d.head, w, t)
		d.lines = append(d.lines, rows...)
		d.counts = append(d.counts, len(rows))
	}
	tail := j.going(t)
	d.lines = append(d.lines, tail...)
	d.tail = len(tail)
	return d.lines
}

// Rows over what the job said that tell how much of its oldest the page let go of, none while it let go of nothing
func (j *job) letGo(t theme.Theme) []string {
	if j.dropped == 0 {
		return nil
	}
	said := lang.N(j.dropped, "%s earlier line no longer shown.", "%s earlier lines no longer shown.", lang.Window().Number(j.dropped))
	return []string{render.Dim(said, t), ""}
}

// Rows under what the job said while it runs: what goes on now beside the spinner, styled again only when the spinner moved on, the words
// changed or the look did
func (j *job) going(t theme.Theme) []string {
	if j.over {
		return nil
	}
	now := j.now
	if now == "" && len(j.said) == 0 {
		now = lang.T("Starting")
	}
	g := &j.spun
	if frame := j.spin(); !g.ok || g.frame != frame || g.now != now || g.look != t.ID() {
		spinner := render.Cool(render.Spinner(frame, t), t)
		row := spinner
		if now != "" {
			row += " " + render.Dim(now, t)
		}
		g.ok, g.frame, g.now, g.look, g.rows = true, frame, now, t.ID(), []string{row}
	}
	return g.rows
}

// Rows of one thing the job said at the width, in the look of its tone: a step set apart from what came before it unless it comes first
func rowsOf(s said, first bool, w int, t theme.Theme) []string {
	switch {
	case s.table != nil:
		return strings.Split(render.Table(s.table.columns, s.table.rows, w, t), "\n")
	case s.markdown:
		return strings.Split(strings.Trim(jobMarkdown.Render(s.text, w, t), "\n"), "\n")
	}
	var out []string
	if s.tone == ToneStep && !first {
		out = append(out, "")
	}
	if s.text == "" {
		return append(out, "")
	}
	return append(out, strings.Split(render.Wrap(toned(s.text, s.tone, t), w), "\n")...)
}

// Text in the look of its tone: a mark of the theme before what went well, went wrong or warns, kept after the text's own indent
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

type jobOutput struct {
	job *job
}

func (o *jobOutput) Line(text string, tone Tone) {
	for line := range strings.SplitSeq(strings.TrimRight(text, "\n"), "\n") {
		o.job.tell(&said{text: strings.TrimRight(line, "\r"), tone: tone}, "")
	}
}

func (o *jobOutput) Status(text string) { o.job.tell(nil, text) }

func (o *jobOutput) Table(columns []render.Column, rows [][]string) {
	o.job.tell(&said{table: &table{columns: slices.Clone(columns), rows: slices.Clone(rows)}}, "")
}

func (o *jobOutput) Markdown(text string) {
	if text = strings.TrimSpace(text); text != "" {
		o.job.tell(&said{text: text, markdown: true}, "")
	}
}
