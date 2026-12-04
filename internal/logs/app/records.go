package app

import (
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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Most records a view keeps, the oldest dropped as newer ones come
const recordsKept = 5000

// Levels the level key steps through, every record first
var stepped = []string{"", "info", "warn", "error"}

// Pause before a follow whose stream broke starts again, such as when the server restarts, doubled each time to the most
const (
	followPause     = time.Second
	followPauseMost = 30 * time.Second
)

// The records of one log, the newest last, read again as the filter changes and followed as the log grows
type records struct {
	kit     *tui.Kit
	service logsv1connect.LogsServiceClient
	profile string
	hub     *cards.Hub
	list    *cards.List
	while   func() context.Context
	// The log read, the filter, how many records and whether its older files are read too, as the last read came to them
	file   *logsv1.File
	filter *logsv1.Filter
	count  int32
	older  bool
	// Records shown, the newest last, whether more pass before them, and where the follow is in each file of the log
	rows    []*logsv1.Record
	cut     bool
	offsets []int64
	// Stops the follow going on, and whether the user paused it
	stop   context.CancelFunc
	paused bool
	// Count of the reads asked, so one a later one replaced is dropped, and the read going on
	asks    int
	reading bool
	err     error
	// Cells as last made, and the count of the changes of the rows they were made for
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
		Columns: []render.Column{{}, {}, {Max: 18}, {Flex: 1}},
		Yield:   []int{2, 0},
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
			return detail(r.rows[i], r.kit.Env.Theme)
		},
		Intro:  r.intro,
		Status: r.status,
		Banner: func() string {
			if r.err != nil {
				return render.Bad(tui.Reason(r.err), r.kit.Env.Theme)
			}
			return ""
		},
		Empty: func() string {
			switch {
			case r.reading:
				return cards.Loading
			case r.err != nil:
				return tui.Reason(r.err)
			case r.file.GetWritten() == nil:
				return "This log is empty. New records appear here."
			}
			return "No record matches the filter. New matches appear here."
		},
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
					Help: "Records that hold every word, in any case, read from the whole log. Nothing for every record."}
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
					return r.hub.Done("Paused. New records show once you follow the log again.")
				}
				r.follow()
				return nil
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

// Reads the log again under the filter, as many records as the last read and its older files as the view says
func (r *records) again(filter *logsv1.Filter) tea.Cmd {
	return r.read(&logsv1.ReadRequest{Profile: r.profile, File: r.file.GetName(), Filter: filter, Count: r.count, Older: r.older})
}

// The filter of the last read, to change for the next
func (r *records) filtered() *logsv1.Filter {
	return &logsv1.Filter{Level: r.filter.GetLevel(), Component: r.filter.GetComponent(), Session: r.filter.GetSession(),
		Since: r.filter.GetSince(), Search: r.filter.GetSearch()}
}

// Reads the records the request asks for, the follow going on stopped and started again once they came. The rows of the last read stay
// until these come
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
				return r.hub.Fail(tui.Reason(err))
			}
			r.err = nil
			r.file, r.filter, r.count, r.older = read.GetFile(), read.GetFilter(), read.GetCount(), read.GetOlder()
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

// Follows the log from where the last read left it, the records written that pass the filter added as they come, the oldest dropped past
// what a view keeps. A stream that breaks starts again from where it was after a pause. The follow ends with the view or the next read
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

// Stops the follow going on
func (r *records) halt() {
	if r.stop != nil {
		r.stop()
		r.stop = nil
	}
}

// Adds records written since, the oldest dropped past what a view keeps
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

// Cells of the records, made again only once the rows changed: when, the level in its color, the part and the message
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
		message, _, _ = strings.Cut(message, "\n")
		cells[i] = []string{render.Dim(when, t), weighed(record.GetLevel(), t), render.Dim(record.GetComponent(), t), message}
	}
	r.cells, r.made = cells, r.gen
	return cells
}

// A level in the color of its weight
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

// Lines under the rows about the record in hand: what it says whole and its fields
func detail(record *logsv1.Record, t theme.Theme) []string {
	var lines []string
	if record.GetTime() != nil {
		lines = append(lines, render.Dim(record.GetTime().AsTime().Local().Format(time.DateTime)+" "+record.GetLevel(), t))
	}
	if message := record.GetMessage(); message != "" {
		lines = append(lines, strings.Split(message, "\n")...)
	} else {
		lines = append(lines, strings.Split(record.GetText(), "\n")...)
	}
	for _, field := range record.GetFields() {
		lines = append(lines, render.Dim(field.GetName()+":", t)+" "+field.GetValue())
	}
	for _, said := range [][2]string{{"session", record.GetSession()}, {"profile", record.GetProfile()}, {"from", record.GetCaller()}} {
		if said[1] != "" {
			lines = append(lines, render.Dim(said[0]+":", t)+" "+said[1])
		}
	}
	return lines
}

// Opens a record whole on a page of its own: what it says, its fields, and its lines as the file holds them
func (r *records) whole(record *logsv1.Record) tea.Cmd {
	t := r.kit.Env.Theme
	page := cards.NewPage(r.kit.Env, cards.PageSpec{
		Title: r.file.GetTitle(),
		Key:   Screen + ".record",
		Lines: func(w int) []string {
			var lines []string
			for _, line := range detail(record, t) {
				lines = append(lines, strings.Split(render.Wrap(line, max(w, 1)), "\n")...)
			}
			lines = append(lines, "", render.Cool("As the log holds it:", t))
			return append(lines, strings.Split(render.Wrap(record.GetText(), max(w, 1)), "\n")...)
		},
	})
	return r.hub.Push(page)
}

// Lets the user pick one of the values the records shown hold, and reads the log again for it. While one is picked the empty key takes
// it off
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

// Lines above the rows: which log, where it is, and what of it shows
func (r *records) intro() []string {
	if r.file == nil {
		return nil
	}
	t := r.kit.Env.Theme
	said := r.file.GetTitle()
	if r.older {
		said += " and the files it turned over to"
	}
	var narrowed []string
	if level := r.filter.GetLevel(); level != "" {
		narrowed = append(narrowed, level+" and up")
	}
	if part := r.filter.GetComponent(); part != "" {
		narrowed = append(narrowed, "of "+part)
	}
	if session := r.filter.GetSession(); session != "" {
		narrowed = append(narrowed, "of the session "+session)
	}
	if since := r.filter.GetSince(); since != "" {
		narrowed = append(narrowed, "since "+since)
	}
	if search := r.filter.GetSearch(); search != "" {
		narrowed = append(narrowed, "holding "+search)
	}
	if len(narrowed) > 0 {
		said += ": the records " + strings.Join(narrowed, ", ")
	}
	return []string{said, render.Dim(strings.Join(r.file.GetPaths(), ", "), t)}
}

// Trailer of the frame: whether the log is followed, how many records show, and whether more pass before them
func (r *records) status() string {
	shown := strs.Count(len(r.rows), "record")
	if r.cut {
		shown = "the last " + shown
	}
	if r.paused {
		return "Paused · " + shown
	}
	return "Following · " + shown
}
