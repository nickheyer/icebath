package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// store is the sessions store name registered by this plugin.
const store = "sqlite"

// longLog is the WAL size threshold (64 MiB) that triggers a checkpoint warning.
const longLog = 64 << 20

// integrityDeadline caps quick integrity checks in seconds so doctor stays responsive on large databases.
const integrityDeadline = 30

// diagnosisLimit bounds the full database diagnosis step.
const diagnosisLimit = 10 * time.Minute

// rescueFix advises how to recover from structural corruption outside the FTS index.
const rescueFix = "Rebuilding the search index cannot fix this. Stop all other icebath processes, then use Rescue in /storage to " +
	"preview and copy recoverable sessions into a new database without modifying this file. Do not restore a malformed-backup copy " +
	"because it contains the same corruption."

// repairFix advises how to repair FTS or non-structural damage.
const repairFix = "Run doctor repair or use Repair in /storage. A backup is created before any changes."

type checks struct {
	stores *sessions.Registry
}

func Register(registry *doctor.Registry, stores *sessions.Registry) {
	registry.Register(checks{stores: stores})
}

// Checks returns storage doctor checks when the SQLite session store is active.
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

// largeStore is the database size threshold (1 GiB) for a size advisory.
const largeStore = 1 << 30

// stats reports session database size and row metrics without creating a missing file.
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
		return []doctor.Finding{{Status: doctor.Warn, Text: "Session database statistics could not be read", Detail: err.Error(),
			Key: "stats-unread"}}, nil
	}
	return statsFindings(stats), nil
}

// statsFindings formats database size, row counts, search tables, and large-store advisories from available stats fields.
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
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Session database size", Detail: strings.Join(size, ", "),
			Key: "stats-size"})
	}
	kept = append(kept, strs.Count(int(stats.GetMessages()), "message"), strs.Count(int(stats.GetSessions()), "session"))
	if mode := stats.GetJournalMode(); mode != "" {
		kept = append(kept, "journal mode "+mode)
	}
	out = append(out, doctor.Finding{Status: doctor.Note, Text: "Session database contents", Detail: strings.Join(kept, ", "),
		Key: "stats-rows"})
	if !stats.GetSearchTablesUnknown() {
		tables := "none"
		if listed := stats.GetSearchTables(); len(listed) > 0 {
			tables = strings.Join(listed, ", ")
		}
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Session search tables", Detail: tables,
			Key: "stats-search"})
	}
	if n := stats.LogicalSizeBytes; n != nil && *n > largeStore {
		fix := "Enable Automatic cleanup in /settings under Session storage to remove old sessions and limit growth."
		if stats.GetRebuild().GetPending() || stats.GetSearchTeardownPending() {
			fix += " Then stop all other icebath processes and run Rebuild search in /storage to compact the search index."
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Session database is large", Detail: strs.Size(float64(*n)),
			Key: "large-store", Fix: fix})
	}
	return out
}

// file returns the cleaned absolute database path from config, or "" if unset or relative.
func file(cfg *config.Config) string {
	path := fsx.ExpandHome(strings.TrimSpace(cfg.GetString(sqliteconfig.Path)))
	if path == "" || !filepath.IsAbs(path) {
		return ""
	}
	return filepath.Clean(path)
}

// health checks whether the session database is readable and free of structural corruption.
func (c checks) health(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	found, err := c.stores.Store(store)
	if err != nil {
		return nil, err
	}
	health := found.Health()
	// Run the probe before reading state because probing latches detected structural corruption.
	probe := health.Probe(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := file(cfg)
	switch {
	case health.State() == sessions.StateCorrupt || probe.Detail == sessions.DetailCorrupt:
		return []doctor.Finding{{Status: doctor.Fail, Text: "Session database has structural corruption", Detail: path,
			Key: "damaged", Fix: "Stop all other icebath processes, then run doctor repair or use Repair in /storage (a backup is created " +
				"first). If repair fails, use Rescue in /storage or restore a backup.",
			Repair: func(ctx context.Context) (string, error) { return mend(ctx, found) }}}, nil
	case probe.Status == sessions.ProbeDegraded:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Session database is currently unreadable", Detail: probe.Detail,
			Key: "unreadable", Fix: "Verify the database file and directory exist and are readable on a healthy disk, then run doctor " +
				"again. Another process holding the file open may also block reads."}}, nil
	case probe.Detail == sessions.DetailUninitialized:
		return []doctor.Finding{{Status: doctor.Note, Text: "Session database will be created on the first session", Detail: path,
			Key: "uninitialized"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Session database is healthy", Detail: path}}, nil
}

// mend backs up and repairs the database, then calls LetGo to clear cached corruption state.
func mend(ctx context.Context, found sessions.Store) (string, error) {
	var lines []string
	err := found.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, Backup: true},
		func(line string, _ sessions.Tone) { lines = append(lines, strings.TrimSpace(line)) })
	if unneeded, ok := errors.AsType[*sessions.Unneeded](err); ok {
		lines, err = []string{unneeded.Text}, nil
	}
	if err != nil {
		return "", err
	}
	if err := found.LetGo(); err != nil {
		return "", err
	}
	return strings.Join(lines, " "), nil
}

// place warns if a WAL-mode database resides on a shared filesystem.
func (c checks) place(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	path := file(cfg)
	if path == "" {
		return nil, nil
	}
	kind := doctor.Shared(filepath.Dir(path))
	if kind == "" || !strings.EqualFold(cfg.GetString(sqliteconfig.JournalMode), sqliteconfig.WAL) {
		return nil, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Session database uses WAL mode on a " + kind + " filesystem",
		Detail: path, Key: "shared-wal",
		Fix: "Set Journal mode to Delete in /settings under Session storage › SQLite and convert the database with Journal mode in " +
			"/storage, or move the file to a local disk. WAL mode is unsafe across hosts.",
		Repair: func(ctx context.Context) (string, error) {
			if err := cfg.Set(sqliteconfig.JournalMode, sqliteconfig.Delete); err != nil {
				return "", err
			}
			found, err := c.stores.Store(store)
			if err != nil {
				return "", err
			}
			var lines []string
			err = found.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_JOURNAL_MODE, Mode: sqliteconfig.Delete, Path: path},
				func(line string, _ sessions.Tone) { lines = append(lines, strings.TrimSpace(line)) })
			if err != nil {
				return "", err
			}
			return strings.Join(append([]string{"Set Journal mode to Delete."}, lines...), " "), nil
		}}}, nil
}

// log warns when the write-ahead log exceeds longLog and offers optimization to checkpoint it.
func (c checks) log(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	path := file(cfg)
	if path == "" {
		return nil, nil
	}
	info, err := os.Stat(path + "-wal")
	if err != nil || info.Size() < longLog {
		return nil, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Session database write-ahead log is large", Key: "long-log",
		Detail: strs.Size(float64(info.Size())), Fix: "Stop all other icebath processes so the file can shrink, then run Optimize in " +
			"/storage or let doctor run it.",
		Repair: func(ctx context.Context) (string, error) {
			found, err := c.stores.Store(store)
			if err != nil {
				return "", err
			}
			var lines []string
			err = found.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_OPTIMIZE},
				func(line string, _ sessions.Tone) { lines = append(lines, strings.TrimSpace(line)) })
			if err != nil {
				return "", err
			}
			return strings.Join(lines, " "), nil
		}}}, nil
}

// state runs database diagnostics including open holders, integrity check, write probe, journal mode, reader pool stats, and deferred search rebuilds.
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

// holding reports processes currently keeping the session database open.
func holding(d *sessionsv1.Diagnosis) doctor.Finding {
	text := "Processes holding the session database open could not be counted on this system"
	if d.GetHolderCountKnown() {
		text = counted(int(d.GetHolderCount()), "process", "has", "have") + " the session database open (including this process)"
	}
	var named []string
	for _, h := range d.GetHolders() {
		if h.GetUnsure() || h.GetPid() <= 0 {
			named = append(named, "unknown: "+h.GetTarget())
			continue
		}
		named = append(named, sqlitex.Describe(int(h.GetPid()))+" -> "+filepath.Base(h.GetTarget()))
	}
	return doctor.Finding{Status: doctor.Note, Text: text, Detail: strings.Join(named, "; "), Key: "holders"}
}

// counted formats a singular or plural count with its matching verb.
func counted(n int, noun, one, many string) string {
	if n == 1 {
		return strs.Count(n, noun) + " " + one
	}
	return strs.Count(n, noun) + " " + many
}

// oldLog reports processes holding a deleted write-ahead log file.
func oldLog(retired []*sessionsv1.StoreHolder) doctor.Finding {
	var named []string
	seen := map[int32]bool{}
	for _, h := range retired {
		if !seen[h.GetPid()] {
			seen[h.GetPid()] = true
			named = append(named, sqlitex.Describe(int(h.GetPid())))
		}
	}
	return doctor.Finding{Status: doctor.Fail, Text: counted(len(named), "process", "still has open", "still have open") +
		" a deleted write-ahead log", Detail: strings.Join(named, "; "), Key: "old-log",
		Fix: "Opening the database is blocked while these processes run, so dependent checks were skipped. Quit those processes (do not " +
			"delete the -wal file manually), then run doctor again."}
}

// integrity reports the quick integrity check result and offers repair for FTS-only damage.
func integrity(d *sessionsv1.Diagnosis, found sessions.Store) doctor.Finding {
	check := d.GetQuickCheck()
	switch {
	case check == sessions.IntegrityOK:
		return doctor.Finding{Status: doctor.Good, Text: "Quick integrity check passed", Key: "integrity"}
	case strings.HasPrefix(check, sessions.IntegrityIncomplete):
		return doctor.Finding{Status: doctor.Note, Text: "Quick integrity check timed out after " + strconv.Itoa(integrityDeadline) +
			" seconds", Detail: check, Key: "integrity-incomplete", Fix: "Large databases take longer to check. Repair in /storage runs " +
			"a full check before making changes."}
	case strings.HasPrefix(check, sessions.IntegrityFailed):
		return doctor.Finding{Status: doctor.Warn, Text: "Quick integrity check could not run", Detail: check, Key: "integrity-unavailable",
			Fix: "Verify the database file and directory exist and are readable, then run doctor again. Another process holding the file " +
				"may also block the check."}
	case d.GetStructuralDamage():
		return doctor.Finding{Status: doctor.Fail, Text: "Quick integrity check found structural corruption", Detail: check,
			Key: "integrity-damage", Fix: rescueFix}
	}
	return doctor.Finding{Status: doctor.Fail, Text: "Quick integrity check found damage", Detail: check, Key: "integrity-damage",
		Fix: repairFix, Repair: func(ctx context.Context) (string, error) { return mend(ctx, found) }}
}

// writes reports write-probe results and offers repair or copy-based probing when skipped.
func writes(d *sessionsv1.Diagnosis, found sessions.Store, profile string) (doctor.Finding, bool) {
	reason := d.GetWriteHealth()
	switch {
	case d.GetWriteUnavailable():
		return doctor.Finding{Status: doctor.Warn, Text: "Session database write check could not run", Detail: reason,
			Key: "write-unavailable"}, true
	case reason == sessions.WriteProbeSkipped:
		return doctor.Finding{Status: doctor.Note, Text: "Session database write check was skipped", Detail: reason, Key: "write-skipped",
			Repair: func(ctx context.Context) (string, error) { return probeWrites(ctx, found, profile) }}, true
	case d.GetWriteHealthy():
		return doctor.Finding{Status: doctor.Good, Text: "Session database accepts writes", Key: "writes"}, true
	case reason == "":
		return doctor.Finding{}, false
	case d.GetStructuralDamage():
		return doctor.Finding{Status: doctor.Fail, Text: "Session database has structural corruption", Detail: reason,
			Key: "write-structural", Fix: rescueFix}, true
	}
	return doctor.Finding{Status: doctor.Fail, Text: "Session database search index rejects writes", Detail: reason,
		Key: "write-failing", Fix: repairFix, Repair: func(ctx context.Context) (string, error) { return mend(ctx, found) }}, true
}

// probeWrites runs the skipped write probe on a database copy and repairs non-structural damage.
func probeWrites(ctx context.Context, found sessions.Store, profile string) (string, error) {
	d, err := found.Admin().Diagnose(ctx, &sessionsv1.DiagnoseRequest{ShouldFix: true, DeadlineSeconds: integrityDeadline, Profile: profile})
	if err != nil {
		return "", err
	}
	reason := d.GetWriteHealth()
	switch {
	case len(d.GetDeletedSidecars()) > 0:
		return "", errors.New("Processes still hold a deleted write-ahead log, so the write check was skipped. Quit them and run doctor again.")
	case d.GetQuickCheck() == sessions.IntegrityAbsent:
		return "No session database exists yet.", nil
	case d.GetWriteUnavailable():
		return "", fmt.Errorf("Session database write check could not run: %s", strs.Sentence(reason))
	case d.GetWriteHealthy():
		return "Write check passed; the session database accepts writes.", nil
	case d.GetStructuralDamage():
		return "", fmt.Errorf("Write check failed (%s) due to structural corruption. %s", reason, rescueFix)
	}
	summary, err := mend(ctx, found)
	if err != nil {
		return "", err
	}
	return strs.Full("Write check failed ("+reason+"); doctor repaired the session database.") + " " + summary, nil
}

// journal reports the active journal mode and last modification timestamp.
func journal(d *sessionsv1.Diagnosis) doctor.Finding {
	text := "Session database journal mode could not be read"
	if mode := d.GetJournalMode(); mode != "" {
		text = "Session database journal mode is " + mode
	}
	detail := ""
	if d.GetChangeStampKnown() {
		detail = "last written " + time.Unix(0, d.GetChangeStamp()).Format("2006-01-02 15:04:05")
	}
	return doctor.Finding{Status: doctor.Note, Text: text, Detail: detail, Key: "journal"}
}

// readers reports in-process SQLite reader pool metrics when the store is open.
func readers(path string) (doctor.Finding, bool) {
	resolved := fsx.Resolved(path)
	for _, pool := range sqlitesessions.ReadPools() {
		if pool.Path != resolved {
			continue
		}
		detail := fmt.Sprintf("%s currently in use, peak %d of %d, max wait %s", counted(pool.InUse, "reader", "is", "are"), pool.Peak,
			pool.Cap, strs.Span(pool.Longest.Round(time.Millisecond)))
		if pool.Unserved > 0 {
			detail += fmt.Sprintf(", %d canceled while waiting", pool.Unserved)
		}
		return doctor.Finding{Status: doctor.Note, Text: strs.Count(int(pool.Reads), "read") + " in this process (" +
			strconv.FormatInt(pool.Waits, 10) + " waited for a reader)", Detail: detail, Key: "readers"}, true
	}
	return doctor.Finding{}, false
}

// crossedNamed caps the number of crossed items listed in finding details.
const crossedNamed = 5

// outcome formats singular and plural summary phrases for a repair action.
type outcome struct{ noun, one, many string }

// Repair summary phrases for cross-profile session and route fixes.
var (
	unparented = outcome{"session", "was detached from its parent", "were detached from their parents"}
	relabelled = outcome{"session", "moved to the profile matching its chat key", "moved to the profiles matching their chat keys"}
	stayed     = outcome{"session", "retained its profile and migrated its chat key and routes",
		"retained their profiles and migrated their chat keys and routes"}
	unrouted  = outcome{"route", "was removed", "were removed"}
	retopiced = outcome{"topic", "moved to the profile matching its chat key", "moved to the profiles matching their chat keys"}
)

// crossed detects cross-profile sessions, routes, and orphaned routes for missing profiles, offering per-item repairs.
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
	// Every repair of this check runs after one snapshot of the store, so a wrong move can be undone by restoring it.
	var snap struct {
		sync.Once
		err error
	}
	guarded := func(repair func(ctx context.Context) (string, error)) func(ctx context.Context) (string, error) {
		return func(ctx context.Context) (string, error) {
			snap.Do(func() { _, snap.err = admin.Preflight(ctx) })
			if snap.err != nil {
				return "", fmt.Errorf("No repair was made because the session database could not be snapshotted first. %s",
					strs.Sentence(snap.err.Error()))
			}
			return repair(ctx)
		}
	}
	var findings []doctor.Finding
	if parents := touching(crossed.Parents, own); len(parents) > 0 {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Key: "crossed-parents",
			Text: counted(len(parents), "session", "has a parent", "have parents") + " in another profile",
			Detail: sample(parents, func(c sessions.Crossing) string {
				return c.Session + " on " + c.Profile + ", parent " + c.Parent + " on " + c.ParentProfile
			}),
			Fix: "Sessions inherit working directory and chat context from their parent. Doctor detaches each session from its parent " +
				"while keeping its messages and profile.",
			Repair: guarded(func(ctx context.Context) (string, error) {
				return settle(parents, crossingOf, func(c sessions.Crossing) (outcome, error) {
					n, err := admin.Sever(ctx, []string{c.Session})
					if err != nil || n == 0 {
						return outcome{}, err
					}
					return unparented, nil
				})
			})})
	}
	// rekey moves a session to its chat key's profile, or migrates its chat key and routes into its current profile if that profile does not exist.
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
				// An earlier repair already moved the session with its conversation.
				return outcome{}, nil
			}
			if err := found.Move(ctx, c.Session, c.Profile); err != nil {
				return outcome{}, err
			}
			return stayed, nil
		}
	}
	if routed := touching(crossed.Routed, own); len(routed) > 0 {
		// Deduplicate sessions referenced by routes from multiple profiles.
		reached := bySession(routed)
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Key: "crossed-routes",
			Text: counted(len(reached), "session", "is", "are") + " targeted by a chat route in another profile",
			Detail: sample(routed, func(c sessions.Crossing) string {
				return c.Session + " on " + c.Profile + ", routed from " + c.KeyProfile
			}),
			Fix: "A chat in one profile routes to a session in another. Doctor moves each session to the profile matching its chat key, " +
				"or moves the routes into the session's profile if the key's profile does not exist.",
			Repair: guarded(func(ctx context.Context) (string, error) { return settle(reached, crossingOf, rekey(ctx)) })})
	}
	if keyed := touching(crossed.Mislabelled, own); len(keyed) > 0 {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Key: "crossed-keys",
			Text: counted(len(keyed), "session", "uses", "use") + " a chat key from another profile",
			Detail: sample(keyed, func(c sessions.Crossing) string {
				return c.Session + " on " + c.Profile + ", key of " + c.KeyProfile
			}),
			Fix: "Chat apps expect sessions under the profile matching their chat key. Doctor moves each session to that profile, or " +
				"updates its chat key if that profile does not exist.",
			Repair: guarded(func(ctx context.Context) (string, error) { return settle(keyed, crossingOf, rekey(ctx)) })})
	}
	if stray := strayRoutes(rows, crossed.Routed, claimed); len(stray) > 0 {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Key: "stray-routes",
			Text:   counted(len(stray), "chat route", "belongs", "belong") + " to a missing profile",
			Detail: sample(stray, routeOf),
			Fix:    "These routes are never read. Doctor deletes them; recreate the missing profile in /profiles first if you want to keep them.",
			Repair: guarded(func(ctx context.Context) (string, error) {
				return settle(stray, routeOf, func(row sessions.RoutingRow) (outcome, error) {
					// Only delete routes unchanged since the check and still belonging to a missing profile.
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
			})})
	}
	topics, err := admin.TopicCrossings(ctx)
	if err != nil {
		return nil, err
	}
	topics = slices.DeleteFunc(topics, func(t sessions.TopicCrossing) bool {
		return t.Profile != own && t.KeyProfile != own || !claimed(t.KeyProfile)
	})
	if len(topics) > 0 {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Key: "crossed-topics",
			Text: counted(len(topics), "chat topic", "is", "are") + " bound under a profile other than its chat key's",
			Detail: sample(topics, func(t sessions.TopicCrossing) string {
				return "topic " + t.Thread + " of chat " + t.Chat + " on " + t.Profile + ", key of " + t.KeyProfile
			}),
			Fix: "The bot of the key's profile never finds these topics. Doctor moves each binding to the profile matching its chat key.",
			Repair: guarded(func(ctx context.Context) (string, error) {
				return settle(topics, func(t sessions.TopicCrossing) string { return "topic " + t.Thread + " of chat " + t.Chat },
					func(t sessions.TopicCrossing) (outcome, error) {
						moved, err := admin.RelabelTopic(ctx, t)
						if err != nil || !moved {
							return outcome{}, err
						}
						return retopiced, nil
					})
			})})
	}
	if len(findings) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "No sessions cross profile boundaries", Key: "crossed"}}, nil
	}
	return findings, nil
}

// touching filters crossings involving own as the session, key, or parent profile.
func touching(list []sessions.Crossing, own string) []sessions.Crossing {
	var out []sessions.Crossing
	for _, c := range list {
		if c.Profile == own || c.KeyProfile == own || c.ParentProfile == own {
			out = append(out, c)
		}
	}
	return out
}

// bySession deduplicates crossings by session ID while preserving order.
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

// strayRoutes returns routing rows for missing profiles excluding cross-profile targets.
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

// routedSession extracts the session ID from a JSON routing entry.
func routedSession(entry string) string {
	var fields map[string]any
	if json.Unmarshal([]byte(entry), &fields) != nil {
		return ""
	}
	session, _ := fields[sessions.RouteSessionField].(string)
	return session
}

// crossingOf returns the session ID for a crossing.
func crossingOf(c sessions.Crossing) string {
	return c.Session
}

// routeOf formats a routing row label with optional scope.
func routeOf(row sessions.RoutingRow) string {
	if row.Scope == "" {
		return row.Key
	}
	return row.Key + " in " + row.Scope
}

// sample formats up to crossedNamed items and summarizes any remainder.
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

// settle applies fix to each item, continuing past per-item errors and summarizing counts by outcome.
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
	var lines []string
	for _, did := range order {
		phrase := did.many
		if done[did] == 1 {
			phrase = did.one
		}
		lines = append(lines, strs.Count(done[did], did.noun)+" "+phrase+".")
	}
	if len(failed) > 0 {
		return "", errors.New(strings.Join(append(lines, "Failed items: "+strings.Join(failed, " ")), " "))
	}
	if len(lines) == 0 {
		return "Nothing needed updating.", nil
	}
	return strings.Join(lines, " "), nil
}

// rebuild reports a detached search index or a rebuild blocked by other processes.
func rebuild(ctx context.Context, path string, found sessions.Store) []doctor.Finding {
	detached, deferred, err := sqlitesessions.RebuildDeferral(ctx, path)
	switch {
	case err != nil:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Session search index state could not be read", Detail: err.Error(),
			Key: "search-state"}}
	case deferred != nil:
		pids := make([]string, len(deferred.Holders))
		for i, pid := range deferred.Holders {
			pids[i] = sqlitex.Describe(pid)
		}
		named := strings.Join(pids, "; ")
		if named == "" {
			named = "unknown processes"
		}
		if deferred.Futile {
			return []doctor.Finding{{Status: doctor.Warn, Text: "Same processes blocked the search index rebuild for " +
				strs.Count(int(deferred.HoldersAttempts), "consecutive attempt"), Detail: named,
				Key: "rebuild-blocked", Fix: "Quit the listed processes; the running icebath server will retry and rebuild the index automatically."}}
		}
		return []doctor.Finding{{Status: doctor.Warn, Text: "Other processes blocked the search index rebuild " +
			strs.Count(int(deferred.Attempts), "time"), Detail: named, Key: "rebuild-blocked", Fix: "Quit the listed processes so the " +
			"icebath server can retry, or quit all of them and run Rebuild search in /storage."}}
	case detached:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Session search index is detached after corruption; searches scan all messages",
			Key: "search-detached", Fix: "The icebath server rebuilds it in the background. Run doctor repair to rebuild it now, or use " +
				"Rebuild search in /storage.",
			Repair: func(ctx context.Context) (string, error) {
				var lines []string
				err := found.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_OPTIMIZE_STORAGE},
					func(line string, _ sessions.Tone) { lines = append(lines, strings.TrimSpace(line)) })
				if unneeded, ok := errors.AsType[*sessions.Unneeded](err); ok {
					return unneeded.Text, nil
				}
				if err != nil {
					return "", err
				}
				return strings.Join(lines, " "), nil
			}}}
	}
	return nil
}
