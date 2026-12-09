package app

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	logsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/logs/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/logs/v1/logsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// recordsKept is the maximum number of records a view keeps. The view drops the oldest records when newer records arrive
const recordsKept = 5000

// Levels the level key steps through, every record first
var stepped = []string{"", "info", "warn", "error"}

// followPause is the first wait before a broken follow stream starts again, for example after a server restart. Each retry doubles the
// wait, up to followPauseMost
const (
	followPause     = time.Second
	followPauseMost = 30 * time.Second
)

// records shows the records from one log, oldest first. It reads the log again when the filter changes and follows the log while it grows
type records struct {
	kit     *tui.Kit
	service logsv1connect.LogsServiceClient
	profile string
	hub     *cards.Hub
	list    *cards.List
	while   func() context.Context
	// The last read response sets the log file, the filter, the record count and whether older files are read too
	file   *logsv1.File
	filter *logsv1.Filter
	count  int32
	older  bool
	// The shown records, oldest first, whether more matching records come before them, and the follow offset in each log file
	rows    []*logsv1.Record
	cut     bool
	offsets []int64
	// stop cancels the active follow, and paused reports whether the user paused the follow
	stop   context.CancelFunc
	paused bool
	// asks counts read requests so that a read replaced by a later read is dropped. reading reports whether a read is active, and err is
	// the last read error
	asks    int
	reading bool
	err     error
	// gen counts row changes, made records the gen value at the last cell build, and cells caches the cells from that build
	gen   int
	made  int
	cells [][]string
}

func (r *records) open(request *logsv1.ReadRequest) tea.Cmd {
	t := r.kit.Env.Theme
	r.list = cards.NewList(r.kit.Env, cards.ListSpec{
		Title:   "Log",
		Glyph:   t.Glyphs.Output,
		Key:     Screen + ".records",
		Context: cards.HubContext,
		Shared:  []string{recordsContext},
		Primary: "hub.use",
		Follow:  true,
		Columns: []render.Column{{}, {}, {Rank: -1}, {Flex: 1, Rank: render.Stays}},
		Rows:    r.table,
		Words: func(i int) string {
			if i < 0 || i >= len(r.rows) {
				return ""
			}
			return r.rows[i].GetText()
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(r.rows) {
				return nil
			}
			return recordLines(r.rows[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(r.rows) {
				return nil
			}
			return append(recordFacts(r.rows[i]), render.Fact{Label: "Files", Value: strings.Join(r.file.GetPaths(), ", ")})
		},
		// The filter and the follow sit in the frame's trailer and the log's name in the title, so no row moves when they change
		Status: r.status,
		Empty:  func() string { return tui.Waiting(!r.reading, r.err, "No records yet.") },
		Free: map[string]bool{"logs.level": true, "logs.part": true, "logs.session": true, "logs.since": true, "logs.search": true,
			"logs.older": true, "logs.follow": true, "logs.clear": true, "logs.copy": true, "hub.refresh": true},
		Hints: func(*cards.List, int) []wm.Hint {
			follow := "pause"
			if r.paused {
				follow = "follow"
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "logs.level", Label: "level"}, {Action: "logs.part", Label: "part"},
				{Action: "logs.session", Label: "session"}, {Action: "logs.since", Label: "since"}, {Action: "logs.search", Label: "search"},
				{Action: "logs.follow", Label: follow}, {Action: "logs.copy", Label: "copy"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(r.rows) {
					return nil
				}
				return r.whole(r.rows[i])
			},
			"logs.level": func(*cards.List, int) tea.Cmd {
				filter := r.filtered()
				filter.Level = stepped[(slices.Index(stepped, filter.GetLevel())+1)%len(stepped)]
				return r.again(filter)
			},
			"logs.part": func(*cards.List, int) tea.Cmd {
				return r.pick("Part of icebath", r.filter.GetComponent(), func(record *logsv1.Record) string {
					return record.GetComponent()
				}, func(filter *logsv1.Filter, part string) { filter.Component = part })
			},
			"logs.session": func(*cards.List, int) tea.Cmd {
				return r.pick("Session", r.filter.GetSession(), func(record *logsv1.Record) string {
					return record.GetSession()
				}, func(filter *logsv1.Filter, session string) { filter.Session = session })
			},
			"logs.since": func(*cards.List, int) tea.Cmd {
				field := cards.Field{Label: "Since", Value: r.filter.GetSince(), Select: true,
					Help: "A length of time back, a day, or a time."}
				return r.kit.AskAny(r.hub, "Records since", field, "Read", func(since string) tea.Cmd {
					filter := r.filtered()
					filter.Since = strings.TrimSpace(since)
					return r.again(filter)
				})
			},
			"logs.search": func(*cards.List, int) tea.Cmd {
				field := cards.Field{Label: "Words", Value: r.filter.GetSearch(), Select: true,
					Help: "Shows the records that have every word, in any case. The search reads the whole log. Leave it empty to show every record."}
				return r.kit.AskAny(r.hub, "Search the log", field, "Search", func(words string) tea.Cmd {
					filter := r.filtered()
					filter.Search = strings.TrimSpace(words)
					return r.again(filter)
				})
			},
			"logs.older": func(*cards.List, int) tea.Cmd {
				r.older = !r.older
				return r.again(r.filtered())
			},
			"logs.follow": func(*cards.List, int) tea.Cmd {
				r.paused = !r.paused
				if r.paused {
					r.halt()
					return r.hub.Done("Paused the log.")
				}
				r.follow()
				return r.hub.Done("Following the log again.")
			},
			"logs.clear": func(*cards.List, int) tea.Cmd {
				r.older = false
				return r.again(&logsv1.Filter{})
			},
			"logs.copy": func(*cards.List, int) tea.Cmd {
				if len(r.rows) == 0 {
					return nil
				}
				lines := make([]string, len(r.rows))
				for i, record := range r.rows {
					lines[i] = record.GetLine()
				}
				return tea.Batch(clip.Copy(strings.Join(lines, "\n")+"\n"), r.hub.Done("Copied "+strs.Count(len(lines), "record")+"."))
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return r.again(r.filtered()) },
		},
	})
	r.list.ToggleDetail()
	return tea.Batch(r.hub.Push(r.list), r.read(request))
}

// again reads the log once more with filter, the record count from the last read and the older files switch from the view
func (r *records) again(filter *logsv1.Filter) tea.Cmd {
	return r.read(&logsv1.ReadRequest{Profile: r.profile, File: r.file.GetName(), Filter: filter, Count: r.count, Older: r.older})
}

// filtered returns a copy of the last read's filter for the next read to change
func (r *records) filtered() *logsv1.Filter {
	return &logsv1.Filter{Level: r.filter.GetLevel(), Component: r.filter.GetComponent(), Session: r.filter.GetSession(),
		Since: r.filter.GetSince(), Search: r.filter.GetSearch()}
}

// read reads the requested records, stopping the current follow and starting it again when they arrive. The last read's rows stay until
// then.
func (r *records) read(request *logsv1.ReadRequest) tea.Cmd {
	r.halt()
	r.asks++
	at := r.asks
	r.reading = true
	r.hub.Busy("Reading the log...")
	ctx := r.while()
	return tui.AsyncTo(r.list, func() func() tea.Cmd {
		read, err := r.service.Read(ctx, request)
		return func() tea.Cmd {
			if at != r.asks || ctx.Err() != nil {
				return nil
			}
			r.reading = false
			r.hub.Quiet()
			if err != nil {
				r.err = err
				r.list.Refresh()
				return r.hub.Fail(lang.Reason(err))
			}
			r.err = nil
			r.file, r.filter, r.count, r.older = read.GetFile(), read.GetFilter(), read.GetCount(), read.GetOlder()
			r.list.Retitle(r.file.GetTitle())
			r.rows, r.cut, r.offsets = read.GetRecords(), read.GetCut(), read.GetOffsets()
			r.gen++
			r.list.Refresh()
			if len(r.rows) > 0 {
				r.list.Select(len(r.rows) - 1)
			}
			if !r.paused {
				r.follow()
			}
			return nil
		}
	})
}

// follow follows the log from the last read's offsets. It adds each new record that passes the filter and drops the oldest records beyond
// recordsKept. A broken stream starts again from its offsets after a pause. The follow ends with the view or the next read
func (r *records) follow() {
	r.halt()
	ctx, stop := context.WithCancel(r.while())
	r.stop = stop
	request := &logsv1.FollowRequest{Profile: r.profile, File: r.file.GetName(), Filter: r.filter, Offsets: slices.Clone(r.offsets)}
	go func() {
		pause := followPause
		for ctx.Err() == nil {
			stream, err := r.service.Follow(ctx, request)
			if err == nil {
				for {
					var got *logsv1.FollowResponse
					if got, err = stream.Receive(); err != nil {
						break
					}
					pause = followPause
					request.Offsets = got.GetOffsets()
					r.kit.ApplyTo(r.list, func() tea.Cmd {
						if ctx.Err() != nil {
							return nil
						}
						r.offsets = got.GetOffsets()
						r.add(got.GetRecords())
						return nil
					})
				}
				stream.Close()
			}
			if ctx.Err() != nil || connect.CodeOf(err) == connect.CodeNotFound || connect.CodeOf(err) == connect.CodeInvalidArgument {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(pause):
			}
			pause = min(2*pause, followPauseMost)
		}
	}()
}

// halt stops the active follow
func (r *records) halt() {
	if r.stop != nil {
		r.stop()
		r.stop = nil
	}
}

// add appends newly written records and drops the oldest records beyond recordsKept
func (r *records) add(more []*logsv1.Record) {
	if len(more) == 0 {
		return
	}
	r.rows = append(slices.Clip(r.rows), more...)
	if len(r.rows) > recordsKept {
		r.rows, r.cut = r.rows[len(r.rows)-recordsKept:], true
	}
	r.gen++
	r.list.Refresh()
}

// table returns the records' cells, made again only when the rows changed: the time, the colored level, the component and the whole
// message.
func (r *records) table() [][]string {
	if r.made == r.gen && r.cells != nil {
		return r.cells
	}
	t := r.kit.Env.Theme
	today := time.Now().Format(time.DateOnly)
	cells := make([][]string, len(r.rows))
	for i, record := range r.rows {
		when := ""
		if record.GetTime() != nil {
			at := record.GetTime().AsTime().Local()
			when = at.Format(time.TimeOnly)
			if at.Format(time.DateOnly) != today {
				when = at.Format("01-02 15:04")
			}
		}
		message := record.GetMessage()
		if message == "" {
			message = record.GetText()
		}
		message = strs.Line(message)
		cells[i] = []string{render.Dim(when, t), weighed(record.GetLevel(), t), render.Dim(record.GetComponent(), t), message}
	}
	r.cells, r.made = cells, r.gen
	return cells
}

// weighed returns a level colored by its severity.
func weighed(level string, t theme.Theme) string {
	switch level {
	case "error", "fatal", "panic":
		return render.Bad(level, t)
	case "warn":
		return render.Warm(level, t)
	case "debug", "trace":
		return render.Dim(level, t)
	}
	return level
}

// recordLines returns a record's message lines, or its raw text when it has no message.
func recordLines(record *logsv1.Record) []string {
	return strings.Split(render.Untab(cmp.Or(record.GetMessage(), record.GetText())), "\n")
}

// recordFacts returns a record's labeled values: its time and level, its fields, and its session, profile and caller.
func recordFacts(record *logsv1.Record) []render.Fact {
	when := ""
	if record.GetTime() != nil {
		when = record.GetTime().AsTime().Local().Format(time.DateTime)
	}
	facts := []render.Fact{{Label: "Time", Value: when}, {Label: "Level", Value: record.GetLevel()}}
	for _, field := range record.GetFields() {
		facts = append(facts, render.Fact{Label: field.GetName(), Value: field.GetValue()})
	}
	return append(facts, render.Fact{Label: "Session", Value: record.GetSession()}, render.Fact{Label: "Profile", Value: record.GetProfile()},
		render.Fact{Label: "From", Value: record.GetCaller()})
}

// whole opens a record in full on its own page: its message, its facts, and its raw text from the file.
func (r *records) whole(record *logsv1.Record) tea.Cmd {
	page := cards.NewPage(r.kit.Env, cards.PageSpec{
		Title: r.file.GetTitle(),
		Key:   Screen + ".record",
		Lines: func(w int) []string {
			t := r.kit.Env.Theme
			raw := strings.Split(render.Untab(record.GetText()), "\n")
			return render.Blocks(recordLines(record), render.Facts(recordFacts(record), w, t), render.Section("Raw record", raw, t))
		},
	})
	return r.hub.Push(page)
}

// pick lets the user pick a value from the shown records and reads the log again with that value. While a value is picked, the empty key
// clears it
func (r *records) pick(title, current string, of func(record *logsv1.Record) string, set func(filter *logsv1.Filter, value string)) tea.Cmd {
	var choices []tui.Choice
	var seen []string
	for _, record := range slices.Backward(r.rows) {
		if value := of(record); value != "" && !slices.Contains(seen, value) {
			seen = append(seen, value)
		}
	}
	if current != "" && !slices.Contains(seen, current) {
		seen = append(seen, current)
	}
	slices.Sort(seen)
	for _, value := range seen {
		choices = append(choices, tui.Choice{ID: value, Title: value})
	}
	if len(choices) == 0 {
		return r.hub.Say("Nothing to filter by.", cards.NoteInfo)
	}
	narrow := func(value string) tea.Cmd {
		filter := r.filtered()
		set(filter, value)
		return r.again(filter)
	}
	// While the filter holds a value, the empty key takes it off
	ask := tui.Ask{Empty: func() tea.Cmd { return narrow("") }}
	return r.kit.PickAsked(r.hub, ask, title, nil, "Show", choices, current, func(choice tui.Choice) tea.Cmd { return narrow(choice.ID) })
}

// status returns the frame's trailer: what the filter narrows the records to and whether older files are read, whether the log is followed,
// how many records show, and whether more pass before them.
func (r *records) status() string {
	var parts []string
	if level := r.filter.GetLevel(); level != "" {
		parts = append(parts, level+" and up")
	}
	if part := r.filter.GetComponent(); part != "" {
		parts = append(parts, part)
	}
	if session := r.filter.GetSession(); session != "" {
		parts = append(parts, "session "+session)
	}
	if since := r.filter.GetSince(); since != "" {
		parts = append(parts, "since "+since)
	}
	if search := r.filter.GetSearch(); search != "" {
		parts = append(parts, "with "+search)
	}
	if r.older {
		parts = append(parts, "older files")
	}
	shown := strs.Count(len(r.rows), "record")
	if r.cut {
		shown = "the last " + shown
	}
	follow := "Following"
	if r.paused {
		follow = "Paused"
	}
	return strings.Join(append(parts, follow, shown), " · ")
}
