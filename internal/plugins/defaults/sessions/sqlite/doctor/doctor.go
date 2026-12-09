package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Name of the store the plugin registers
const store = "sqlite"

// Size past which the write-ahead log of the database was not merged back for long
const longLog = 64 << 20

// Seconds the quick integrity check of the database may run before the report calls it unfinished, so the doctor stays quick on a large
// database
const integrityDeadline = 30

// Longest the diagnosis of the database may take: the holder scans, the quick integrity check, the write check on a copy of a database
// another process writes to, and the full check for damage outside the search index
const diagnosisLimit = 10 * time.Minute

// What to do about damage outside the search index, which no repair in place mends
const rescueFix = "Rebuilding the search index can't mend this. Stop every other icebath on this computer, then see what can be rescued " +
	"with Rescue in /storage: it first shows what can be rescued without changing anything, then writes it into a new database and leaves " +
	"this one as it is. Do not restore a malformed-backup copy beside the database, because it holds the same damage."

// What to do about damage a repair in place mends
const repairFix = "Let the doctor repair it, or use Repair in /storage. A backup is made first."

type checks struct {
	stores *sessions.Registry
}

func Register(registry *doctor.Registry, stores *sessions.Registry) {
	registry.Register(checks{stores: stores})
}

// What is checked of the database file, for a profile whose sessions are kept in it
func (c checks) Checks(cfg *config.Config) []doctor.Check {
	if !strings.EqualFold(strings.TrimSpace(cfg.GetString(sessionsconfig.Store)), store) {
		return nil
	}
	return []doctor.Check{
		{Name: "sessions.sqlite.health", Title: "Session database health", Area: doctor.AreaStorage, Order: 12, Run: c.health},
		{Name: "sessions.sqlite.place", Title: "Session database file", Area: doctor.AreaStorage, Order: 13, Run: c.place},
		{Name: "sessions.sqlite.log", Title: "Session database log", Area: doctor.AreaStorage, Order: 14, Run: c.log},
		{Name: "sessions.sqlite.state", Title: "Session database state", Area: doctor.AreaStorage, Order: 15, Limit: diagnosisLimit,
			Run: c.state},
		{Name: "sessions.sqlite.crossed", Title: "Session profiles", Area: doctor.AreaStorage, Order: 16, Run: c.crossed},
		{Name: "sessions.sqlite.stats", Title: "Session database size", Area: doctor.AreaStorage, Order: 17, Run: c.stats},
	}
}

// Logical size past which the doctor calls the session database large: advice, never a rule
const largeStore = 1 << 30

// stats reports what the store statistics tell of the database file. A database that is not made yet has nothing to report, and the
// check makes no file
func (c checks) stats(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	path := file(cfg)
	if path == "" {
		return nil, nil
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	found, err := c.stores.Store(store)
	if err != nil {
		return nil, err
	}
	stats, err := found.Stats(ctx, "")
	if err != nil {
		return []doctor.Finding{{Status: doctor.Warn, Text: "The statistics of the session database can't be read", Detail: err.Error(),
			Key: "stats-unread"}}, nil
	}
	return statsFindings(stats), nil
}

// statsFindings turns the statistics into findings, each fact only as far as its read succeeded: the logical size, the pages, the free
// pages and the write-ahead log of the file, the messages and sessions it keeps with its journal mode, and the search tables it lists,
// none when it lists none and no finding when that read failed. A database past largeStore warns with the advice to delete old sessions
// automatically, and to rebuild the search index while a rebuild is pending, which compacts it (upstream _render_state_db_stats)
func statsFindings(stats *sessionsv1.StatsResponse) []doctor.Finding {
	var kept, size []string
	if n := stats.LogicalSizeBytes; n != nil {
		size = append(size, "logical size "+strs.Size(float64(*n)))
	}
	if n := stats.PageCount; n != nil {
		size = append(size, strs.Count(int(*n), "page"))
	}
	if n := stats.FreelistCount; n != nil {
		size = append(size, strconv.FormatInt(*n, 10)+" free")
	}
	if n := stats.WalSizeBytes; n != nil {
		size = append(size, "write-ahead log "+strs.Size(float64(*n)))
	}
	out := []doctor.Finding{}
	if len(size) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "The size of the session database file", Detail: strings.Join(size, ", "),
			Key: "stats-size"})
	}
	kept = append(kept, strs.Count(int(stats.GetMessages()), "message"), strs.Count(int(stats.GetSessions()), "session"))
	if mode := stats.GetJournalMode(); mode != "" {
		kept = append(kept, "journal mode "+mode)
	}
	out = append(out, doctor.Finding{Status: doctor.Note, Text: "What the session database keeps", Detail: strings.Join(kept, ", "),
		Key: "stats-rows"})
	if !stats.GetSearchTablesUnknown() {
		tables := "none"
		if listed := stats.GetSearchTables(); len(listed) > 0 {
			tables = strings.Join(listed, ", ")
		}
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "The search tables of the session database", Detail: tables,
			Key: "stats-search"})
	}
	if n := stats.LogicalSizeBytes; n != nil && *n > largeStore {
		fix := "Turn on Automatic cleanup in /settings under Session storage to delete old, unused sessions and bound its growth."
		if stats.GetRebuild().GetPending() || stats.GetSearchTeardownPending() {
			fix += " Then quit every other icebath on this computer and use Rebuild search in /storage, which compacts the search index."
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The session database is large", Detail: strs.Size(float64(*n)),
			Key: "large-store", Fix: fix})
	}
	return out
}

// File of the database the settings name, empty when they name none that is whole
func file(cfg *config.Config) string {
	path := fsx.ExpandHome(strings.TrimSpace(cfg.GetString(sqliteconfig.Path)))
	if path == "" || !filepath.IsAbs(path) {
		return ""
	}
	return filepath.Clean(path)
}

// Whether the database reads cleanly now, and whether this icebath found it damaged outside its search index. A damaged database is
// repaired when the user asks, after a backup, and the store then forgets the damage it found. A database that is not made yet is said so
func (c checks) health(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	found, err := c.stores.Store(store)
	if err != nil {
		return nil, err
	}
	health := found.Health()
	// The probe runs before the state is read, because a probe that meets structural damage latches the state
	probe := health.Probe(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := file(cfg)
	switch {
	case health.State() == sessions.StateCorrupt || probe.Detail == sessions.DetailCorrupt:
		return []doctor.Finding{{Status: doctor.Fail, Text: "The session database is damaged outside its search index", Detail: path,
			Key: "damaged", Fix: "Stop every other icebath on this computer, then let the doctor repair the database, or use Repair in " +
				"/storage. A backup is made first. When a repair can't mend it, see what can be rescued with Rescue in /storage, or " +
				"restore a backup.",
			Repair: func(ctx context.Context) (string, error) { return mend(ctx, found) }}}, nil
	case probe.Status == sessions.ProbeDegraded:
		return []doctor.Finding{{Status: doctor.Warn, Text: "The session database can't be read right now", Detail: probe.Detail,
			Key: "unreadable", Fix: "Check that the database file and its folder exist, that your user can read them and that the disk " +
				"holding them works, then run the doctor again. Another program that holds the file for long also stops the read."}}, nil
	case probe.Detail == sessions.DetailUninitialized:
		return []doctor.Finding{{Status: doctor.Note, Text: "The session database is made with the first session", Detail: path,
			Key: "uninitialized"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The session database reads cleanly", Detail: path}}, nil
}

// mend repairs the database after a backup. Once the repair mended the file, or found nothing to mend, the store lets go of the file and of
// the damage it found, so the store opens the file afresh and refuses nothing for the damage that is gone
func mend(ctx context.Context, found sessions.Store) (string, error) {
	var said []string
	err := found.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, Backup: true},
		func(line string, _ sessions.Tone) { said = append(said, strings.TrimSpace(line)) })
	if unneeded, ok := errors.AsType[*sessions.Unneeded](err); ok {
		said, err = []string{unneeded.Text}, nil
	}
	if err != nil {
		return "", err
	}
	if err := found.LetGo(); err != nil {
		return "", err
	}
	return strings.Join(said, " "), nil
}

// Whether the database is on a file system where its locks hold: one on a share in write-ahead mode is switched to the delete journal
func (c checks) place(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	path := file(cfg)
	if path == "" {
		return nil, nil
	}
	kind := doctor.Shared(filepath.Dir(path))
	if kind == "" || !strings.EqualFold(cfg.GetString(sqliteconfig.JournalMode), sqliteconfig.WAL) {
		return nil, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "The session database is on a " + kind + " file system in write-ahead mode",
		Detail: path, Key: "shared-wal",
		Fix: "Set Journal mode to Delete in /settings under Session storage › SQLite and switch the database with Journal mode in " +
			"/storage, or keep the file on a disk of this computer: the write-ahead log is not safe across computers.",
		Repair: func(ctx context.Context) (string, error) {
			if err := cfg.Set(sqliteconfig.JournalMode, sqliteconfig.Delete); err != nil {
				return "", err
			}
			found, err := c.stores.Store(store)
			if err != nil {
				return "", err
			}
			var said []string
			err = found.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_JOURNAL_MODE, Mode: sqliteconfig.Delete, Path: path},
				func(line string, _ sessions.Tone) { said = append(said, strings.TrimSpace(line)) })
			if err != nil {
				return "", err
			}
			return strings.Join(append([]string{"Set Journal mode to Delete."}, said...), " "), nil
		}}}, nil
}

// Whether the write-ahead log of the database was merged back lately: one grown large is merged back as the store is tidied
func (c checks) log(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	path := file(cfg)
	if path == "" {
		return nil, nil
	}
	info, err := os.Stat(path + "-wal")
	if err != nil || info.Size() < longLog {
		return nil, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "The write-ahead log of the session database is large", Key: "long-log",
		Detail: strs.Size(float64(info.Size())), Fix: "It shrinks once no other process holds the database. Stop every other icebath of " +
			"this computer, then optimize the store in /storage or let the doctor do it.",
		Repair: func(ctx context.Context) (string, error) {
			found, err := c.stores.Store(store)
			if err != nil {
				return "", err
			}
			var said []string
			err = found.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_OPTIMIZE},
				func(line string, _ sessions.Tone) { said = append(said, strings.TrimSpace(line)) })
			if err != nil {
				return "", err
			}
			return strings.Join(said, " "), nil
		}}}, nil
}

// What the store's diagnosis finds of its database file: the processes that have it open or that hold a removed write-ahead log of it,
// the quick integrity check, the write check, damage outside the search index, the journal mode, how the readers of this process did, and
// a rebuild of the search index that other processes keep waiting. While a process holds a removed log, nothing that opens the file runs.
// A database that is not made yet has nothing to find
func (c checks) state(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	path := file(cfg)
	if path == "" {
		return nil, nil
	}
	found, err := c.stores.Store(store)
	if err != nil {
		return nil, err
	}
	diagnosis, err := found.Admin().Diagnose(ctx, &sessionsv1.DiagnoseRequest{DeadlineSeconds: integrityDeadline, Profile: cfg.Profile()})
	if err != nil {
		return nil, err
	}
	if retired := diagnosis.GetDeletedSidecars(); len(retired) > 0 {
		return []doctor.Finding{holding(diagnosis), oldLog(retired)}, nil
	}
	if diagnosis.GetQuickCheck() == sessions.IntegrityAbsent {
		return nil, nil
	}
	findings := []doctor.Finding{holding(diagnosis), integrity(diagnosis, found)}
	if wrote, ok := writes(diagnosis, found, cfg.Profile()); ok {
		findings = append(findings, wrote)
	}
	findings = append(findings, journal(diagnosis))
	if read, ok := readers(path); ok {
		findings = append(findings, read)
	}
	return append(findings, rebuild(ctx, path, found)...), nil
}

// holding says how many processes have the database open, this one included, and names the other processes and what the scan could not
// inspect
func holding(d *sessionsv1.Diagnosis) doctor.Finding {
	text := "The processes that have the session database open can't be counted on this system"
	if d.GetHolderCountKnown() {
		text = counted(int(d.GetHolderCount()), "process", "has", "have") + " the session database open, this one included"
	}
	var named []string
	for _, h := range d.GetHolders() {
		if h.GetUnsure() || h.GetPid() <= 0 {
			named = append(named, "can't tell: "+h.GetTarget())
			continue
		}
		named = append(named, sqlitex.Describe(int(h.GetPid()))+" has "+filepath.Base(h.GetTarget()))
	}
	return doctor.Finding{Status: doctor.Note, Text: text, Detail: strings.Join(named, "; "), Key: "holders"}
}

// counted writes a count of the noun with the verb that agrees with it, such as 1 process has or 3 processes have
func counted(n int, noun, one, many string) string {
	if n == 1 {
		return strs.Count(n, noun) + " " + one
	}
	return strs.Count(n, noun) + " " + many
}

// oldLog fails the database while processes hold a removed write-ahead log of it, naming each process once
func oldLog(retired []*sessionsv1.StoreHolder) doctor.Finding {
	var named []string
	seen := map[int32]bool{}
	for _, h := range retired {
		if !seen[h.GetPid()] {
			seen[h.GetPid()] = true
			named = append(named, sqlitex.Describe(int(h.GetPid())))
		}
	}
	return doctor.Finding{Status: doctor.Fail, Text: counted(len(named), "process", "still holds", "still hold") +
		" a removed write-ahead log of the session database", Detail: strings.Join(named, "; "), Key: "old-log",
		Fix: "Every open of the session database is refused while they run, so the checks that open it were skipped. Quit those processes, " +
			"keep the -wal file and do not delete it yourself, then run the doctor again."}
}

// integrity reports the quick integrity check: no damage, a check that ran past its time or could not run, damage outside the search
// index, which only a rescue saves, and other damage, which the doctor repairs
func integrity(d *sessionsv1.Diagnosis, found sessions.Store) doctor.Finding {
	check := d.GetQuickCheck()
	switch {
	case check == sessions.IntegrityOK:
		return doctor.Finding{Status: doctor.Good, Text: "The quick integrity check found no damage", Key: "integrity"}
	case strings.HasPrefix(check, sessions.IntegrityIncomplete):
		return doctor.Finding{Status: doctor.Note, Text: "The quick integrity check did not finish in " + strconv.Itoa(integrityDeadline) +
			" seconds", Detail: check, Key: "integrity-incomplete", Fix: "A large database takes longer to check. Repair in /storage runs " +
			"the whole check before it changes anything."}
	case strings.HasPrefix(check, sessions.IntegrityFailed):
		return doctor.Finding{Status: doctor.Warn, Text: "The quick integrity check could not run", Detail: check, Key: "integrity-unavailable",
			Fix: "Check that the database file and its folder exist and that your user can read them, then run the doctor again. Another " +
				"program that holds the file for long also stops the check."}
	case d.GetStructuralDamage():
		return doctor.Finding{Status: doctor.Fail, Text: "The quick integrity check found damage outside the search index", Detail: check,
			Key: "integrity-damage", Fix: rescueFix}
	}
	return doctor.Finding{Status: doctor.Fail, Text: "The quick integrity check found damage", Detail: check, Key: "integrity-damage",
		Fix: repairFix, Repair: func(ctx context.Context) (string, error) { return mend(ctx, found) }}
}

// writes reports the write check, false when it did not run. A check that could not run warns with why, and one skipped for a large
// database that another process writes to is a note that /doctor fix runs it on a copy. Only a write that failed goes on to damage:
// outside the search index only a rescue saves the sessions, and otherwise the doctor repairs the database
func writes(d *sessionsv1.Diagnosis, found sessions.Store, profile string) (doctor.Finding, bool) {
	reason := d.GetWriteHealth()
	switch {
	case d.GetWriteUnavailable():
		return doctor.Finding{Status: doctor.Warn, Text: "The session database write check could not run", Detail: reason,
			Key: "write-unavailable"}, true
	case reason == sessions.WriteProbeSkipped:
		return doctor.Finding{Status: doctor.Note, Text: "The session database write check was skipped", Detail: reason, Key: "write-skipped",
			Repair: func(ctx context.Context) (string, error) { return probeWrites(ctx, found, profile) }}, true
	case d.GetWriteHealthy():
		return doctor.Finding{Status: doctor.Good, Text: "The session database takes writes", Key: "writes"}, true
	case reason == "":
		return doctor.Finding{}, false
	case d.GetStructuralDamage():
		return doctor.Finding{Status: doctor.Fail, Text: "The session database is damaged outside its search index", Detail: reason,
			Key: "write-structural", Fix: rescueFix}, true
	}
	return doctor.Finding{Status: doctor.Fail, Text: "The session database refuses writes to its search index", Detail: reason,
		Key: "write-failing", Fix: repairFix, Repair: func(ctx context.Context) (string, error) { return mend(ctx, found) }}, true
}

// probeWrites runs the write check that the report skipped, on a copy of the database even when it is large, and repairs the database
// when the check finds a write failing outside structural damage
func probeWrites(ctx context.Context, found sessions.Store, profile string) (string, error) {
	d, err := found.Admin().Diagnose(ctx, &sessionsv1.DiagnoseRequest{ShouldFix: true, DeadlineSeconds: integrityDeadline, Profile: profile})
	if err != nil {
		return "", err
	}
	reason := d.GetWriteHealth()
	switch {
	case len(d.GetDeletedSidecars()) > 0:
		return "", errors.New("Processes still hold a removed write-ahead log of the session database, so the write check did not run. " +
			"Quit them, then run the doctor again.")
	case d.GetQuickCheck() == sessions.IntegrityAbsent:
		return "There is no session database to check yet.", nil
	case d.GetWriteUnavailable():
		return "", fmt.Errorf("The session database write check could not run: %s", strs.Sentence(reason))
	case d.GetWriteHealthy():
		return "The write check ran, and the session database takes writes.", nil
	case d.GetStructuralDamage():
		return "", fmt.Errorf("The write check failed (%s), and the session database is damaged outside its search index. %s", reason,
			rescueFix)
	}
	said, err := mend(ctx, found)
	if err != nil {
		return "", err
	}
	return strs.Full("The write check failed ("+reason+"), so the doctor repaired the session database") + " " + said, nil
}

// journal notes the journal mode of the database and when a write last landed in it
func journal(d *sessionsv1.Diagnosis) doctor.Finding {
	text := "The journal mode of the session database can't be read"
	if mode := d.GetJournalMode(); mode != "" {
		text = "The session database writes in the " + mode + " journal mode"
	}
	detail := ""
	if d.GetChangeStampKnown() {
		detail = "last written " + time.Unix(0, d.GetChangeStamp()).Format("2006-01-02 15:04:05")
	}
	return doctor.Finding{Status: doctor.Note, Text: text, Detail: detail, Key: "journal"}
}

// readers notes how the readers of the database did in this process while a store had it open, false when no store has it open
func readers(path string) (doctor.Finding, bool) {
	resolved := fsx.Resolved(path)
	for _, pool := range sqlitesessions.ReadPools() {
		if pool.Path != resolved {
			continue
		}
		detail := fmt.Sprintf("%s in use now, %d at most at once of %d, longest wait %s", counted(pool.InUse, "reader", "is", "are"), pool.Peak,
			pool.Cap, strs.Span(pool.Longest.Round(time.Millisecond)))
		if pool.Unserved > 0 {
			detail += ", " + counted(int(pool.Unserved), "read", "was", "were") + " called off while waiting"
		}
		return doctor.Finding{Status: doctor.Note, Text: strs.Count(int(pool.Reads), "read") + " of the session database in this process, " +
			strconv.FormatInt(pool.Waits, 10) + " of them waited for a reader", Detail: detail, Key: "readers"}, true
	}
	return doctor.Finding{}, false
}

// Most sessions or routes that a finding about profile crossings names in its detail, before it counts the rest
const crossedNamed = 5

// outcome is what a repair did to one thing it settled, as the report counts it: the noun for the thing, and the words that follow the
// count for one and for several
type outcome struct{ noun, one, many string }

// What the repairs of profile crossings do to one session or one route
var (
	unparented = outcome{"session", "was detached from its parent", "were detached from their parents"}
	relabelled = outcome{"session", "moved to the profile its chat key belongs to", "moved to the profiles their chat keys belong to"}
	stayed     = outcome{"session", "stayed and took its chat key and its routes into its profile",
		"stayed and took their chat keys and their routes into their profiles"}
	unrouted = outcome{"route", "was dropped", "were dropped"}
)

// crossed reports where the database crosses profiles, as far as this profile takes part: sessions with a parent in another profile,
// sessions that a chat route of another profile leads into, and sessions with a chat key in the namespace of another profile. It also
// reports the routes kept in the namespace of a profile that does not exist, which no chat app reads, whatever profile runs the doctor.
// Each repair settles one session or one route at a time, so a session that another process runs fails alone and the rest are settled. A
// database that is not made yet crosses nothing, and the check makes no file
func (c checks) crossed(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if file(cfg) == "" {
		return nil, nil
	}
	found, err := c.stores.Store(store)
	if err != nil {
		return nil, err
	}
	admin := found.Admin()
	crossed, err := admin.Crossed(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := admin.RoutingRows(ctx)
	if err != nil {
		return nil, err
	}
	own := cfg.Profile()
	claimed := func(name string) bool { return name == profile.Default || cfg.Exists(name) }
	var findings []doctor.Finding
	if parents := touching(crossed.Parents, own); len(parents) > 0 {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Key: "crossed-parents",
			Text: counted(len(parents), "session", "has its parent", "have their parents") + " in another profile",
			Detail: sample(parents, func(c sessions.Crossing) string {
				return c.Session + " on " + c.Profile + ", parent " + c.Parent + " on " + c.ParentProfile
			}),
			Fix: "A session takes its working folder and the facts of its chat from its parent, so a parent in another profile carries them " +
				"across profiles. The doctor detaches each session from its parent, and each one keeps its messages and stays in its profile.",
			Repair: func(ctx context.Context) (string, error) {
				return settle(parents, crossingOf, func(c sessions.Crossing) (outcome, error) {
					n, err := admin.Sever(ctx, []string{c.Session})
					if err != nil || n == 0 {
						return outcome{}, err
					}
					return unparented, nil
				})
			}})
	}
	// rekey settles a session whose chat key or route names another profile: the session moves to the profile its chat key belongs to,
	// and when that profile is its own or does not exist, it stays and its chat key and the routes into it move into its profile
	rekey := func(ctx context.Context) func(sessions.Crossing) (outcome, error) {
		return func(c sessions.Crossing) (outcome, error) {
			n, err := admin.Relabel(ctx, []string{c.Session})
			switch {
			case err != nil:
				return outcome{}, err
			case n > 0:
				return relabelled, nil
			}
			session, err := found.Get(ctx, c.Session)
			switch {
			case errors.Is(err, sessions.ErrNotFound):
				return outcome{}, nil
			case err != nil:
				return outcome{}, err
			case session.GetProfile() != c.Profile:
				// An earlier repair moved the session with its conversation, which settled it
				return outcome{}, nil
			}
			if err := found.Move(ctx, c.Session, c.Profile); err != nil {
				return outcome{}, err
			}
			return stayed, nil
		}
	}
	if routed := touching(crossed.Routed, own); len(routed) > 0 {
		// A session that routes of several profiles reach is one crossing for each of them, and is counted and settled once
		reached := bySession(routed)
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Key: "crossed-routes",
			Text: counted(len(reached), "session", "is", "are") + " reached by a chat route of another profile",
			Detail: sample(routed, func(c sessions.Crossing) string {
				return c.Session + " on " + c.Profile + ", routed from " + c.KeyProfile
			}),
			Fix: "A chat of one profile talks to a session of another. The doctor moves each session to the profile its chat key belongs to, " +
				"with its conversation. A session whose chat key belongs to its own profile, or to a profile that does not exist, stays where " +
				"it is, and the routes into it move into its profile, where a route the profile has for the same chat wins.",
			Repair: func(ctx context.Context) (string, error) { return settle(reached, crossingOf, rekey(ctx)) }})
	}
	if keyed := touching(crossed.Mislabelled, own); len(keyed) > 0 {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Key: "crossed-keys",
			Text: counted(len(keyed), "session", "carries", "carry") + " the chat key of another profile",
			Detail: sample(keyed, func(c sessions.Crossing) string {
				return c.Session + " on " + c.Profile + ", key of " + c.KeyProfile
			}),
			Fix: "The chat apps look for such a session in the profile its chat key belongs to, and never find it there. The doctor moves each " +
				"session to that profile, with its conversation. When that profile does not exist, the session stays and its chat key moves " +
				"into its own profile.",
			Repair: func(ctx context.Context) (string, error) { return settle(keyed, crossingOf, rekey(ctx)) }})
	}
	if stray := strayRoutes(rows, crossed.Routed, claimed); len(stray) > 0 {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Key: "stray-routes",
			Text:   counted(len(stray), "chat route", "belongs", "belong") + " to a profile that does not exist",
			Detail: sample(stray, routeOf),
			Fix: "No chat app reads these routes. The doctor drops them. To keep them, make the profile again in /profiles before you let " +
				"the doctor repair this.",
			Repair: func(ctx context.Context) (string, error) {
				return settle(stray, routeOf, func(row sessions.RoutingRow) (outcome, error) {
					// The route is dropped as the check saw it, and one written since, or one of a profile made again since, stays
					current, ok, err := admin.RoutingRow(ctx, row.Scope, []string{row.Key})
					if err != nil || !ok || current.Entry != row.Entry {
						return outcome{}, err
					}
					if owner, _ := sqlitesessions.KeyProfile(row.Key); claimed(owner) {
						return outcome{}, nil
					}
					n, err := admin.DropRoutingRows(ctx, []sessions.RoutingRow{row})
					if err != nil || n == 0 {
						return outcome{}, err
					}
					return unrouted, nil
				})
			}})
	}
	if len(findings) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "No session crosses into another profile", Key: "crossed"}}, nil
	}
	return findings, nil
}

// touching returns the crossings that the profile takes part in: as the profile of the session, of its chat key or route, or of its parent
func touching(list []sessions.Crossing, own string) []sessions.Crossing {
	var out []sessions.Crossing
	for _, c := range list {
		if c.Profile == own || c.KeyProfile == own || c.ParentProfile == own {
			out = append(out, c)
		}
	}
	return out
}

// bySession returns the first crossing of each session, in the order of the list
func bySession(list []sessions.Crossing) []sessions.Crossing {
	seen := map[string]bool{}
	var out []sessions.Crossing
	for _, c := range list {
		if !seen[c.Session] {
			seen[c.Session] = true
			out = append(out, c)
		}
	}
	return out
}

// strayRoutes returns the routing rows in the namespace of a profile that does not exist, apart from those that lead into a session of
// another profile, which the routed crossings settle
func strayRoutes(rows []sessions.RoutingRow, routed []sessions.Crossing, claimed func(string) bool) []sessions.RoutingRow {
	reached := map[[2]string]bool{}
	for _, c := range routed {
		reached[[2]string{c.Session, c.KeyProfile}] = true
	}
	var out []sessions.RoutingRow
	for _, row := range rows {
		owner, ok := sqlitesessions.KeyProfile(row.Key)
		if !ok || claimed(owner) || reached[[2]string{routedSession(row.Entry), owner}] {
			continue
		}
		out = append(out, row)
	}
	return out
}

// routedSession returns the session that a routing entry names as text, and an empty id when it names none
func routedSession(entry string) string {
	var fields map[string]any
	if json.Unmarshal([]byte(entry), &fields) != nil {
		return ""
	}
	session, _ := fields[sessions.RouteSessionField].(string)
	return session
}

// crossingOf names a crossing by its session
func crossingOf(c sessions.Crossing) string {
	return c.Session
}

// routeOf names a routing row by its chat key, and by its scope too when it has one
func routeOf(row sessions.RoutingRow) string {
	if row.Scope == "" {
		return row.Key
	}
	return row.Key + " in " + row.Scope
}

// sample lists the first crossedNamed items as text writes them, and counts the rest
func sample[T any](items []T, text func(T) string) string {
	var out []string
	for i, item := range items {
		if i == crossedNamed {
			out = append(out, "and "+strconv.Itoa(len(items)-crossedNamed)+" more")
			break
		}
		out = append(out, text(item))
	}
	return strings.Join(out, "; ")
}

// settle runs fix on each item in turn and says what the fixes did, each outcome with how many items had it, in the order the outcomes
// first came. A failure stops only its own item, which label names, and the failures come back as one error once the rest were settled
func settle[T any](items []T, label func(T) string, fix func(T) (outcome, error)) (string, error) {
	done := map[outcome]int{}
	var order []outcome
	var failed []string
	for _, item := range items {
		did, err := fix(item)
		switch {
		case err != nil:
			failed = append(failed, label(item)+": "+strs.Sentence(err.Error()))
		case did != (outcome{}):
			if done[did] == 0 {
				order = append(order, did)
			}
			done[did]++
		}
	}
	var said []string
	for _, did := range order {
		words := did.many
		if done[did] == 1 {
			words = did.one
		}
		said = append(said, strs.Count(done[did], did.noun)+" "+words+".")
	}
	if len(failed) > 0 {
		return "", errors.New(strings.Join(append(said, "These could not be settled: "+strings.Join(failed, " ")), " "))
	}
	if len(said) == 0 {
		return "Nothing was left to settle.", nil
	}
	return strings.Join(said, " "), nil
}

// rebuild reports a search index set aside after damage: a rebuild that other processes keep waiting, futile once the same processes held
// it through every recent wait, and otherwise an index the doctor rebuilds. A state that can't be read warns with why
func rebuild(ctx context.Context, path string, found sessions.Store) []doctor.Finding {
	detached, deferred, err := sqlitesessions.RebuildDeferral(ctx, path)
	switch {
	case err != nil:
		return []doctor.Finding{{Status: doctor.Warn, Text: "The state of the session search index can't be read", Detail: err.Error(),
			Key: "search-state"}}
	case deferred != nil:
		pids := make([]string, len(deferred.Holders))
		for i, pid := range deferred.Holders {
			pids[i] = sqlitex.Describe(pid)
		}
		named := strings.Join(pids, "; ")
		if named == "" {
			named = "processes not known"
		}
		if deferred.Futile {
			return []doctor.Finding{{Status: doctor.Warn, Text: "The same processes kept the session search index from its rebuild through " +
				strs.Count(int(deferred.HoldersAttempts), "wait") + " in a row, so waiting for them is futile", Detail: named,
				Key: "rebuild-blocked", Fix: "Quit only the processes listed. The icebath server keeps running, and its own retry rebuilds " +
					"the index soon after they quit."}}
		}
		return []doctor.Finding{{Status: doctor.Warn, Text: "Other processes kept the session search index from its rebuild " +
			strs.Count(int(deferred.Attempts), "time"), Detail: named, Key: "rebuild-blocked", Fix: "Quit the processes listed, and the " +
			"icebath server's own retry rebuilds the index, or quit every one of them and use Rebuild search in /storage."}}
	case detached:
		return []doctor.Finding{{Status: doctor.Warn, Text: "The session search index is set aside after damage, so searches read every " +
			"message", Key: "search-detached", Fix: "The icebath server rebuilds it in the background. Let the doctor rebuild it now, or " +
			"use Rebuild search in /storage.",
			Repair: func(ctx context.Context) (string, error) {
				var said []string
				err := found.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_OPTIMIZE_STORAGE},
					func(line string, _ sessions.Tone) { said = append(said, strings.TrimSpace(line)) })
				if unneeded, ok := errors.AsType[*sessions.Unneeded](err); ok {
					return unneeded.Text, nil
				}
				if err != nil {
					return "", err
				}
				return strings.Join(said, " "), nil
			}}}
	}
	return nil
}
