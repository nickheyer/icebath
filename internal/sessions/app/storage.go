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

// Storage is the screen ID for Session storage.
const Storage = "storage"

// Group headings for the Session storage page.
const (
	cleanGroup   = "Cleanup"
	saveGroup    = "Save"
	upkeepGroup  = "Upkeep"
	importGroup  = "Import"
	optionsGroup = "Options"
)

// rescueBatch is the default row batch size for database recovery.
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

// StorageDelete opens the bulk delete dialog immediately when passed to the Session storage screen.
const StorageDelete = "delete"

// storage manages the Session storage settings screen for a single profile.
type storage struct {
	kit      *tui.Kit
	service  sessionsv1connect.SessionServiceClient
	settings configv1connect.ConfigServiceClient
	// profile selects the target profile (empty for active profile).
	profile string
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	stats   *sessionsv1.StatsResponse
	// importers lists detected external agent importers loaded alongside stats.
	importers []*sessionsv1.Importer
	loaded    bool
	err       error
	jobs      []storageRow
	rows      []storageRow
	// shown caches the last cell matrix passed to the list to avoid unnecessary re-filtering.
	shown [][]string
	// said caches formatted render facts for the last StatsResponse.
	said struct {
		stats *sessionsv1.StatsResponse
		facts []render.Fact
	}
}

// storageRow represents a job entry, config option, or advanced options toggle row.
type storageRow struct {
	job      *job
	group    string
	setting  *configv1.Setting
	advanced bool
}

// job defines an actionable task row on the storage screen.
type job struct {
	title, about, verb string
	run                func(l *cards.List) tea.Cmd
}

// open initializes the Session storage list and optionally launches the delete flow if job equals StorageDelete.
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
		// Keep totals in the frame status bar so rows do not shift when stats refresh.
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

// status formats profile session/message counts and database size for the frame footer.
func (s *storage) status() string {
	if s.stats == nil {
		return ""
	}
	return strs.Count(int(s.stats.GetSessions()), "session") + " · " + strs.Count(int(s.stats.GetMessages()), "message") + " · " +
		strs.Size(float64(s.stats.GetBytes())) + " database"
}

// storeFacts builds and caches render facts summarizing session sources, database path, and journal mode.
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
			from = append(from, strs.Number(float64(count.GetSessions()))+" from "+cmp.Or(plain(count.GetSource()), "unknown sources"))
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

// jobRows groups all storage jobs under their section headings.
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

// order returns the ordered list of rows: jobs, config options, and optional advanced toggle row.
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

// load refreshes stats, importers, and options silently in the background.
func (s *storage) load() tea.Cmd { return s.read(false) }

// read fetches storage stats, importers, and config options, optionally displaying a busy indicator.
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
				// Keep jobs and options interactive while reporting the stats error via toast.
				return s.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
	return tea.Batch(reading, s.options.Load(nil))
}

// same returns was if rows and cells are unchanged so the list skips redundant filtering and layout work.
func same[R comparable](rows, before []R, cells, was [][]string) [][]string {
	if was != nil && slices.Equal(rows, before) && slices.EqualFunc(cells, was, func(a, b []string) bool { return slices.Equal(a, b) }) {
		return was
	}
	return cells
}

func (s *storage) cleanJobs() []*job {
	return []*job{
		{title: "Delete", about: "Delete sessions matching filter criteria", verb: "choose",
			run: func(*cards.List) tea.Cmd { return s.bulk(true) }},
		{title: "Archive", about: "Archive matching sessions, hiding them from lists without deleting", verb: "choose",
			run: func(*cards.List) tea.Cmd { return s.bulk(false) }},
		{title: "Free space", about: "Optimize the search index and compact the database without altering sessions", verb: "free",
			run: func(*cards.List) tea.Cmd {
				return s.maintain("Freeing space", &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_OPTIMIZE})
			}},
		{title: "Clear tool markers", about: "Remove bare bracketed tool markers saved as replies by some local models", verb: "clear",
			run: func(*cards.List) tea.Cmd { return s.markers() }},
		{title: "Fix skill titles", about: "Regenerate titles for skill-opened sessions from the original user prompt", verb: "find",
			run: func(*cards.List) tea.Cmd { return s.retitles() }},
	}
}

func (s *storage) upkeepJobs() []*job {
	return []*job{
		{title: "Check", about: "Verify the session database opens cleanly without modifying data", verb: "check",
			run: func(*cards.List) tea.Cmd {
				return s.maintain("Checking", &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, CheckOnly: true})
			}},
		{title: "Repair", about: "Repair a damaged session database", verb: "repair",
			run: func(*cards.List) tea.Cmd {
				return s.kit.PickFrom(s.hub, "Repair", []string{"Repair fixes damage in the session database and keeps every session."},
					"Repair", backups, "backup", func(choice tui.Choice) tea.Cmd {
						return s.maintain("Repairing", &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, Backup: choice.ID == "backup"})
					})
			}},
		{title: "Rebuild search", about: "Rebuild the search index in a compact layout", verb: "rebuild",
			run: func(*cards.List) tea.Cmd { return s.reindex() }},
		{title: "Rescue", about: "Copy readable data from a damaged database into a new file", verb: "rescue",
			run: func(*cards.List) tea.Cmd { return s.rescue() }},
		{title: "Journal mode", about: "Switch database journal mode between write-ahead log and delete", verb: "choose",
			run: func(*cards.List) tea.Cmd { return s.journal() }},
		{title: "Rebuild prompts", about: "Invalidate cached system prompts so sessions rebuild them on next message", verb: "choose",
			run: func(*cards.List) tea.Cmd { return s.refresh() }},
		{title: "Fix prompts", about: "Find and clear cached system prompts missing required tool guidance", verb: "find",
			run: func(*cards.List) tea.Cmd { return s.prompts() }},
	}
}

// maintain runs request on a job page and prompts to force if blocked by other open icebath processes.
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

// anyway prompts the user to confirm forcing an operation while other icebath processes hold the store.
func (s *storage) anyway(then func() tea.Cmd) {
	question := cards.Question{Text: "Run anyway? Another icebath process writing to the database may pause until this finishes.",
		Verb: "Run"}
	if page, ok := s.hub.Top().(*cards.Page); ok {
		page.Confirm(question, then)
		return
	}
	s.list.Confirm(question, then)
}

// task streams a Maintain RPC into out, returning the outcome, whether it was blocked by store locks, and whether no work was needed.
func (s *storage) task(request *sessionsv1.MaintainRequest, out tui.Output) (tui.Outcome, bool, bool) {
	stream, err := s.service.Maintain(s.kit.Env.Ctx, request)
	if err != nil {
		return tui.Outcome{Err: err}, false, false
	}
	defer stream.Close()
	held, unneeded := false, false
	outcome := Through(stream.Receive, func(response *sessionsv1.MaintainResponse, outcome *tui.Outcome) {
		// Sanitize stored IDs, titles, or paths quoted in store output lines.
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

// lines executes a Maintain RPC and collects output lines into a slice.
func (s *storage) lines(request *sessionsv1.MaintainRequest) ([]string, tui.Outcome, bool, bool) {
	var lines []string
	outcome, held, unneeded := s.task(request, gathered(func(line string) { lines = append(lines, line) }))
	return lines, outcome, held, unneeded
}

var backups = []tui.Choice{
	{ID: "backup", Title: "Back up first", Detail: "Copies the database before modifying it"},
	{ID: "none", Title: "No backup", Detail: "Modifies the database in place"},
}

// bulk starts a bulk delete or archive flow, pre-populating retention days for deletes.
func (s *storage) bulk(prune bool) tea.Cmd {
	if !prune {
		return s.conditions(false, "14")
	}
	// Resolve RetentionDays (including ${NAME} variables) as the default idle cutoff.
	s.hub.Busy("Reading session retention settings...")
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

// wholeDays parses a YAML duration setting in days into an integer day count.
func wholeDays(value string) (int, bool) {
	var decoded any
	if yaml.Unmarshal([]byte(value), &decoded) != nil || decoded == nil {
		return 0, false
	}
	length, ok := config.Length(decoded, 24*time.Hour)
	return int(length / (24 * time.Hour)), ok
}

// conditions prompts for delete or archive filter criteria, then previews matching sessions.
func (s *storage) conditions(prune bool, idle string) tea.Cmd {
	verb := "Archive"
	if prune {
		verb = "Delete"
	}
	fields := conditions(idle)
	if prune {
		fields = append(fields,
			cards.Field{ID: "archived", Label: "Archived", Kind: cards.FieldBool, Value: "false", More: true, Help: "Include archived sessions."},
			cards.Field{ID: "pinned", Label: "Pinned", Kind: cards.FieldBool, Value: "false", More: true, Help: "Include pinned sessions."})
	}
	f := s.kit.Flow(s.hub, verb)
	return f.Ask("", fields, "Find", func(values map[string]string) tea.Cmd {
		filter, narrowed, err := s.filtered(values)
		if err != nil {
			return s.hub.Fail(lang.Reason(err))
		}
		filter.IncludeArchived, filter.IncludePinned = values["archived"] == "true", values["pinned"] == "true"
		if !prune && !narrowed {
			return s.hub.Fail("Add at least one condition besides Idle so archiving does not match all sessions.")
		}
		return s.preview(f, filter, prune, verb)
	})
}

// preview runs a dry-run Prune or Archive query and displays the matching sessions for confirmation.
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

// matches renders the confirmation list of sessions matching a delete or archive filter.
func (s *storage) matches(f *tui.Flow, filter *sessionsv1.Filter, matches []*sessionsv1.Session, pinned, owned int32, prune bool, verb string) wm.Card {
	t := s.kit.Env.Theme
	var rows [][]string
	var look theme.ID
	day := -1
	intro := func() []string {
		var lines []string
		if len(matches) == 0 {
			lines = append(lines, "No matching sessions.")
		} else {
			lines = append(lines, strs.Count(len(matches), "session")+" matched.")
		}
		if pinned > 0 && !filter.GetIncludePinned() {
			lines = append(lines, render.Dim(strs.Count(int(pinned), "pinned session")+" matched and will be kept (pinned).", t))
		}
		if owned > 0 {
			lines = append(lines, render.Dim(strs.Count(int(owned), "session")+" matched and will be kept (currently running).", t))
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
				text := "Archive " + strs.Count(len(matches), "session") + "? Archived sessions can be restored."
				if prune {
					text = "Delete " + strs.Count(len(matches), "session") + "? This history cannot be recovered."
				}
				l.Confirm(cards.Question{Text: text, Verb: verb, Deletes: prune}, func() tea.Cmd { return s.apply(f, l, filter, matches, prune, false) })
				return nil
			},
		},
	})
}

var sessionColumns = []render.Column{{}, {}, {Flex: 1}}

// dayOf returns a sortable year-day key so timestamps refresh at midnight.
func dayOf(at time.Time) int { return at.Year()*1000 + at.YearDay() }

// sessionRow formats a session row with sanitized source and title fields.
func sessionRow(m *sessionsv1.Session, t theme.Theme) []string {
	return []string{strs.When(m.GetUpdated().AsTime()), sessionscli.From(m), sessionscli.Title(m)}
}

// apply executes bulk deletion (scoped to listed IDs) or archiving, handling lock contention prompts and reporting skipped sessions.
func (s *storage) apply(f *tui.Flow, l *cards.List, filter *sessionsv1.Filter, listed []*sessionsv1.Session, prune, force bool) tea.Cmd {
	verb := "Archive"
	if prune {
		verb = "Delete"
	}
	// Require explicit IDs on prune so an empty preview cannot accidentally match sessions via filter alone.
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
					note += " Kept " + strs.Count(pinned, "conversation") + " pinned since preview."
				}
				if skipped := len(r.GetSkipped()); skipped > 0 {
					note += " Skipped " + strs.Count(skipped, "conversation") + " held by an active turn or queued work."
				}
			}
		} else {
			var r *sessionsv1.ArchiveResponse
			if r, err = s.service.Archive(s.kit.Env.Ctx, &sessionsv1.ArchiveRequest{Filter: filter}); err == nil {
				note, owned = "Archived "+strs.Count(int(r.GetArchived()), "session")+".", r.GetOwned()
			}
		}
		if owned > 0 {
			note += " Skipped " + strs.Count(int(owned), "session") + " currently running."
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
				// Refresh stats because partial deletions may have committed before the error.
				return tea.Batch(s.hub.Fail(sessions.Told(lang.Window(), err, nil)), s.load())
			}
			return tea.Batch(f.End(), s.hub.Done(note), s.load())
		}
	})
}

// markers previews bare tool marker cleanup and prompts for backup before clearing them.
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

// retitles previews skill session title updates (preserving user-set titles) and prompts before applying.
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
			choices := []tui.Choice{{ID: "retitle", Title: "Retitle", Detail: "Updates generated titles while preserving user-set titles"}}
			return s.kit.PickFrom(s.hub, "Fix skill titles", lines, "Retitle", choices, "retitle", func(tui.Choice) tea.Cmd {
				return s.maintain("Retitling", &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RETITLE_SKILLS})
			})
		}
	})
}

// reindex plans a search index rebuild and offers compaction if disk space permits (falling back to non-compacting rebuild otherwise).
func (s *storage) reindex() tea.Cmd {
	s.hub.Busy("Inspecting search index...")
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
				s.list.Confirm(cards.Question{Text: strings.Join(lean, " ") + " Not enough free disk space to compact the database afterward. Rebuild " +
					"without compacting? Freed space stays in the file until Free space runs.", Verb: "Rebuild"},
					func() tea.Cmd { return rebuild(true, false) })
				return nil
			case unneeded:
				return s.hub.Done(outcome.Note)
			}
			choices := []tui.Choice{
				{ID: "compact", Title: "Rebuild and compact", Detail: "Reclaims freed disk space"},
				{ID: "keep", Title: "Rebuild only", Detail: "Uses less free space; freed space stays in the file"},
			}
			return s.kit.PickFrom(s.hub, "Rebuild search", plan, "Rebuild", choices, "compact", func(choice tui.Choice) tea.Cmd {
				return rebuild(choice.ID == "keep", false)
			})
		}
	})
}

// rescue prompts for source/output paths and recovery options, then runs database recovery on a job page.
func (s *storage) rescue() tea.Cmd {
	source := s.stats.GetPath()
	f := s.kit.Flow(s.hub, "Rescue")
	return f.Ask("Rescue works on a copy. Your original database stays in place and is never modified.", []cards.Field{
		{ID: "source", Label: "Damaged", Value: source, Required: true, Path: cards.PathFile,
			Help: "Session database or backup file to read."},
		{ID: "output", Label: "Output", Path: cards.PathFile, Help: "Output path for recovered database (leave empty to verify without writing)."},
		{ID: "partial", Label: "Partial", Kind: cards.FieldBool, Value: "false",
			Help: "Continue past damaged rows and report skipped ranges."},
		{ID: "report", Label: "Report", Path: cards.PathFile, More: true,
			Help: "File path for the full rescue report."},
		{ID: "scratch", Label: "Scratch", Path: cards.PathFolder, More: true, Help: "Folder for temporary copies of damaged files."},
		{ID: "batch", Label: "Batch", Kind: cards.FieldNumber, Value: strconv.Itoa(rescueBatch), More: true, Check: positive,
			Help: "Rows per transaction. Smaller batches limit skipped rows around corruption."},
	}, "Rescue", func(values map[string]string) tea.Cmd {
		batch, _ := strconv.Atoi(strings.TrimSpace(values["batch"]))
		output := s.path(values["output"])
		request := &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RECOVER, Path: s.path(values["source"]), Output: output,
			CheckOnly: output == "", AllowPartial: output != "" && values["partial"] == "true", Report: s.path(values["report"]),
			WorkDir: s.path(values["scratch"]), ChunkSize: int32(cmp.Or(batch, rescueBatch))}
		title := "Rescuing"
		if output == "" {
			title = "Checking damaged file"
		}
		return tea.Batch(f.End(), s.maintain(title, request))
	})
}

// positive validates that text parses as an integer > 0.
func positive(text string) string {
	if n, err := strconv.Atoi(strings.TrimSpace(text)); err != nil || n <= 0 {
		return "Enter a whole number greater than 0."
	}
	return ""
}

var journalModes = []cards.Choice{
	{Value: "wal", Label: "Write-ahead log", Meaning: "Faster; readers do not block writers"},
	{Value: "delete", Label: "Delete", Meaning: "Slower; compatible with network drives and synced folders"},
}

// journalName returns a display label for SQLite journal mode.
func journalName(mode string) string {
	if strings.EqualFold(mode, "wal") {
		return "write-ahead log"
	}
	return strings.ToLower(cmp.Or(mode, "delete")) + " journal mode"
}

// journal prompts for a target journal mode and optional database path, then switches it on a job page.
func (s *storage) journal() tea.Cmd {
	other := "wal"
	if strings.EqualFold(s.stats.GetJournalMode(), "wal") {
		other = "delete"
	}
	f := s.kit.Flow(s.hub, "Journal mode")
	return f.Ask("Close other icebath instances first. Journal mode cannot change while another instance has the database open.", []cards.Field{
		{ID: "mode", Label: "Mode", Kind: cards.FieldChoice, Value: other, Choices: journalModes, Help: "SQLite journal mode."},
		{ID: "file", Label: "File", Path: cards.PathFile, More: true, Help: "Optional icebath SQLite file path."},
	}, "Switch", func(values map[string]string) tea.Cmd {
		title := "Switching journal mode"
		for _, mode := range journalModes {
			if mode.Value == values["mode"] {
				title = "Switching to " + strings.ToLower(mode.Label)
			}
		}
		return tea.Batch(f.End(), s.maintain(title, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_JOURNAL_MODE, Mode: values["mode"],
			Path: s.path(values["file"])}))
	})
}

// oneSession returns an optional session selector field.
func oneSession(help string) []cards.Field {
	return []cards.Field{{ID: "session", Label: "Session", Help: strings.TrimSpace("Target session title or ID. " + help)}}
}

// refresh invalidates cached system prompts for one session or the entire profile.
func (s *storage) refresh() tea.Cmd {
	f := s.kit.Flow(s.hub, "Rebuild prompts")
	return f.Ask("", oneSession(""), "Rebuild", func(values map[string]string) tea.Cmd {
		named := strings.TrimSpace(values["session"])
		s.hub.Busy("Querying sessions...")
		return tui.Call(s.hub, func() (*sessionsv1.RefreshPromptsResponse, error) {
			return s.service.RefreshPrompts(s.kit.Env.Ctx, &sessionsv1.RefreshPromptsRequest{SessionId: named, Profile: s.profile})
		}, func(r *sessionsv1.RefreshPromptsResponse) tea.Cmd {
			n := int(r.GetSessions())
			note := strs.Count(n, "session") + " will rebuild their system prompts on their next message."
			switch {
			case named != "" && n == 0:
				note = "No saved system prompt. One will be built on the next message."
			case named != "":
				note = "Session will rebuild its system prompt on its next message."
			case n == 1:
				note = "1 session will rebuild its system prompt on its next message."
			}
			return tea.Batch(f.End(), s.hub.Done(note))
		})
	})
}

// prompts scans cached system prompts for missing tool guidance and prompts before clearing them.
func (s *storage) prompts() tea.Cmd {
	f := s.kit.Flow(s.hub, "Fix prompts")
	return f.Ask("", oneSession("Clears its prompt even if valid."), "Find",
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
					return tea.Batch(f.End(), s.hub.Done("No saved system prompts to clear."))
				case len(found) == 0:
					note := "All saved system prompts contain required tool guidance."
					if n := len(r.GetUnverifiable()); n == 1 {
						note += " 1 prompt has insufficient tool metadata to verify."
					} else if n > 1 {
						note += " " + strs.Count(n, "prompt") + " have insufficient tool metadata to verify."
					}
					return tea.Batch(f.End(), s.hub.Done(note))
				}
				said := strs.Count(len(found), "session") + " have system prompts missing required tool guidance."
				switch {
				case named != "":
					said = "Clearing this session's system prompt forces a rebuild on its next message."
				case len(found) == 1:
					said = "1 session has a system prompt missing required tool guidance."
				}
				choices := []tui.Choice{{ID: "clear", Title: "Clear", Detail: "Rebuilds a fresh prompt on next message (misses prompt cache once)"}}
				return f.PickVerb(said, choices, "", "Clear", func(tui.Choice) tea.Cmd {
					request := &sessionsv1.RepairPromptsRequest{SessionId: r.GetSessionId(), Apply: true, Profile: s.profile}
					held := false
					return f.Job("Clearing prompts", func(out tui.Output) tui.Outcome {
						outcome, kept := s.clear(request, out)
						held = kept
						return outcome
					}, func() tea.Cmd {
						if held {
							s.rebuildHeld()
						}
						return nil
					})
				})
			})
		})
}

// heldRemedy explains how to rebuild prompts for sessions that were skipped while active.
const heldRemedy = "These sessions keep their current prompts. To rebuild them now, rebuild prompts for the whole profile so every " +
	"session rebuilds its prompt on the next message, or run prompt repair again once they stop."

// clear applies a prompt repair, listing each cleared session and its finding, followed by any active sessions
// that were skipped along with their owners and rebuild instructions. Reports whether any session was skipped.
func (s *storage) clear(request *sessionsv1.RepairPromptsRequest, out tui.Output) (tui.Outcome, bool) {
	r, err := s.service.RepairPrompts(s.kit.Env.Ctx, request)
	if err != nil {
		return tui.Outcome{Err: err}, false
	}
	found := map[string]string{}
	for _, finding := range r.GetFindings() {
		found[finding.GetId()] = finding.GetReason()
	}
	cleared, held := r.GetCleared(), r.GetHeld()
	note := "Cleared " + strs.Count(len(cleared), "system prompt") + "."
	if len(cleared) == 0 {
		out.Line("No system prompts were cleared.", tui.TonePlain)
	} else {
		out.Line(note+" Each cleared session will rebuild its prompt on the next message.", tui.ToneGood)
	}
	for _, id := range cleared {
		out.Line(plain(id)+": "+strs.Sentence(plain(found[id])), tui.TonePlain)
	}
	if len(held) == 0 {
		return tui.Outcome{Note: note}, false
	}
	out.Line("Skipped "+strs.Count(len(held), "session")+" currently running in another window, process, or the server:", tui.ToneWarn)
	for _, finding := range held {
		out.Line(plain(finding.GetId())+": "+strs.Sentence(plain(finding.GetReason())), tui.ToneWarn)
	}
	out.Line(heldRemedy, tui.TonePlain)
	return tui.Outcome{Note: note + " " + strs.Count(len(held), "session") + " held back.", Problems: true}, true
}

// rebuildHeld offers to rebuild prompts for the whole profile, reaching active sessions skipped during repair.
func (s *storage) rebuildHeld() {
	question := cards.Question{Text: "Rebuild prompts for the whole profile now? Every session, including active ones, will rebuild its " +
		"prompt on the next message and incur one prompt cache miss.", Verb: "Rebuild"}
	rebuild := func() tea.Cmd {
		s.hub.Busy("Marking sessions...")
		return tui.Call(s.hub, func() (*sessionsv1.RefreshPromptsResponse, error) {
			return s.service.RefreshPrompts(s.kit.Env.Ctx, &sessionsv1.RefreshPromptsRequest{Profile: s.profile})
		}, func(r *sessionsv1.RefreshPromptsResponse) tea.Cmd {
			return s.hub.Done(strs.Count(int(r.GetSessions()), "session") + " will rebuild their system prompts on their next message.")
		})
	}
	if page, ok := s.hub.Top().(*cards.Page); ok {
		page.Confirm(question, rebuild)
		return
	}
	s.list.Confirm(question, rebuild)
}

// Through consumes a streaming session RPC via tui.Stream and sets ErrCut if the stream ends before receiving Done.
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

// lineTone maps a protobuf Tone enum to a tui.Tone.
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

// gathered adapts a line callback to tui.Output for collecting streaming task output.
type gathered func(line string)

func (g gathered) Line(text string, _ tui.Tone)          { g(text) }
func (g gathered) Status(string)                         {}
func (g gathered) Table(_ []render.Column, _ [][]string) {}
func (g gathered) Markdown(text string)                  { g(text) }

// Facts forwards non-empty labeled facts to g as "Label: Value" lines.
func (g gathered) Facts(facts []render.Fact) {
	for _, f := range facts {
		if f.Value != "" {
			g(f.Label + ": " + f.Value)
		}
	}
}

// heldText formats a lock-contention confirmation prompt by sanitizing err and appending question.
func heldText(err error, question string) string {
	return drawable(lang.Reason(err)) + "\n" + question
}

// drawable sanitizes untrusted text for multi-line terminal display by stripping ANSI escape sequences, control characters, bidi
// overrides, and Unicode TAG characters.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain sanitizes untrusted text via drawable and collapses whitespace into a single line.
func plain(text string) string {
	return strs.Line(drawable(text))
}
