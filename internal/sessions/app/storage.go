// Page of Session storage in the settings menu for one profile: how much it keeps, cleanup, export, the upkeep and repair of the store,
// imports from other coding agents, and the options of the area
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
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of Session storage
const Storage = "storage"

// Headings of the page
const (
	cleanGroup   = "Cleanup"
	saveGroup    = "Save"
	upkeepGroup  = "Upkeep"
	importGroup  = "Import"
	optionsGroup = "Options"
)

// Rows a rescue saves at a time unless asked for another number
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

// Argument of Session storage that opens its delete job over the page, as the sessions list's "delete old" does
const StorageDelete = "delete"

// The page of the area for one profile, whose sessions every job on it takes
type storage struct {
	kit      *tui.Kit
	service  sessionsv1connect.SessionServiceClient
	settings configv1connect.ConfigServiceClient
	// Profile the page was opened on, the one in use when empty, which every request names
	profile string
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	stats   *sessionsv1.StatsResponse
	// Other agents the server imports the conversations of, read with the stats
	importers []*sessionsv1.Importer
	loaded    bool
	err       error
	// Rows of the jobs under their headings, made as the page opens and again once the agents it imports from were read
	jobs []storageRow
	rows []storageRow
	// Cells of the rows as handed to the list last, handed again while the rows and their cells read the same
	shown [][]string
	// Facts about the storage as last made, with the stats they were made of
	said struct {
		stats *sessionsv1.StatsResponse
		facts []render.Fact
	}
}

// Row of the page: a job, an option or the row of the advanced options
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
			from = append(from, strs.Number(float64(count.GetSessions()))+" from "+cmp.Or(count.GetSource(), "unknown places"))
		}
	}
	database := ""
	if path := s.stats.GetPath(); path != "" {
		database = fsx.Tilde(path) + ", " + journalName(s.stats.GetJournalMode())
	}
	s.said.stats, s.said.facts = s.stats, []render.Fact{{Label: "Sessions", Value: strs.Capital(strs.And(from))},
		{Label: "Database", Value: database}}
	return s.said.facts
}

// Rows of the jobs under their headings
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

// Rows of the page: the jobs as made, then the options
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

// Reads the stats and the agents imported from again, and the options, once a job changed them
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
				return s.hub.Fail(tui.Reason(err))
			}
			return nil
		}
	})
	return tea.Batch(reading, s.options.Load(nil))
}

// Cells of rows as made now, or those made before when the rows are the same and their cells read the same: the very slice handed back
// again tells a list that nothing it shows changed, so it sifts, measures and asks for the panes of its rows nothing again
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

// Asks on the view in front whether to go on while other icebaths hold the store, then goes on
func (s *storage) anyway(then func() tea.Cmd) {
	question := cards.Question{Text: "Run anyway? Another icebath process writing to the database may pause until this finishes.",
		Verb: "Run"}
	if page, ok := s.hub.Top().(*cards.Page); ok {
		page.Confirm(question, then)
		return
	}
	s.list.Confirm(question, then)
}

// Runs a task on the store, telling each line to out in its tone, and how it ended: whether other icebaths holding the store refused it, and
// whether it found nothing to do, the note of the outcome then saying what it found
func (s *storage) task(request *sessionsv1.MaintainRequest, out tui.Output) (tui.Outcome, bool, bool) {
	stream, err := s.service.Maintain(s.kit.Env.Ctx, request)
	if err != nil {
		return tui.Outcome{Err: err}, false, false
	}
	defer stream.Close()
	held, unneeded := false, false
	outcome := Through(stream.Receive, func(response *sessionsv1.MaintainResponse, outcome *tui.Outcome) {
		switch {
		case response.GetFailed():
			held = response.GetHeld()
			outcome.Err = errors.New(response.GetLine())
		case response.GetUnneeded():
			unneeded, outcome.Note = true, response.GetLine()
			if response.GetLine() != "" {
				out.Line(response.GetLine(), tui.ToneGood)
			}
		case response.GetLine() != "":
			out.Line(response.GetLine(), lineTone(response.GetTone()))
		}
	})
	return outcome, held, unneeded
}

// Lines a task tells, gathered for a question rather than shown on a page, and how it ended: whether other icebaths holding the store refused
// it, and whether it found nothing to do, the note of the outcome then saying what it found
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

// Asks which sessions of the profile to delete or archive, lists those that match and asks again before it acts. Pinned sessions are
// never archived, so only a delete offers them. A session a live process runs is never deleted or archived, and the list says how many
// it left alone
func (s *storage) bulk(prune bool) tea.Cmd {
	if !prune {
		return s.conditions(false, "14")
	}
	// A delete starts at the days Session storage keeps unused sessions for, read as in use, so days written as ${NAME} are its variable's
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

// Whole days a setting of a length of time counted in days holds, false when its value reads as none
func wholeDays(value string) (int, bool) {
	var decoded any
	if yaml.Unmarshal([]byte(value), &decoded) != nil || decoded == nil {
		return 0, false
	}
	length, ok := config.Length(decoded, 24*time.Hour)
	return int(length / (24 * time.Hour)), ok
}

// Asks the conditions of a delete or an archive, the idle one starting at the days given, then lists the sessions that match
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
			return s.hub.Fail(tui.Reason(err))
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
				return s.hub.Fail(tui.Reason(err))
			}
			return f.Show(s.matches(f, filter, matches, pinned, owned, prune, verb))
		}
	})
}

// The view of the sessions a delete or an archive takes, with the question before it acts. Its rows, as many as the sessions that match,
// are made once for each look and day, a session of today showing its time and one of another day its date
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
				l.Confirm(cards.Question{Text: text, Verb: verb, Deletes: prune}, func() tea.Cmd { return s.apply(f, l, filter, prune, false) })
				return nil
			},
		},
	})
}

// Columns of a list of sessions: when each was last used, where it came from and its title
var sessionColumns = []render.Column{{}, {}, {Flex: 1}}

// The day of the time, which a cell that shows a time today and a date on another day is made again for once it moves on
func dayOf(at time.Time) int { return at.Year()*1000 + at.YearDay() }

// Cells of a session in a list of them
func sessionRow(m *sessionsv1.Session, t theme.Theme) []string {
	return []string{render.When(m.GetUpdated().AsTime()), m.GetSource(), m.GetTitle()}
}

// Deletes or archives what the filter matches and says how many. A delete other icebaths hold up asks whether to go on anyway
func (s *storage) apply(f *tui.Flow, l *cards.List, filter *sessionsv1.Filter, prune, force bool) tea.Cmd {
	s.hub.Busy("Working...")
	return tui.Async(func() func() tea.Cmd {
		var note string
		var err error
		var owned int32
		if prune {
			var r *sessionsv1.PruneResponse
			if r, err = s.service.Prune(s.kit.Env.Ctx, &sessionsv1.PruneRequest{Filter: filter, Force: force}); err == nil {
				note, owned = "Deleted "+strs.Count(int(r.GetDeleted()), "session")+".", r.GetOwned()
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
		return func() tea.Cmd {
			s.hub.Quiet()
			switch {
			case connect.CodeOf(err) == connect.CodeAborted && !force:
				l.Confirm(cards.Question{Text: tui.Reason(err) + "\nDelete anyway? Another icebath process writing to the database may pause " +
					"until this finishes.", Verb: "Delete", Deletes: true}, func() tea.Cmd { return s.apply(f, l, filter, prune, true) })
				return nil
			case err != nil:
				return s.hub.Fail(tui.Reason(err))
			}
			return tea.Batch(f.End(), s.hub.Done(note), s.load())
		}
	})
}

// Says which replies of the profile a clearing of markers would change, then clears them with a backup first or without one, as picked
func (s *storage) markers() tea.Cmd {
	s.hub.Busy("Counting...")
	return tui.Async(func() func() tea.Cmd {
		lines, outcome, _, unneeded := s.lines(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_CLEAN_MARKERS, DryRun: true,
			Profile: s.profile})
		return func() tea.Cmd {
			s.hub.Quiet()
			switch {
			case outcome.Err != nil:
				return s.hub.Fail(tui.Reason(outcome.Err))
			case unneeded:
				return s.hub.Done(outcome.Note)
			}
			return s.kit.PickFrom(s.hub, "Clear tool markers", lines, "Clear", backups, "backup", func(choice tui.Choice) tea.Cmd {
				return s.maintain("Clearing markers", &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_CLEAN_MARKERS, Backup: choice.ID == "backup"})
			})
		}
	})
}

// Says what a rebuild of the search index would do, then asks how to rebuild it: with the database compacted after, or, when the disk
// lacks the room for that, without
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
				s.list.Confirm(cards.Question{Text: tui.Reason(outcome.Err) + "\nRebuild anyway? Another icebath process writing to the database " +
					"may pause until this finishes.", Verb: "Rebuild"}, func() tea.Cmd { return rebuild(false, true) })
				return nil
			case outcome.Err != nil && leaner.Err != nil:
				return s.hub.Fail(tui.Reason(outcome.Err))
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

// Why the text is no whole number above zero, empty when it is one
func positive(text string) string {
	if n, err := strconv.Atoi(strings.TrimSpace(text)); err != nil || n <= 0 {
		return "Type a whole number above 0."
	}
	return ""
}

// Journal modes a database switches between
var journalModes = []cards.Choice{
	{Value: "wal", Label: "Write-ahead log", Meaning: "Faster, reading never waits for writing"},
	{Value: "delete", Label: "Delete", Meaning: "Slower, works on network drives and folders that sync"},
}

// Journal mode of a database as the page says it, such as a write-ahead log
func journalName(mode string) string {
	if strings.EqualFold(mode, "wal") {
		return "a write-ahead log"
	}
	return "the " + strings.ToLower(cmp.Or(mode, "delete")) + " journal mode"
}

// Asks for the journal mode, the other one than the database's in hand, and for the file when another than the session database, then
// switches it on a job page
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

// Field naming one session of the profile, every one of them when it is left empty
func oneSession(help string) []cards.Field {
	return []cards.Field{{ID: "session", Label: "Session", Help: strings.TrimSpace("One session by its title or id. " + help)}}
}

// Has the session named, otherwise every session of the profile, build its system prompt again on its next message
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

// Finds the system prompts of the session named, otherwise of every session of the profile, that miss what their tools need, then asks
// before clearing them. A session named has its prompt cleared even when it is whole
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

// Reads a stream of the session service to its end as tui.Stream does, handing each message to take. A stream that ends before its last
// message, the one that says it is done, failed, as when the server stopped in the middle of it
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

// Tone of a line of a task or a save as a job page shows it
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

// Output that hands each line to a function, for the lines of a task gathered rather than shown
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
