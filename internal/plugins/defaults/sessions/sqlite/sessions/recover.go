package sessions

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// canonical lists the tables that recovery copies, parents first. Admissions and the store's changes are runtime state, which a new
// database starts without.
var canonical = []string{"system_prompts", "sessions", "messages", "session_model_usage", "session_notes", "session_delegations", "gateway_routing",
	"gateway_hygiene_state", "state_meta"}

// Tables inspection reports on, the runtime ones too
var inventory = append(slices.Clone(canonical), "session_admissions", "changes")

// Range queries a partial salvage of one table may make
const salvageQueries = 10000

type tableReport struct {
	Available bool     `json:"available"`
	Columns   []string `json:"columns"`
	Rows      *int64   `json:"rows"`
	Error     string   `json:"error,omitempty"`
}

type skipped struct {
	Low   int64  `json:"low"`
	High  int64  `json:"high"`
	Error string `json:"error"`
}

type copyReport struct {
	SourceRows int64     `json:"source_rows"`
	CopiedRows int64     `json:"copied_rows"`
	Status     string    `json:"status"`
	Error      string    `json:"error,omitempty"`
	Skipped    []skipped `json:"skipped_rowid_ranges,omitempty"`
	Rejected   int64     `json:"destination_rejected_rows,omitempty"`
}

type part struct {
	Size    int64  `json:"size"`
	MTime   int64  `json:"mtime_ns"`
	Version string `json:"version"`
}

// The files of the database at the path as they stand, by their part, each with its version (fsx.Settled), and whether every one was
// settled: one changed a moment ago may change again without its version moving
func bundleFingerprint(path string) (map[string]part, bool) {
	out := map[string]part{}
	settled := true
	for _, sidecar := range []string{"", "-wal", "-shm", "-journal"} {
		version, still := fsx.Settled(path + sidecar)
		if info, err := os.Stat(path + sidecar); err == nil && version != "" {
			out["main"+sidecar] = part{Size: info.Size(), MTime: info.ModTime().UnixNano(), Version: version}
			settled = settled && still
		}
	}
	return out, settled
}

// Longest a rescue waits for the files of the damaged database to settle before it copies them
const settleWait = 10 * time.Second

func (s *store) recover(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	source, output := r.GetPath(), r.GetOutput()
	if !fsx.IsFile(source) {
		return fmt.Errorf("There is no file at %s to recover from.", source)
	}
	source, err := filepath.EvalSymlinks(source)
	if err != nil {
		return err
	}
	inspect := r.GetCheckOnly()
	switch {
	case inspect && output != "":
		return errors.New("Reading what can be rescued does not write a new database, so leave Output empty.")
	case inspect && r.GetAllowPartial():
		return errors.New("Reading what can be rescued rescues nothing, so leave Partial off.")
	case !inspect && output == "":
		return errors.New("Enter a file for the new database in Output.")
	}
	report := r.GetReport()
	if !inspect {
		if output, err = filepath.Abs(output); err != nil {
			return err
		}
		if filepath.Base(output) == "" || filepath.Base(output) == string(filepath.Separator) {
			return fmt.Errorf("%s is a folder. Enter a file for the new database in Output.", output)
		}
		for _, sidecar := range []string{"", "-wal", "-shm", "-journal"} {
			if output == source+sidecar {
				return errors.New("Output must be a new file, not the damaged database or one of its journal files.")
			}
			if fsx.Exists(output + sidecar) {
				return fmt.Errorf("%s already exists, and a rescue never overwrites a file. Enter another file in Output.", output+sidecar)
			}
		}
		if report == "" {
			report = filepath.Join(filepath.Dir(output), filepath.Base(output)+".recovery.json")
		}
	}
	if report != "" {
		if fsx.Exists(report) {
			return fmt.Errorf("The report %s already exists, and a rescue never overwrites a file. Enter another file in Report.", report)
		}
	}
	chunk := int(r.GetChunkSize())
	if chunk == 0 {
		chunk = 1000
	}
	if chunk < 0 {
		return errors.New("Batch must be more than 0.")
	}
	root := cmp.Or(r.GetWorkDir(), filepath.Dir(cmp.Or(output, source)))
	if !fsx.IsDir(root) {
		return fmt.Errorf("%s is not a folder, so a rescue can't work in it. Enter another folder in Scratch.", root)
	}
	var bundle int64
	parts, _ := bundleFingerprint(source)
	for _, p := range parts {
		bundle += p.Size
	}
	allowance := int64(0)
	if !inspect {
		allowance = bundle
	}
	headroom := max(256<<20, (bundle+allowance)/20)
	if free, ok := freeSpace(root); ok && free < bundle+allowance+headroom {
		return fmt.Errorf("The disk at %s has %s free, and a safe rescue needs %s: %s for the copy of the damaged files, %s for the new database and %s "+
			"to spare. Pick a Scratch folder or an Output file on a disk with more space.", root, bytesOf(free), bytesOf(bundle+allowance+headroom),
			bytesOf(bundle), bytesOf(allowance), bytesOf(headroom))
	}
	if s.inUse(source) {
		s.Close()
	}
	work, err := os.MkdirTemp(root, "icebath-session-recovery-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	// The copy starts from files settled a while, as a change during it within the tick of a change just before would keep their versions
	before, settled := bundleFingerprint(source)
	for deadline := time.Now().Add(settleWait); !settled && time.Now().Before(deadline); before, settled = bundleFingerprint(source) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	if !settled {
		return errors.New("The damaged database keeps changing, so icebath can't copy it whole. Quit every icebath that uses it and try again, " +
			"or rescue from a copy of the database that nothing changes.")
	}
	snapshot := filepath.Join(work, "source.db")
	if _, err := copyBundle(source, snapshot); err != nil {
		return err
	}
	after, _ := bundleFingerprint(source)
	unchanged := fmt.Sprint(before) == fmt.Sprint(after)
	if !unchanged {
		return errors.New("The damaged database changed while icebath copied it. Quit every icebath that uses it and try again, or rescue from a " +
			"copy of the database that nothing changes.")
	}
	doc := map[string]any{"source": source, "source_bundle": bundle, "source_fingerprint": before, "source_unchanged": unchanged,
		"disk_space": map[string]any{"bundle": bundle, "allowance": allowance, "headroom": headroom}}
	inspection := inspectCopy(ctx, snapshot)
	if inspect {
		for key, value := range inspection {
			doc[key] = value
		}
		doc["operation"] = "inspect"
		details, verdict, good := inspected(inspection)
		return finishReport(doc, report, progress, details, []toned{verdict}, good)
	}
	progress("Rescuing the sessions and messages into a new database...", sessions.ToneSaid)
	recoverable := inspection["recoverable"] == true
	if !recoverable && !r.GetAllowPartial() {
		return fmt.Errorf("The tables of sessions and messages can't be read: %s. Rescue again with Partial on to keep every row that can be "+
			"read. The damaged database is never changed.", strings.Join(inspection["errors"].([]string), ", "))
	}
	doc["operation"], doc["output"], doc["inspection"], doc["allow_partial"] = "recover", output, inspection, r.GetAllowPartial()
	doc["runtime_state"] = map[string]any{"policy": "Transcripts only. Turn leases, compression locks, beats and admissions are left out, and a process using the new database starts them again."}
	tables := inspection["tables"].(map[string]tableReport)
	from := snapshot
	bestEffort := false
	if r.GetAllowPartial() && (len(tables["sessions"].Columns) == 0 || len(tables["messages"].Columns) == 0) {
		salvaged, notes, err := lostAndFound(ctx, snapshot, work)
		if err != nil {
			return err
		}
		from, bestEffort = salvaged, true
		doc["lost_and_found"] = notes
	}
	copies, err := s.copyCanonical(ctx, from, output, chunk, r.GetAllowPartial(), progress)
	if err != nil {
		return fmt.Errorf("The rescue failed: %w.\nThe damaged database was not replaced or deleted.", err)
	}
	doc["copy"] = copies
	cleanup, err := finalize(ctx, output, r.GetAllowPartial())
	if err != nil {
		return fmt.Errorf("The rescue failed: %w.\nThe damaged database was not replaced or deleted.", err)
	}
	doc["orphan_cleanup"] = cleanup
	verified, checks, sessionCount, messageCount := verify(ctx, output, copies, r.GetAllowPartial())
	complete := verified && !r.GetAllowPartial() && !bestEffort
	for _, c := range copies {
		complete = complete && c.Status == "complete" || complete && c.Status == "empty"
	}
	doc["verification"], doc["verified"], doc["complete"], doc["partial"], doc["installed"] = checks, verified, complete, !complete, false
	verdict, tone := "", sessions.ToneGood
	switch {
	case complete:
		verdict = "Rescued the sessions into " + output + ", and the new database checks out.\n  The session database in use was not changed.\n" +
			"  Read the report before you use the new database."
	case r.GetAllowPartial() && verified && bestEffort:
		verdict = fmt.Sprintf("Rescued what could be read into %s, and the new database checks out.\n  The table layout could not be read, so "+
			"the rows were rebuilt from the raw pages with sqlite3 .recover.\n  It has %s and %s.\n  The session database in use was not changed.\n"+
			"  The new database is incomplete. Read every skipped range and lost row in the report before you use it.", output,
			strs.Count(int(sessionCount), "session"), strs.Count(int(messageCount), "message"))
	case r.GetAllowPartial() && verified:
		verdict = fmt.Sprintf("Rescued part of the sessions into %s, and the new database checks out.\n  It has %s and %s.\n  The session "+
			"database in use was not changed.\n  The new database is incomplete. Read every skipped range and lost row in the report before you use it.",
			output, strs.Count(int(sessionCount), "session"), strs.Count(int(messageCount), "message"))
	default:
		verdict, tone = "The new database did not pass every check.\n  Do not use it. Read the report for the missing data or errors.", sessions.ToneBad
	}
	return finishReport(doc, report, progress, nil, told(verdict, tone), tone != sessions.ToneBad)
}

// One line of what a task found, in its tone
type toned struct {
	text string
	tone sessions.Tone
}

// Lines of a verdict, the first in its tone and the ones under it as they are
func told(verdict string, tone sessions.Tone) []toned {
	var out []toned
	for i, line := range strings.Split(verdict, "\n") {
		if i == 0 {
			out = append(out, toned{line, tone})
		} else {
			out = append(out, toned{line, sessions.ToneSaid})
		}
	}
	return out
}

// What a look at the copy found: a line for each table and each warning, the verdict, and whether the sessions and messages can be rescued
// whole
func inspected(inspection map[string]any) ([]toned, toned, bool) {
	tables, _ := inspection["tables"].(map[string]tableReport)
	var lines []toned
	for _, name := range inventory {
		switch report := tables[name]; {
		case report.Available && report.Rows != nil:
			lines = append(lines, toned{fmt.Sprintf("  %s: %s.", name, strs.Count(int(*report.Rows), "row")), sessions.ToneSaid})
		case report.Error != "":
			lines = append(lines, toned{fmt.Sprintf("  %s can't be read: %s", name, strs.Sentence(report.Error)), sessions.ToneWarn})
		default:
			lines = append(lines, toned{fmt.Sprintf("  %s is not there.", name), sessions.ToneSaid})
		}
	}
	warnings, _ := inspection["warnings"].([]string)
	for _, warning := range warnings {
		lines = append(lines, toned{"  " + strs.Sentence(warning), sessions.ToneWarn})
	}
	if inspection["recoverable"] == true {
		return lines, toned{"Every session and message can be read, so a rescue into a new file keeps them all.", sessions.ToneGood}, true
	}
	return lines, toned{"The sessions and messages can't all be read. Rescue them with Partial on to keep every row that can be read.",
		sessions.ToneBad}, false
}

// Tells what the task found, writes the report when it has a path, then tells the verdict. Fails with the verdict when the outcome is not
// good
func finishReport(doc map[string]any, path string, progress sessions.Progress, details, verdict []toned, good bool) error {
	for _, line := range details {
		progress(line.text, line.tone)
	}
	if path != "" {
		data, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return fmt.Errorf("The report could not be written: %w.", err)
		}
		_, err = f.Write(append(data, '\n'))
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("The report could not be written: %w.", err)
		}
		progress("The report is in "+path+".", sessions.ToneSaid)
	}
	if !good {
		texts := make([]string, len(verdict))
		for i, line := range verdict {
			texts[i] = line.text
		}
		return errors.New(strings.Join(texts, "\n"))
	}
	for _, line := range verdict {
		progress(line.text, line.tone)
	}
	return nil
}

// How readable each table of the copy is, and whether the canonical ones are whole
func inspectCopy(ctx context.Context, path string) map[string]any {
	tables := map[string]tableReport{}
	var errs, warnings []string
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(1000)&_pragma=writable_schema(1)")
	journal := ""
	if err == nil {
		defer db.Close()
		if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal); err != nil {
			warnings = append(warnings, "journal mode: "+err.Error())
		}
	}
	for _, table := range inventory {
		report := tableReport{}
		if err != nil {
			report.Error = err.Error()
			tables[table] = report
			continue
		}
		rows, columnsErr := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
		if columnsErr == nil {
			report.Columns, columnsErr = collect(rows)
		}
		if columnsErr != nil {
			report.Error = columnsErr.Error()
		} else if len(report.Columns) > 0 {
			var count int64
			if countErr := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM "`+table+`"`).Scan(&count); countErr != nil {
				report.Error = countErr.Error()
			} else {
				report.Rows, report.Available = &count, true
			}
		}
		tables[table] = report
	}
	for _, table := range []string{"sessions", "messages"} {
		if !tables[table].Available {
			errs = append(errs, "required table "+table+" is not completely readable")
		}
	}
	return map[string]any{"tables": tables, "errors": errs, "warnings": warnings, "journal_mode": journal, "recoverable": len(errs) == 0}
}

// Copies the rows of every canonical table of the source into a new database of the current schema, each chunk committed by itself; a
// partial salvage copies around ranges of rows that can't be read
func (s *store) copyCanonical(ctx context.Context, source, output string, chunk int, partial bool, progress sessions.Progress) (map[string]*copyReport, error) {
	if err := secure(output, true); err != nil {
		return nil, err
	}
	if err := registerFunctions(); err != nil {
		return nil, err
	}
	out, err := sql.Open("sqlite", "file:"+output+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(0)")
	if err != nil {
		return nil, err
	}
	defer out.Close()
	for _, ddl := range []string{schema, ftsSchema, trigramSchema, bigramSchema} {
		if _, err := out.ExecContext(ctx, ddl); err != nil {
			return nil, err
		}
	}
	in, err := sql.Open("sqlite", "file:"+source+"?_pragma=busy_timeout(1000)&_pragma=writable_schema(1)")
	if err != nil {
		return nil, err
	}
	defer in.Close()
	reports := map[string]*copyReport{}
	for _, table := range canonical {
		report := &copyReport{Status: "missing"}
		reports[table] = report
		rows, err := in.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			report.Error = err.Error()
			continue
		}
		have, err := collect(rows)
		if err != nil || len(have) == 0 {
			continue
		}
		rows, err = out.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			return nil, err
		}
		want, err := collect(rows)
		if err != nil {
			return nil, err
		}
		var columns []string
		for _, column := range want {
			if slices.Contains(have, column) {
				columns = append(columns, `"`+column+`"`)
			}
		}
		in.QueryRowContext(ctx, `SELECT COUNT(*) FROM "`+table+`"`).Scan(&report.SourceRows)
		list := strings.Join(columns, ", ")
		where := ""
		if table == "state_meta" {
			where = " WHERE key NOT LIKE 'fts_%' AND key <> 'db_file_generation'"
		}
		insert := `INSERT OR IGNORE INTO "` + table + `" (` + list + `) VALUES (` + marks(len(columns)) + `)`
		copyRange := func(query string, args ...any) (int64, error) {
			rows, err := in.QueryContext(ctx, query, args...)
			if err != nil {
				return 0, err
			}
			defer rows.Close()
			var copied int64
			tx, err := out.BeginTx(ctx, nil)
			if err != nil {
				return 0, err
			}
			defer tx.Rollback()
			for rows.Next() {
				values := make([]any, len(columns))
				pointers := make([]any, len(columns))
				for i := range values {
					pointers[i] = &values[i]
				}
				if err := rows.Scan(pointers...); err != nil {
					return 0, err
				}
				result, err := tx.ExecContext(ctx, insert, values...)
				if err != nil {
					return 0, err
				}
				if n, _ := result.RowsAffected(); n == 0 {
					report.Rejected++
				}
				copied++
				if copied%int64(chunk) == 0 {
					if err := tx.Commit(); err != nil {
						return 0, err
					}
					if tx, err = out.BeginTx(ctx, nil); err != nil {
						return 0, err
					}
				}
			}
			if err := rows.Err(); err != nil {
				return copied, err
			}
			return copied, tx.Commit()
		}
		select_ := `SELECT ` + list + ` FROM "` + table + `"` + where
		if !partial {
			copied, err := copyRange(select_)
			report.CopiedRows = copied
			if err != nil {
				report.Status, report.Error = "failed", err.Error()
				return reports, fmt.Errorf("the table %s could not be copied: %w", table, err)
			}
		} else {
			s.salvage(ctx, in, table, select_, where, copyRange, report)
		}
		switch {
		case report.SourceRows == 0 && report.CopiedRows == 0:
			report.Status = "empty"
		case report.CopiedRows >= report.SourceRows && len(report.Skipped) == 0:
			report.Status = "complete"
		case report.CopiedRows > 0:
			report.Status = "partial"
		default:
			report.Status = "failed"
		}
		progress(fmt.Sprintf("  %s: %s of %s rows", table, strs.Number(float64(report.CopiedRows)), strs.Number(float64(report.SourceRows))), sessions.ToneSaid)
	}
	return reports, nil
}

// Copies the table range by range of row ids, halving a range that fails until single rows are read or skipped
func (s *store) salvage(ctx context.Context, in *sql.DB, table, query, where string, copyRange func(string, ...any) (int64, error), report *copyReport) {
	var low, high sql.NullInt64
	if err := in.QueryRowContext(ctx, `SELECT MIN(rowid), MAX(rowid) FROM "`+table+`"`).Scan(&low, &high); err != nil || !low.Valid {
		if err != nil {
			report.Error = err.Error()
		}
		return
	}
	connector := " WHERE "
	if where != "" {
		connector = " AND "
	}
	ranged := query + connector + "rowid BETWEEN ? AND ?"
	queries := 0
	var walk func(a, b int64)
	walk = func(a, b int64) {
		if a > b || queries >= salvageQueries {
			return
		}
		queries++
		copied, err := copyRange(ranged, a, b)
		report.CopiedRows += copied
		if err == nil {
			return
		}
		if a == b {
			report.Skipped = append(report.Skipped, skipped{Low: a, High: b, Error: err.Error()})
			return
		}
		middle := a + (b-a)/2
		walk(a, middle)
		walk(middle+1, b)
	}
	walk(low.Int64, high.Int64)
	if queries >= salvageQueries {
		report.Skipped = append(report.Skipped, skipped{Low: low.Int64, High: high.Int64, Error: "range query budget exhausted"})
	}
}

// Puts the recovered rows in order: rows of sessions that are gone given a stand-in session or dropped, links to missing rows cut, bad
// times and settings mended, the search indexes rebuilt
func finalize(ctx context.Context, output string, partial bool) (map[string]int64, error) {
	if err := registerFunctions(); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+output+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(0)")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	counts := map[string]int64{}
	run := func(key, query string, args ...any) error {
		result, err := db.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		n, _ := result.RowsAffected()
		counts[key] += n
		return nil
	}
	if partial {
		rows, err := db.QueryContext(ctx, `SELECT session_id, MIN(timestamp), COUNT(*) FROM messages WHERE session_id NOT IN (SELECT id FROM sessions) GROUP BY session_id`)
		if err != nil {
			return nil, err
		}
		type orphan struct {
			id    string
			start float64
			count int64
		}
		var orphans []orphan
		for rows.Next() {
			var o orphan
			var start sql.NullFloat64
			if err := rows.Scan(&o.id, &start, &o.count); err != nil {
				rows.Close()
				return nil, err
			}
			o.start = start.Float64
			orphans = append(orphans, o)
		}
		rows.Close()
		for i, o := range orphans {
			if err := run("placeholder_sessions", `INSERT INTO sessions (id, profile, source, started_at, title, title_source) VALUES (?, 'default', 'recovered', ?, ?, 'user')`,
				o.id, o.start, fmt.Sprintf("[recovered %d] session metadata was unreadable", i+1)); err != nil {
				return nil, err
			}
		}
		for key, query := range map[string]string{
			"dangling_parents": `UPDATE sessions SET parent_session_id = NULL WHERE parent_session_id IS NOT NULL AND parent_session_id NOT IN (SELECT id FROM sessions)`,
			"dangling_prompts": `UPDATE sessions SET system_prompt_hash = NULL WHERE system_prompt_hash IS NOT NULL AND system_prompt_hash NOT IN (SELECT hash FROM system_prompts)`,
			"orphan_usage":     `DELETE FROM session_model_usage WHERE session_id NOT IN (SELECT id FROM sessions)`,
		} {
			if err := run(key, query); err != nil {
				return nil, err
			}
		}
	}
	for key, query := range map[string]string{
		"unreferenced_prompts": `DELETE FROM system_prompts WHERE hash NOT IN (SELECT system_prompt_hash FROM sessions WHERE system_prompt_hash IS NOT NULL)`,
		"invalid_model_config": `UPDATE sessions SET model_config = '{}' WHERE model_config IS NOT NULL AND json_valid(model_config) = 0`,
		"started_out_of_range": `UPDATE sessions SET started_at = COALESCE((SELECT MIN(timestamp) FROM messages m WHERE m.session_id = sessions.id
			AND m.timestamp BETWEEN 0 AND 4200000000), strftime('%s', 'now')) WHERE started_at NOT BETWEEN 0 AND 4200000000`,
		"ended_out_of_range":    `UPDATE sessions SET ended_at = NULL WHERE ended_at IS NOT NULL AND ended_at NOT BETWEEN 0 AND 4200000000`,
		"activity_out_of_range": `UPDATE sessions SET last_activity_at = NULL WHERE last_activity_at IS NOT NULL AND last_activity_at NOT BETWEEN 0 AND 4200000000`,
		"owners":                `UPDATE sessions SET owner = '', owner_since = NULL WHERE owner <> ''`,
		"conversations":         `UPDATE sessions SET conversation_id = id WHERE conversation_id = '' OR conversation_id NOT IN (SELECT id FROM sessions)`,
	} {
		if err := run(key, query); err != nil {
			return nil, err
		}
	}
	// Messages whose times are mended change their sessions, so those move their last activity as a change of their messages does. After
	// the last activity out of range is cleared, which the move would otherwise keep
	if _, err := db.ExecContext(ctx, `UPDATE sessions SET last_activity_at = MAX(COALESCE(last_activity_at, 0), ?) WHERE id IN
		(SELECT session_id FROM messages WHERE timestamp NOT BETWEEN 0 AND 4200000000)`, now()); err != nil {
		return nil, err
	}
	if err := run("messages_out_of_range", `UPDATE messages SET timestamp = (SELECT started_at FROM sessions s WHERE s.id = messages.session_id)
		WHERE timestamp NOT BETWEEN 0 AND 4200000000`); err != nil {
		return nil, err
	}
	for _, statement := range []string{`INSERT INTO messages_fts(messages_fts) VALUES ('rebuild')`, `INSERT INTO messages_fts_trigram(messages_fts_trigram) VALUES ('rebuild')`,
		`INSERT INTO messages_fts_cjk(messages_fts_cjk) VALUES ('rebuild')`,
		`UPDATE sessions SET message_count = (SELECT COUNT(*) FROM messages m WHERE m.session_id = sessions.id AND m.active = 1)`, recountStored} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return nil, err
		}
	}
	return counts, nil
}

// Checks the recovered database: it opens and works, its integrity and keys hold, its indexes answer, and it holds every row copied
func verify(ctx context.Context, output string, copies map[string]*copyReport, partial bool) (bool, map[string]any, int64, int64) {
	checks := map[string]any{}
	healthy, why := probe(ctx, output)
	checks["health"] = map[string]any{"healthy": healthy, "reason": why}
	ok := healthy
	db, err := sql.Open("sqlite", "file:"+output+"?mode=ro")
	if err != nil {
		checks["open"] = err.Error()
		return false, checks, 0, 0
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err == nil {
		var problems int
		for rows.Next() {
			problems++
		}
		rows.Close()
		checks["foreign_key_violations"] = problems
		ok = ok && problems == 0
	}
	var one int
	ftsErr := db.QueryRowContext(ctx, `SELECT 1 FROM messages_fts WHERE messages_fts MATCH 'icebath' LIMIT 1`).Scan(&one)
	checks["fts_probe"] = ftsErr == nil || errors.Is(ftsErr, sql.ErrNoRows)
	ok = ok && checks["fts_probe"] == true
	var sessionCount, messageCount int64
	db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessionCount)
	db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&messageCount)
	losses := []string{}
	for table, c := range copies {
		if c.Status == "partial" || c.Status == "failed" {
			losses = append(losses, table)
		}
	}
	slices.Sort(losses)
	checks["loss_detected"] = len(losses) > 0
	checks["tables_with_loss"] = losses
	if !partial {
		ok = ok && len(losses) == 0
	}
	return ok, checks, sessionCount, messageCount
}

// Rebuilds the rows of a copy whose schema can't be read from its raw pages with the sqlite3 command line's .recover, into a database whose
// tables keep their names
func lostAndFound(ctx context.Context, snapshot, work string) (string, map[string]any, error) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		return "", nil, errors.New("The session and message table layout can't be read, so a rescue from the raw pages needs the sqlite3 " +
			"command, version 3.29 or later, on PATH. Install it, then rescue again.")
	}
	salvaged := filepath.Join(work, "lost_and_found.db")
	notes := map[string]any{"best_effort": true}
	run := func(args ...string) error {
		dump := proc.Helper(ctx, nil, append([]string{cli, "-readonly", snapshot}, args...)...)
		var script, stderr bytes.Buffer
		dump.Stdout, dump.Stderr = &script, &stderr
		if err := dump.Run(); err != nil {
			return fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()))
		}
		load := proc.Helper(ctx, nil, cli, salvaged)
		stderr.Reset()
		load.Stdin, load.Stderr = &script, &stderr
		if err := load.Run(); err != nil {
			return fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()))
		}
		return nil
	}
	if err := run(".recover --ignore-freelist"); err != nil {
		os.Remove(salvaged)
		if err := run(".recover"); err != nil {
			if !strings.Contains(err.Error(), "not a database") {
				return "", nil, fmt.Errorf("the rescue from the raw pages failed: %w", err)
			}
			if err := zeroHeader(snapshot); err != nil {
				return "", nil, err
			}
			notes["header_zeroed"] = true
			os.Remove(salvaged)
			if err := run(".recover"); err != nil {
				return "", nil, fmt.Errorf("the rescue from the raw pages failed: %w", err)
			}
		}
	}
	db, err := sql.Open("sqlite", "file:"+salvaged+"?mode=ro")
	if err == nil {
		var unmapped int64
		db.QueryRowContext(ctx, `SELECT COUNT(*) FROM lost_and_found`).Scan(&unmapped)
		db.Close()
		notes["unmapped_rows"] = unmapped
	}
	return salvaged, notes, nil
}

// Clears the first hundred bytes of a copy, so .recover reads its pages past a header it can't parse
func zeroHeader(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteAt(make([]byte, 100), 0)
	return err
}
