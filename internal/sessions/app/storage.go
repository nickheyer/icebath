package app

import (
	"cmp"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionscli "github.com/nickheyer/icebath/v2/internal/sessions/cli"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Storage is the Session storage screen.
const Storage = "storage"

// The page headings for the job groups and the options
const (
	cleanGroup   = "Cleanup"
	saveGroup    = "Save"
	upkeepGroup  = "Upkeep"
	importGroup  = "Import"
	optionsGroup = "Options"
)

// rescueBatch is the default number of rows that a rescue saves at a time.
const rescueBatch = 1000

func storageScreen(service sessionsv1connect.SessionServiceClient, settings configv1connect.ConfigServiceClient) tui.Screen {
	return tui.Screen{
		ID:    Storage,
		Group: tui.GroupSessions,
		Order: 20,
		Title: "Session storage",
		Short: "Clean up, export, repair and import sessions",
		Slash: []string{"storage"},
		Usage: "[@profile]",
		Area:  sessionsconfig.Key,
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, job := profile.Split(argument)
			return (&storage{kit: kit, service: service, settings: settings, profile: name}).open(strings.TrimSpace(job))
		},
	}
}

// StorageDelete is the Session storage argument that opens the delete job over the page, like the "delete old" action in the
// sessions list.
const StorageDelete = "delete"

// storage is the Session storage page in the settings menu for one profile. It shows how much the store keeps and offers cleanup,
// export, store upkeep and repair, imports from other coding agents, and the session options. Every job on the page works on the
// sessions for that profile.
type storage struct {
	kit      *tui.Kit
	service  sessionsv1connect.SessionServiceClient
	settings configv1connect.ConfigServiceClient
	// profile is the profile for the page and every request. Empty selects the profile in use.
	profile string
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	stats   *sessionsv1.StatsResponse
	// importers lists the other agents with conversations that the server imports. The page reads them with the stats.
	importers []*sessionsv1.Importer
	loaded    bool
	err       error
	// jobs lists the job rows under their headings. The page builds them when it opens and again after it reads the importers.
	jobs []storageRow
	rows []storageRow
	// shown keeps the cells last passed to the list. The list gets the same slice again while the rows and their cells are unchanged.
	shown [][]string
	// Facts about the storage as last made, with the stats they were made of
	said struct {
		stats *sessionsv1.StatsResponse
		facts []render.Fact
	}
}

// storageRow is one page row: a job, an option or the advanced options row.
type storageRow struct {
	job      *job
	group    string
	setting  *configv1.Setting
	advanced bool
}

// Something a row does: its name, what it does and the word on its button
type job struct {
	title, about, verb string
	run                func(l *cards.List) tea.Cmd
}

// Opens the page, and over it the job the argument names, the delete job for StorageDelete
func (s *storage) open(job string) tea.Cmd {
	t := s.kit.Env.Theme
	title := "Session storage"
	if s.profile != "" {
		title += " · " + s.profile
	}
	s.list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Sessions,
		Key:     Storage,
		Context: cards.HubContext,
		Primary: "hub.use",
		// The storage totals sit in the frame's trailer and the rest under each job, so no row moves when the stats are read again
		Status:  s.status,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			rows := s.order()
			cells := make([][]string, len(rows))
			for i, r := range rows {
				cells[i] = s.cells(r)
			}
			s.shown, s.rows = same(rows, s.rows, cells, s.shown), rows
			return s.shown
		},
		Group: func(i int) string { return s.rows[i].group },
		Words: func(i int) string {
			if j := s.rows[i].job; j != nil {
				return j.about
			}
			return ""
		},
		Detail: func(i int) []string { return s.detail(s.rows[i]) },
		Facts: func(i int) []render.Fact {
			if s.rows[i].job != nil {
				return s.storeFacts()
			}
			return s.options.Facts(s.rows[i].setting)
		},
		Empty: func() string { return tui.Waiting(s.loaded, s.err, "") },
		Free:  map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(s.rows) {
				return nil
			}
			switch r := s.rows[i]; {
			case r.setting != nil:
				return s.options.Hints(r.setting)
			case r.job != nil:
				return []wm.Hint{{Action: "hub.use", Label: r.job.verb}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch r := s.rows[i]; {
				case r.job != nil:
					return r.job.run(l)
				case r.setting != nil:
					return s.options.Change(r.setting)
				}
				_, open, _ := s.options.OwnAdvanced(sessionsconfig.Key)
				return open()
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := s.rows[i].setting; setting != nil {
					return s.options.Reset(l, setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return s.read(true) },
		},
	})
	s.list.ToggleDetail()
	hub, cmd := s.kit.Show(Storage, s.list)
	s.hub = hub
	s.options = configapp.NewRows(s.kit, s.hub, s.settings, s.profile)
	s.options.Watch(s.list)
	s.jobs = s.jobRows()
	if job == StorageDelete {
		s.hub.Direct()
		return tea.Batch(cmd, s.read(true), s.bulk(true))
	}
	return tea.Batch(cmd, s.read(true))
}

// status returns the frame's trailer: how many sessions and messages the profile keeps, and the size of the database for every profile.
func (s *storage) status() string {
	if s.stats == nil {
		return ""
	}
	return strs.Count(int(s.stats.GetSessions()), "session") + " · " + strs.Count(int(s.stats.GetMessages()), "message") + " · " +
		strs.Size(float64(s.stats.GetBytes())) + " database"
}

// storeFacts returns the labeled values about the storage that each job row shows: where the sessions came from, and the database's file
// and journal mode. They are made once for each stats read.
func (s *storage) storeFacts() []render.Fact {
	if s.stats == nil {
		return nil
	}
	if s.said.stats == s.stats {
		return s.said.facts
	}
	var from []string
	for _, count := range s.stats.GetSources() {
		if count.GetSessions() > 0 {
			from = append(from, strs.Number(float64(count.GetSessions()))+" from "+cmp.Or(plain(count.GetSource()), "unknown places"))
		}
	}
	database := ""
	if path := s.stats.GetPath(); path != "" {
		database = plain(fsx.Tilde(path)) + ", " + journalName(plain(s.stats.GetJournalMode()))
	}
	s.said.stats, s.said.facts = s.stats, []render.Fact{{Label: "Sessions", Value: strs.Capital(strs.And(from))},
		{Label: "Database", Value: database}}
	return s.said.facts
}

// jobRows returns the job rows under their headings.
func (s *storage) jobRows() []storageRow {
	var rows []storageRow
	for _, group := range []struct {
		name string
		jobs []*job
	}{{cleanGroup, s.cleanJobs()}, {saveGroup, s.saveJobs()}, {upkeepGroup, s.upkeepJobs()}, {importGroup, s.importJobs()}} {
		for _, j := range group.jobs {
			rows = append(rows, storageRow{job: j, group: group.name})
		}
	}
	return rows
}

// order returns the page rows: the job rows first, then the option rows and the advanced options row.
func (s *storage) order() []storageRow {
	rows := slices.Clone(s.jobs)
	everyday, rare := s.options.Own(sessionsconfig.Key)
	_, _, apart := s.options.OwnAdvanced(sessionsconfig.Key)
	if !apart {
		everyday = append(everyday, rare...)
	}
	for _, setting := range everyday {
		rows = append(rows, storageRow{setting: setting, group: optionsGroup})
	}
	if apart {
		rows = append(rows, storageRow{advanced: true, group: optionsGroup})
	}
	return rows
}

func (s *storage) cells(r storageRow) []string {
	switch {
	case r.job != nil:
		return []string{r.job.title, "", r.job.about}
	case r.setting != nil:
		return s.options.Cells(r.setting)
	}
	cells, _, _ := s.options.OwnAdvanced(sessionsconfig.Key)
	return cells
}

func (s *storage) detail(r storageRow) []string {
	switch {
	case r.job != nil:
		return nil
	case r.setting != nil:
		return s.options.Detail(r.setting)
	}
	return nil
}

// load reads the stats, the importers and the options again after a job changed them.
func (s *storage) load() tea.Cmd { return s.read(false) }

// read reads the stats and the agents imported from, and the options. A read the user waits on, as the page opens or they ask for it
// again, shows a busy note in the foot until it is done. One that fails raises a toast with the reason.
func (s *storage) read(busy bool) tea.Cmd {
	note := 0
	if busy {
		note = s.hub.Busy("Reading session storage...")
	}
	reading := tui.Async(func() func() tea.Cmd {
		stats, err := s.service.Stats(s.kit.Env.Ctx, &sessionsv1.StatsRequest{Profile: s.profile})
		importers, importersErr := s.service.Importers(s.kit.Env.Ctx, &sessionsv1.ImportersRequest{Profile: s.profile})
		return func() tea.Cmd {
			s.loaded, s.err = true, err
			if err == nil {
				s.stats = stats
			}
			if importersErr == nil {
				s.importers = importers.GetImporters()
				s.jobs = s.jobRows()
			}
			s.list.Refresh()
			if busy {
				s.hub.Over(note)
			}
			if err != nil {
				// The jobs and options stay listed, and a toast says why the stats could not be read
				return s.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
	return tea.Batch(reading, s.options.Load(nil))
}

// same returns cells, or the earlier slice in was when the rows and their cells are unchanged. Getting the same slice back tells a list
// that nothing on screen changed, so the list skips filtering, measuring and pane requests for its rows.
func same[R comparable](rows, before []R, cells, was [][]string) [][]string {
	if was != nil && slices.Equal(rows, before) && slices.EqualFunc(cells, was, func(a, b []string) bool { return slices.Equal(a, b) }) {
		return was
	}
	return cells
}

func (s *storage) cleanJobs() []*job {
	return []*job{
		{title: "Delete", about: "Delete the sessions that match the conditions you name", verb: "choose",
			run: func(*cards.List) tea.Cmd { return s.bulk(true) }},
		{title: "Archive", about: "Hide the sessions that match the conditions you name from lists, keeping them whole", verb: "choose",
			run: func(*cards.List) tea.Cmd { return s.bulk(false) }},
		{title: "Free space", about: "Tidy the search index and compact the database, changing no session", verb: "free",
			run: func(*cards.List) tea.Cmd {
				return s.maintain("Freeing space", &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_OPTIMIZE})
			}},
		{title: "Clear tool markers", about: "Clear the bare bracketed markers some local models save as replies", verb: "clear",
			run: func(*cards.List) tea.Cmd { return s.markers() }},
		{title: "Fix skill titles", about: "Title again the sessions that opened with a skill, from what the user typed", verb: "find",
			run: func(*cards.List) tea.Cmd { return s.retitles() }},
	}
}

func (s *storage) upkeepJobs() []*job {
	return []*job{
		{title: "Check", about: "See whether the session database opens cleanly, changing nothing", verb: "check",
			run: func(*cards.List) tea.Cmd {
				return s.maintain("Checking", &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, CheckOnly: true})
			}},
		{title: "Repair", about: "Mend a damaged database so sessions show again", verb: "repair",
			run: func(*cards.List) tea.Cmd {
				return s.kit.PickFrom(s.hub, "Repair", []string{"Repair fixes damage in the session database and keeps every session."},
					"Repair", backups, "backup", func(choice tui.Choice) tea.Cmd {
						return s.maintain("Repairing", &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, Backup: choice.ID == "backup"})
					})
			}},
		{title: "Rebuild search", about: "Build the search index again in a smaller layout, mending a broken one", verb: "rebuild",
			run: func(*cards.List) tea.Cmd { return s.reindex() }},
		{title: "Rescue", about: "Copy what can be read from a damaged database into a new one", verb: "rescue",
			run: func(*cards.List) tea.Cmd { return s.rescue() }},
		{title: "Journal mode", about: "Switch how the database writes changes, with a write-ahead log or without", verb: "choose",
			run: func(*cards.List) tea.Cmd { return s.journal() }},
		{title: "Rebuild prompts", about: "Have sessions build their system prompt again, after you edit the files it is built from", verb: "choose",
			run: func(*cards.List) tea.Cmd { return s.refresh() }},
		{title: "Fix prompts", about: "Find system prompts missing what their tools need, and clear them", verb: "find",
			run: func(*cards.List) tea.Cmd { return s.prompts() }},
	}
}

// Runs a task on the store on a job page, then reads the page again. A task refused while other icebaths hold the store asks on its page
// whether to run anyway
func (s *storage) maintain(title string, request *sessionsv1.MaintainRequest) tea.Cmd {
	request.Profile = s.profile
	held := false
	return s.kit.Job(s.hub, title, func(out tui.Output) tui.Outcome {
		outcome, refused, _ := s.task(request, out)
		held = refused
		return outcome
	}, func() tea.Cmd {
		if held && !request.GetForce() {
			again := proto.Clone(request).(*sessionsv1.MaintainRequest)
			again.Force = true
			s.anyway(func() tea.Cmd { return s.maintain(title, again) })
		}
		return s.load()
	})
}

// anyway asks on the top view whether to continue while other icebaths hold the store, and calls then when the user confirms.
func (s *storage) anyway(then func() tea.Cmd) {
	question := cards.Question{Text: "Run anyway? Another icebath process writing to the database may pause until this finishes.",
		Verb: "Run"}
	if page, ok := s.hub.Top().(*cards.Page); ok {
		page.Confirm(question, then)
		return
	}
	s.list.Confirm(question, then)
}

// task runs a task on the store and writes each line to out in its tone. It returns the outcome, whether other icebaths holding the
// store refused the task, and whether the task found nothing to do. In that last case the outcome note reports what the task found.
func (s *storage) task(request *sessionsv1.MaintainRequest, out tui.Output) (tui.Outcome, bool, bool) {
	stream, err := s.service.Maintain(s.kit.Env.Ctx, request)
	if err != nil {
		return tui.Outcome{Err: err}, false, false
	}
	defer stream.Close()
	held, unneeded := false, false
	outcome := Through(stream.Receive, func(response *sessionsv1.MaintainResponse, outcome *tui.Outcome) {
		// A line from the store can quote a stored id, title or path, so it is made safe to draw first
		line := drawable(response.GetLine())
		switch {
		case response.GetFailed():
			held = response.GetHeld()
			outcome.Err = errors.New(line)
		case response.GetUnneeded():
			unneeded, outcome.Note = true, line
			if line != "" {
				out.Line(line, tui.ToneGood)
			}
		case line != "":
			out.Line(line, lineTone(response.GetTone()))
		}
	})
	return outcome, held, unneeded
}

// lines runs a task and gathers its lines for a question instead of showing them on a page. It also returns the outcome, whether other
// icebaths holding the store refused the task, and whether the task found nothing to do. In that last case the outcome note reports what
// the task found.
func (s *storage) lines(request *sessionsv1.MaintainRequest) ([]string, tui.Outcome, bool, bool) {
	var lines []string
	outcome, held, unneeded := s.task(request, gathered(func(line string) { lines = append(lines, line) }))
	return lines, outcome, held, unneeded
}

// Whether a task that changes the database copies it first
var backups = []tui.Choice{
	{ID: "backup", Title: "Back up first", Detail: "Copies the database beside it before anything changes"},
	{ID: "none", Title: "No backup", Detail: "Changes the database in place"},
}

// bulk asks which profile sessions to delete or archive, lists the matching sessions and asks again before it acts. Pinned sessions are
// never archived, so only a delete offers them. A delete or archive always skips a session that a live process runs, and the list
// reports how many sessions it skipped.
func (s *storage) bulk(prune bool) tea.Cmd {
	if !prune {
		return s.conditions(false, "14")
	}
	// A delete starts with the Session storage retention days, read as the value in use, so days written as ${NAME} resolve to the
	// variable value
	s.hub.Busy("Reading how long your sessions are kept...")
	return tui.Call(s.hub, func() (string, error) {
		return app.Used(s.kit.Env.Ctx, s.settings, sessionsconfig.RetentionDays, s.profile)
	}, func(value string) tea.Cmd {
		s.hub.Quiet()
		idle := "90"
		if days, ok := wholeDays(value); ok && days > 0 {
			idle = strconv.Itoa(days)
		}
		return s.conditions(true, idle)
	})
}

// wholeDays returns the whole days in a setting value that is a length of time counted in days. It returns false when the value is
// empty or not a length.
func wholeDays(value string) (int, bool) {
	var decoded any
	if yaml.Unmarshal([]byte(value), &decoded) != nil || decoded == nil {
		return 0, false
	}
	length, ok := config.Length(decoded, 24*time.Hour)
	return int(length / (24 * time.Hour)), ok
}

// conditions asks for the delete or archive conditions, then lists the matching sessions. The idle condition starts at idle.
func (s *storage) conditions(prune bool, idle string) tea.Cmd {
	verb := "Archive"
	if prune {
		verb = "Delete"
	}
	fields := conditions(idle)
	if prune {
		fields = append(fields,
			cards.Field{ID: "archived", Label: "Archived", Kind: cards.FieldBool, Value: "false", More: true, Help: "Delete archived sessions too."},
			cards.Field{ID: "pinned", Label: "Pinned", Kind: cards.FieldBool, Value: "false", More: true, Help: "Delete pinned sessions too."})
	}
	f := s.kit.Flow(s.hub, verb)
	return f.Ask("", fields, "Find", func(values map[string]string) tea.Cmd {
		filter, narrowed, err := s.filtered(values)
		if err != nil {
			return s.hub.Fail(lang.Reason(err))
		}
		filter.IncludeArchived, filter.IncludePinned = values["archived"] == "true", values["pinned"] == "true"
		if !prune && !narrowed {
			return s.hub.Fail("Add a condition besides Idle, so archiving can't match every session.")
		}
		return s.preview(f, filter, prune, verb)
	})
}

// Lists the sessions a delete or an archive would take, then asks before it goes ahead
func (s *storage) preview(f *tui.Flow, filter *sessionsv1.Filter, prune bool, verb string) tea.Cmd {
	s.hub.Busy("Finding sessions...")
	return tui.Async(func() func() tea.Cmd {
		var matches []*sessionsv1.Session
		var pinned, owned int32
		var err error
		if prune {
			var r *sessionsv1.PruneResponse
			if r, err = s.service.Prune(s.kit.Env.Ctx, &sessionsv1.PruneRequest{Filter: filter, DryRun: true}); err == nil {
				matches, pinned, owned = r.GetSessions(), r.GetPinned(), r.GetOwned()
			}
		} else {
			var r *sessionsv1.ArchiveResponse
			if r, err = s.service.Archive(s.kit.Env.Ctx, &sessionsv1.ArchiveRequest{Filter: filter, DryRun: true}); err == nil {
				matches, pinned, owned = r.GetSessions(), r.GetPinned(), r.GetOwned()
			}
		}
		return func() tea.Cmd {
			s.hub.Quiet()
			if err != nil {
				return s.hub.Fail(lang.Reason(err))
			}
			return f.Show(s.matches(f, filter, matches, pinned, owned, prune, verb))
		}
	})
}

// matches returns the view that lists the sessions for a delete or archive and asks before it acts. It builds one row per matching
// session once for each look and day, because a session from today shows its time and a session from another day shows its date.
func (s *storage) matches(f *tui.Flow, filter *sessionsv1.Filter, matches []*sessionsv1.Session, pinned, owned int32, prune bool, verb string) wm.Card {
	t := s.kit.Env.Theme
	var rows [][]string
	var look theme.ID
	day := -1
	intro := func() []string {
		var lines []string
		if len(matches) == 0 {
			lines = append(lines, "No session matches.")
		} else {
			lines = append(lines, strs.Count(len(matches), "session")+" match.")
		}
		if pinned > 0 && !filter.GetIncludePinned() {
			lines = append(lines, render.Dim(strs.Count(int(pinned), "pinned session")+" also match and stay, because they are pinned.", t))
		}
		if owned > 0 {
			lines = append(lines, render.Dim(strs.Count(int(owned), "session")+" also match and stay, because a terminal or the server runs them.", t))
		}
		return lines
	}
	return cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   strs.Count(len(matches), "session"),
		Key:     Storage + ":matches",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   intro,
		Columns: sessionColumns,
		Rows: func() [][]string {
			now, shown := dayOf(time.Now()), s.kit.Env.Theme
			if rows != nil && look == shown.ID() && day == now {
				return rows
			}
			rows, look, day = make([][]string, len(matches)), shown.ID(), now
			for i, m := range matches {
				rows[i] = sessionRow(m, shown)
			}
			return rows
		},
		Hints: func(*cards.List, int) []wm.Hint {
			if len(matches) == 0 {
				return []wm.Hint{}
			}
			return []wm.Hint{{Action: "hub.use", Label: strings.ToLower(verb)}}
		},
		Free: map[string]bool{"hub.use": true},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, _ int) tea.Cmd {
				if len(matches) == 0 {
					return nil
				}
				text := "Archive " + strs.Count(len(matches), "session") + "? You can bring them back."
				if prune {
					text = "Delete " + strs.Count(len(matches), "session") + "? Their history can't be brought back."
				}
				l.Confirm(cards.Question{Text: text, Verb: verb, Deletes: prune}, func() tea.Cmd { return s.apply(f, l, filter, matches, prune, false) })
				return nil
			},
		},
	})
}

// sessionColumns lays out a session list: the last use time, the session source and the title.
var sessionColumns = []render.Column{{}, {}, {Flex: 1}}

// dayOf returns a day number for at. A cell that shows a time today and a date on other days is rebuilt when this number changes.
func dayOf(at time.Time) int { return at.Year()*1000 + at.YearDay() }

// sessionRow returns the list cells for a session. The source and the title are stored text, so each shows as one line that is safe to
// draw.
func sessionRow(m *sessionsv1.Session, t theme.Theme) []string {
	return []string{strs.When(m.GetUpdated().AsTime()), sessionscli.From(m), sessionscli.Title(m)}
}

// apply deletes or archives the sessions that the filter matches and reports how many. A delete names the listed sessions, so the
// clean-up deletes what the listing showed through the delete of each session: a session pinned since the listing stays, and one that a
// turn or queued work holds is skipped. A refusal says what sessions.Told says. When other icebaths hold up the change without refusing
// it, it asks whether to go ahead anyway.
func (s *storage) apply(f *tui.Flow, l *cards.List, filter *sessionsv1.Filter, listed []*sessionsv1.Session, prune, force bool) tea.Cmd {
	verb := "Archive"
	if prune {
		verb = "Delete"
	}
	// No listed session leaves the delete nothing to name, and a filter with no ids would take every session it matches
	if prune && len(listed) == 0 {
		return tea.Batch(f.End(), s.hub.Done("Deleted 0 sessions."))
	}
	s.hub.Busy("Working...")
	return tui.Async(func() func() tea.Cmd {
		var note string
		var err error
		var owned int32
		if prune {
			chosen := proto.Clone(filter).(*sessionsv1.Filter)
			chosen.Ids = make([]string, len(listed))
			for i, session := range listed {
				chosen.Ids[i] = session.GetId()
			}
			var r *sessionsv1.PruneResponse
			if r, err = s.service.Prune(s.kit.Env.Ctx, &sessionsv1.PruneRequest{Filter: chosen, Force: force}); err == nil {
				note, owned = "Deleted "+strs.Count(int(r.GetDeleted()), "session")+".", r.GetOwned()
				if pinned := int(r.GetPinned()); pinned > 0 {
					note += " Kept " + strs.Count(pinned, "conversation") + " pinned since the list was made."
				}
				if skipped := len(r.GetSkipped()); skipped > 0 {
					note += " Skipped " + strs.Count(skipped, "conversation") + " that a turn or queued work holds."
				}
			}
		} else {
			var r *sessionsv1.ArchiveResponse
			if r, err = s.service.Archive(s.kit.Env.Ctx, &sessionsv1.ArchiveRequest{Filter: filter}); err == nil {
				note, owned = "Archived "+strs.Count(int(r.GetArchived()), "session")+".", r.GetOwned()
			}
		}
		if owned > 0 {
			note += " Skipped " + strs.Count(int(owned), "session") + " that a terminal or the server runs."
		}
		_, refused := fault.Refused(err)
		return func() tea.Cmd {
			s.hub.Quiet()
			switch {
			case err != nil && !refused && connect.CodeOf(err) == connect.CodeAborted && !force:
				l.Confirm(cards.Question{Text: heldText(err, verb+" anyway? Another icebath process writing to the database may pause until this "+
					"finishes."), Verb: verb, Deletes: prune}, func() tea.Cmd { return s.apply(f, l, filter, listed, prune, true) })
				return nil
			case err != nil:
				// A delete that failed partway can have deleted some sessions before, so the stats are read again
				return tea.Batch(s.hub.Fail(sessions.Told(lang.Window(), err, nil)), s.load())
			}
			return tea.Batch(f.End(), s.hub.Done(note), s.load())
		}
	})
}

// markers reports which profile replies a marker cleanup would change, then asks whether to back up first and clears the markers.
func (s *storage) markers() tea.Cmd {
	s.hub.Busy("Counting...")
	return tui.Async(func() func() tea.Cmd {
		lines, outcome, _, unneeded := s.lines(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_BARE_MARKERS, DryRun: true,
			Profile: s.profile})
		return func() tea.Cmd {
			s.hub.Quiet()
			switch {
			case outcome.Err != nil:
				return s.hub.Fail(lang.Reason(outcome.Err))
			case unneeded:
				return s.hub.Done(outcome.Note)
			}
			return s.kit.PickFrom(s.hub, "Clear tool markers", lines, "Clear", backups, "backup", func(choice tui.Choice) tea.Cmd {
				return s.maintain("Clearing markers", &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_BARE_MARKERS, Backup: choice.ID == "backup"})
			})
		}
	})
}

// retitles lists each title of a session that opened with a skill that a retitle would change, then asks before it writes them. A title
// the user gave stays as it is.
func (s *storage) retitles() tea.Cmd {
	s.hub.Busy("Reading titles...")
	return tui.Async(func() func() tea.Cmd {
		lines, outcome, _, unneeded := s.lines(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RETITLE_SKILLS, DryRun: true,
			Profile: s.profile})
		return func() tea.Cmd {
			s.hub.Quiet()
			switch {
			case outcome.Err != nil:
				return s.hub.Fail(lang.Reason(outcome.Err))
			case unneeded:
				return s.hub.Done(outcome.Note)
			}
			choices := []tui.Choice{{ID: "retitle", Title: "Retitle", Detail: "Writes each title above, leaving the titles you gave as they are"}}
			return s.kit.PickFrom(s.hub, "Fix skill titles", lines, "Retitle", choices, "retitle", func(tui.Choice) tea.Cmd {
				return s.maintain("Retitling", &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RETITLE_SKILLS})
			})
		}
	})
}

// reindex reports what a search index rebuild would do, then asks how to rebuild the index: with a database compaction afterwards, or
// without compaction when the disk lacks the room for it.
func (s *storage) reindex() tea.Cmd {
	s.hub.Busy("Looking at the search index...")
	return tui.Async(func() func() tea.Cmd {
		dry := func(keep bool) ([]string, tui.Outcome, bool, bool) {
			return s.lines(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_OPTIMIZE_STORAGE, DryRun: true, NoVacuum: keep, Profile: s.profile})
		}
		plan, outcome, held, unneeded := dry(false)
		var lean []string
		var leaner tui.Outcome
		if outcome.Err != nil && !held {
			lean, leaner, _, _ = dry(true)
		}
		return func() tea.Cmd {
			s.hub.Quiet()
			rebuild := func(keep, force bool) tea.Cmd {
				return s.maintain("Rebuilding search", &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_OPTIMIZE_STORAGE, NoVacuum: keep,
					Force: force})
			}
			switch {
			case held:
				s.list.Confirm(cards.Question{Text: heldText(outcome.Err, "Rebuild anyway? Another icebath process writing to the database may pause "+
					"until this finishes."), Verb: "Rebuild"}, func() tea.Cmd { return rebuild(false, true) })
				return nil
			case outcome.Err != nil && leaner.Err != nil:
				return s.hub.Fail(lang.Reason(outcome.Err))
			case outcome.Err != nil:
				s.list.Confirm(cards.Question{Text: strings.Join(lean, " ") + " The disk lacks the room to compact the database after. Rebuild " +
					"without compacting? The space freed stays in the file until Free space runs.", Verb: "Rebuild"},
					func() tea.Cmd { return rebuild(true, false) })
				return nil
			case unneeded:
				return s.hub.Done(outcome.Note)
			}
			choices := []tui.Choice{
				{ID: "compact", Title: "Rebuild and compact", Detail: "Gives the space freed back to the disk"},
				{ID: "keep", Title: "Rebuild only", Detail: "Needs less free space, the space freed stays in the file"},
			}
			return s.kit.PickFrom(s.hub, "Rebuild search", plan, "Rebuild", choices, "compact", func(choice tui.Choice) tea.Cmd {
				return rebuild(choice.ID == "keep", false)
			})
		}
	})
}

// Asks for the damaged database and where the new one goes, then rescues what it can into the new one on a job page
func (s *storage) rescue() tea.Cmd {
	source := s.stats.GetPath()
	f := s.kit.Flow(s.hub, "Rescue")
	return f.Ask("Rescue works on a copy. Your original database stays in place and is never modified.", []cards.Field{
		{ID: "source", Label: "Damaged", Value: source, Required: true, Path: cards.PathFile,
			Help: "The session database or the backup to read."},
		{ID: "output", Label: "Output", Path: cards.PathFile, Help: "Choose a file for the recovered database. Leave empty to check the source without writing a new database."},
		{ID: "partial", Label: "Partial", Kind: cards.FieldBool, Value: "false",
			Help: "Continue past damaged rows and report the ranges skipped."},
		{ID: "report", Label: "Report", Path: cards.PathFile, More: true,
			Help: "The file for the full rescue report."},
		{ID: "scratch", Label: "Scratch", Path: cards.PathFolder, More: true, Help: "The folder for copies made from the damaged files."},
		{ID: "batch", Label: "Batch", Kind: cards.FieldNumber, Value: strconv.Itoa(rescueBatch), More: true, Check: positive,
			Help: "Rows to save at a time. Smaller batches limit how many rows are skipped when a batch is damaged."},
	}, "Rescue", func(values map[string]string) tea.Cmd {
		batch, _ := strconv.Atoi(strings.TrimSpace(values["batch"]))
		output := s.path(values["output"])
		request := &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RECOVER, Path: s.path(values["source"]), Output: output,
			CheckOnly: output == "", AllowPartial: output != "" && values["partial"] == "true", Report: s.path(values["report"]),
			WorkDir: s.path(values["scratch"]), ChunkSize: int32(cmp.Or(batch, rescueBatch))}
		title := "Rescuing"
		if output == "" {
			title = "Reading the damaged file"
		}
		return tea.Batch(f.End(), s.maintain(title, request))
	})
}

// positive returns a hint when the text is not a whole number above zero, and an empty string otherwise.
func positive(text string) string {
	if n, err := strconv.Atoi(strings.TrimSpace(text)); err != nil || n <= 0 {
		return "Type a whole number above 0."
	}
	return ""
}

// journalModes lists the journal modes for the database.
var journalModes = []cards.Choice{
	{Value: "wal", Label: "Write-ahead log", Meaning: "Faster, reading never waits for writing"},
	{Value: "delete", Label: "Delete", Meaning: "Slower, works on network drives and folders that sync"},
}

// journalName returns the journal mode wording for the page, such as a write-ahead log.
func journalName(mode string) string {
	if strings.EqualFold(mode, "wal") {
		return "a write-ahead log"
	}
	return "the " + strings.ToLower(cmp.Or(mode, "delete")) + " journal mode"
}

// journal asks for the new journal mode and an optional file other than the session database, then switches the journal mode on a job
// page. The mode field starts at the mode that the database does not use.
func (s *storage) journal() tea.Cmd {
	other := "wal"
	if strings.EqualFold(s.stats.GetJournalMode(), "wal") {
		other = "delete"
	}
	f := s.kit.Flow(s.hub, "Journal mode")
	return f.Ask("Close other icebath instances first. The journal mode can't change while another instance has the database open.", []cards.Field{
		{ID: "mode", Label: "Mode", Kind: cards.FieldChoice, Value: other, Choices: journalModes, Help: "How the database writes changes."},
		{ID: "file", Label: "File", Path: cards.PathFile, More: true, Help: "Another icebath SQLite file to switch."},
	}, "Switch", func(values map[string]string) tea.Cmd {
		title := "Switching the journal mode"
		for _, mode := range journalModes {
			if mode.Value == values["mode"] {
				title = "Switching to " + strings.ToLower(mode.Label)
			}
		}
		return tea.Batch(f.End(), s.maintain(title, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_JOURNAL_MODE, Mode: values["mode"],
			Path: s.path(values["file"])}))
	})
}

// oneSession returns a field that picks one profile session by title or ID. An empty field means every profile session.
func oneSession(help string) []cards.Field {
	return []cards.Field{{ID: "session", Label: "Session", Help: strings.TrimSpace("One session by its title or id. " + help)}}
}

// refresh makes the named session, or every profile session when no session is named, rebuild its system prompt on its next message.
func (s *storage) refresh() tea.Cmd {
	f := s.kit.Flow(s.hub, "Rebuild prompts")
	return f.Ask("", oneSession(""), "Rebuild", func(values map[string]string) tea.Cmd {
		named := strings.TrimSpace(values["session"])
		s.hub.Busy("Querying sessions...")
		return tui.Call(s.hub, func() (*sessionsv1.RefreshPromptsResponse, error) {
			return s.service.RefreshPrompts(s.kit.Env.Ctx, &sessionsv1.RefreshPromptsRequest{SessionId: named, Profile: s.profile})
		}, func(r *sessionsv1.RefreshPromptsResponse) tea.Cmd {
			n := int(r.GetSessions())
			note := strs.Count(n, "session") + " build their system prompt again on their next message."
			switch {
			case named != "" && n == 0:
				note = "No saved system prompt. One will be built on the next message."
			case named != "":
				note = "The session builds its system prompt again on its next message."
			case n == 1:
				note = "1 session builds its system prompt again on its next message."
			}
			return tea.Batch(f.End(), s.hub.Done(note))
		})
	})
}

// prompts finds the system prompts that miss what their tools need, in the named session or in every profile session when no session
// is named, then asks before clearing them. A named session has its prompt cleared even when the prompt is complete.
func (s *storage) prompts() tea.Cmd {
	f := s.kit.Flow(s.hub, "Fix prompts")
	return f.Ask("", oneSession("Its prompt is cleared even when whole."), "Find",
		func(values map[string]string) tea.Cmd {
			named := strings.TrimSpace(values["session"])
			s.hub.Busy("Reading system prompts...")
			return tui.Call(s.hub, func() (*sessionsv1.RepairPromptsResponse, error) {
				return s.service.RepairPrompts(s.kit.Env.Ctx, &sessionsv1.RepairPromptsRequest{SessionId: named, Profile: s.profile})
			}, func(r *sessionsv1.RepairPromptsResponse) tea.Cmd {
				s.hub.Quiet()
				found := r.GetFindings()
				switch {
				case r.GetEmpty():
					return tea.Batch(f.End(), s.hub.Done("No saved system prompt to clear."))
				case len(found) == 0:
					note := "Every saved system prompt has what its tools need."
					if n := len(r.GetUnverifiable()); n == 1 {
						note += " 1 prompt has too little tool information to check."
					} else if n > 1 {
						note += " " + strs.Count(n, "prompt") + " have too little tool information to check."
					}
					return tea.Batch(f.End(), s.hub.Done(note))
				}
				said := strs.Count(len(found), "session") + " have a system prompt missing what its tools need."
				switch {
				case named != "":
					said = "Clearing the session's system prompt makes it rebuild the prompt on its next message."
				case len(found) == 1:
					said = "1 session has a system prompt missing what its tools need."
				}
				choices := []tui.Choice{{ID: "clear", Title: "Clear", Detail: "Each builds a whole prompt on its next message, missing the prompt cache once"}}
				return f.PickVerb(said, choices, "", "Clear", func(tui.Choice) tea.Cmd {
					s.hub.Busy("Clearing...")
					return tui.Call(s.hub, func() (*sessionsv1.RepairPromptsResponse, error) {
						return s.service.RepairPrompts(s.kit.Env.Ctx, &sessionsv1.RepairPromptsRequest{SessionId: r.GetSessionId(), Apply: true,
							Profile: s.profile})
					}, func(r *sessionsv1.RepairPromptsResponse) tea.Cmd {
						return tea.Batch(f.End(), s.hub.Done("Cleared "+strs.Count(len(r.GetCleared()), "system prompt")+"."))
					})
				})
			})
		})
}

// Through reads a session service stream to its end like tui.Stream and passes each message to take. A stream that ends before its
// final done message failed, for example when the server stopped partway.
func Through[T interface{ GetDone() bool }](receive func() (T, error), take func(response T, outcome *tui.Outcome)) tui.Outcome {
	done := false
	outcome := tui.Stream(receive, func(response T, outcome *tui.Outcome) {
		done = done || response.GetDone()
		take(response, outcome)
	})
	if outcome.Err == nil && !done {
		outcome.Err = sessions.ErrCut
	}
	return outcome
}

// lineTone converts a task or save line tone to the job page tone.
func lineTone(tone sessionsv1.Tone) tui.Tone {
	switch tone {
	case sessionsv1.Tone_TONE_GOOD:
		return tui.ToneGood
	case sessionsv1.Tone_TONE_WARN:
		return tui.ToneWarn
	case sessionsv1.Tone_TONE_BAD:
		return tui.ToneBad
	}
	return tui.TonePlain
}

// gathered is an output that passes each line to a function, for task lines that a caller gathers instead of showing.
type gathered func(line string)

func (g gathered) Line(text string, _ tui.Tone)          { g(text) }
func (g gathered) Status(string)                         {}
func (g gathered) Table(_ []render.Column, _ [][]string) {}
func (g gathered) Markdown(text string)                  { g(text) }

// Facts passes each labeled value that is not empty to the function as one line, label first.
func (g gathered) Facts(facts []render.Fact) {
	for _, f := range facts {
		if f.Value != "" {
			g(f.Label + ": " + f.Value)
		}
	}
}

// heldText returns the question that asks whether to go on while other icebaths hold the store: the reason the store gave, which can quote
// a stored title or path and is made safe to draw, then the question on its own line.
func heldText(err error, question string) string {
	return drawable(lang.Reason(err)) + "\n" + question
}

// drawable returns text from the store, the server or another agent's file that is safe to draw with its line breaks kept.
// term.SanitizeDisplay removes the escape sequences and control characters that could restyle the screen or hide a line behind a
// carriage return, and term.StripToolMetadata removes the bidi controls that would turn the text around and the TAG characters a terminal
// never shows.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain returns stored text as one line that is safe to draw, as drawable makes it, with every run of spaces and line breaks as one space.
func plain(text string) string {
	return strs.Line(drawable(text))
}
