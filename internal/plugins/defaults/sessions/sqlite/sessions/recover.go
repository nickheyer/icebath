package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/launch"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// runtimeTables lists tables excluded from the new database and inspected directly,
// such as the change feed used only by processes reading the damaged file.
var runtimeTables = []string{"changes"}

// inventory returns all tables included in inspection, including runtime tables.
var inventory = sync.OnceValue(func() []string { return slices.Concat(canonical, runtimeTables) })

// rescueSidecars lists the filename suffixes forming one SQLite database bundle: main file first, then journals.
var rescueSidecars = []string{"", "-wal", "-shm", "-journal"}

// rescuePolicy records in the report how runtime state from the damaged database is handled.
const rescuePolicy = "Transcripts and ledgers are copied. Every epoch in the damaged database is retired, so any in-flight turn " +
	"remains unknown until continued or discarded, and a process using the new database starts a new epoch. Tables in " +
	"excluded_tables are omitted."

// rescueReserve caps how long a rescue targeting the configured database file waits for the first-open lock.
const rescueReserve = 30 * time.Second

// recoverLease is the startup watchdog lease duration renewed at each step and progress line during recovery.
const recoverLease = 15 * time.Minute

// tableReport is the inspection result for one table: schema availability, column names,
// row count (nil if uncountable), and any error.
type tableReport struct {
	Available bool     `json:"available"`
	Columns   []string `json:"columns"`
	Rows      *int64   `json:"rows"`
	Error     string   `json:"error,omitempty"`
}

// part records the size, modification time, and fsx.Settled version for one database file.
type part struct {
	Size    int64  `json:"size"`
	MTime   int64  `json:"mtime_ns"`
	Version string `json:"version"`
}

// bundleFingerprint returns a part for each file in the database bundle at path, keyed main, main-wal, main-shm, and main-journal,
// and reports whether every file settled (recently modified files may still change without bumping version).
func bundleFingerprint(path string) (map[string]part, bool) {
	out := map[string]part{}
	settled := true
	for _, sidecar := range rescueSidecars {
		version, still := fsx.Settled(path + sidecar)
		if info, err := os.Stat(path + sidecar); err == nil && version != "" {
			out["main"+sidecar] = part{Size: info.Size(), MTime: info.ModTime().UnixNano(), Version: version}
			settled = settled && still
		}
	}
	return out, settled
}

// unchangedSince reports whether the database files at path still match the recorded fingerprint.
func unchangedSince(path string, before map[string]part) bool {
	after, _ := bundleFingerprint(path)
	return maps.Equal(before, after)
}

// settleWait caps how long recovery waits for damaged database files to settle before copying them.
const settleWait = 10 * time.Second

// recover inspects or rescues a damaged session database from a settled private snapshot without modifying the source.
// With CheckOnly, it reports table readability, and otherwise writes recovered rows to Output and saves a JSON report.
func (s *store) recover(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	inspect, output, report := r.GetCheckOnly(), r.GetOutput(), r.GetReport()
	if report == "" && !inspect && output != "" {
		report = fsx.Resolved(fsx.ExpandHome(output)) + ".recovery.json"
	}
	if report != "" {
		report = fsx.Resolved(fsx.ExpandHome(report))
		if fsx.Lexists(report) {
			return sessions.ErrRecoverySafety.With(fmt.Sprintf("Report file %s already exists, and recovery never overwrites files. "+
				"Specify a different Report path.", report), nil)
		}
		for _, sidecar := range rescueSidecars {
			for _, database := range []string{r.GetPath(), output} {
				if database != "" && report == fsx.Resolved(fsx.ExpandHome(database))+sidecar {
					return sessions.ErrRecoverySafety.With("Report must be a separate file, not the damaged database, the new database, or "+
						"any of their journal files. Specify a different Report path.", nil)
				}
			}
		}
	}
	doc, outcome, err := s.rescueTranscripts(ctx, r.GetPath(), output, sessions.Recovery{Inspect: inspect, Work: r.GetWorkDir(),
		Chunk: int(r.GetChunkSize()), Partial: r.GetAllowPartial(), Progress: progress})
	if err != nil {
		return err
	}
	if inspect {
		details, verdict, good := inspected(doc)
		return finishReport(doc, report, progress, details, []toned{verdict}, good)
	}
	verdict, tone := rescueVerdict(outcome)
	return finishReport(doc, report, progress, nil, told(verdict, tone), tone != sessions.ToneBad)
}

// rescued summarizes the recovery output paths, integrity and completeness flags, and recovered row counts.
type rescued struct {
	Output, Requested, Kept, UnplacedFile                   string
	AllowPartial, Verified, Complete, BestEffort, Unchanged bool
	Sessions, Messages, Unplaced                            int64
}

// rescueVerdict formats the user-facing recovery summary and severity tone.
func rescueVerdict(out rescued) (string, sessions.Tone) {
	notes := ""
	if out.Requested != "" {
		notes += "\n  The new database is at " + out.Output + " instead of " + out.Requested + ", because " + out.Kept + "."
	}
	if !out.Unchanged {
		notes += "\n  The damaged database changed while recovery read it, so the new database may be missing concurrent writes."
	}
	switch {
	case out.Unplaced > 0 && out.UnplacedFile != "":
		notes += fmt.Sprintf("\n  %s that the new database could not take %s kept in %s.", strs.Count(int(out.Unplaced), "row"),
			were(out.Unplaced), out.UnplacedFile)
	case out.Unplaced > 0:
		notes += fmt.Sprintf("\n  %s could not be placed in the new database and could not be saved beside it. See the report for details.",
			strs.Count(int(out.Unplaced), "row"))
	}
	switch {
	case out.Complete:
		return "Recovered sessions to " + out.Output + ", and the new database passed verification.\n  The active session database was not modified.\n" +
			"  Review the report before using the new database." + notes, sessions.ToneGood
	case out.AllowPartial && out.Verified && out.BestEffort:
		return fmt.Sprintf("Recovered readable rows to %s, and the new database passed verification.\n  The table schema was unreadable, so "+
			"rows were rebuilt from raw pages using sqlite3 .recover.\n  Recovered %s and %s.\n  The active session database was not modified.\n"+
			"  The new database is incomplete. Review skipped ranges and lost rows in the report before using it.", out.Output,
			strs.Count(int(out.Sessions), "session"), strs.Count(int(out.Messages), "message")) + notes, sessions.ToneGood
	case out.AllowPartial && out.Verified:
		return fmt.Sprintf("Partially recovered sessions to %s, and the new database passed verification.\n  Recovered %s and %s.\n  The active "+
			"session database was not modified.\n  The new database is incomplete. Review skipped ranges and lost rows in the report before using it.",
			out.Output, strs.Count(int(out.Sessions), "session"), strs.Count(int(out.Messages), "message")) + notes, sessions.ToneGood
	}
	return "The new database at " + out.Output + " failed verification checks.\n  Do not use it. Check the report for missing data or errors." +
		notes, sessions.ToneBad
}

// rescueTranscripts inspects or recovers a damaged database from a settled private snapshot without modifying source.
// Path, file-collision, and free-space guards return ErrRecoverySafety, unreadable schemas return ErrRecoverySource
// unless recovery.Partial is set, and other failures return ErrRecovery.
func (s *store) rescueTranscripts(ctx context.Context, source, output string, recovery sessions.Recovery) (map[string]any, rescued, error) {
	watchdog := launch.StartupOf(ctx)
	renew := func() { watchdog.Lease(recoverLease, "sessions_recover") }
	renew()
	progress := func(line string, tone sessions.Tone) {
		renew()
		if recovery.Progress != nil {
			recovery.Progress(line, tone)
		}
	}
	safety := sessions.ErrRecoverySafety
	switch {
	case recovery.Inspect && output != "":
		return nil, rescued{}, safety.With("Inspection does not write a new database, so leave Output unset.", nil)
	case recovery.Inspect && recovery.Partial:
		return nil, rescued{}, safety.With("Inspection does not recover rows, so leave Partial disabled.", nil)
	case !recovery.Inspect && output == "":
		return nil, rescued{}, safety.With("Specify a destination file in Output.", nil)
	case recovery.Chunk < 0:
		return nil, rescued{}, safety.With("Batch size must be greater than 0.", nil)
	}
	chunk := cmp.Or(recovery.Chunk, sessions.RecoveryChunk)
	source, output, root, err := rescuePaths(source, output, recovery.Work)
	if err != nil {
		return nil, rescued{}, err
	}
	outputDir := ""
	if output != "" {
		outputDir = filepath.Dir(output)
	}
	space, err := rescueSpace(source, root, outputDir)
	if err != nil {
		return nil, rescued{}, err
	}
	work, err := os.MkdirTemp(root, "icebath-session-recovery-")
	if err != nil {
		return nil, rescued{}, safety.With(fmt.Sprintf("Cannot create temporary recovery directory in %s: %s", root,
			strs.Sentence(err.Error())), err)
	}
	defer os.RemoveAll(work)
	snapshot := filepath.Join(work, "source.db")
	before, err := s.rescueSnapshot(ctx, source, snapshot)
	if err != nil {
		return nil, rescued{}, err
	}
	copied := []string{}
	for _, sidecar := range rescueSidecars {
		if _, ok := before["main"+sidecar]; ok {
			copied = append(copied, filepath.Base(snapshot)+sidecar)
		}
	}
	renew()
	inspection := inspectCopy(ctx, snapshot)
	doc := map[string]any{"source": source, "source_bundle": copied, "source_fingerprint": before, "disk_space": space}
	if recovery.Inspect {
		maps.Copy(doc, inspection)
		doc["operation"], doc["source_unchanged"] = "inspect", unchangedSince(source, before)
		return doc, rescued{}, nil
	}
	tables, _ := inspection["tables"].(map[string]tableReport)
	problems, _ := inspection["errors"].([]string)
	if inspection["recoverable"] != true && !recovery.Partial {
		return nil, rescued{}, sessions.ErrRecoverySource.With(fmt.Sprintf("Cannot read sessions and messages tables: %s. Re-run "+
			"with Partial enabled to salvage readable rows. The damaged database was not modified.", strings.Join(problems, ", ")), nil)
	}
	progress("Recovering sessions and messages into a new database...", sessions.ToneSaid)
	doc["operation"], doc["output"], doc["allow_partial"] = "recover", output, recovery.Partial
	doc["inspection"] = map[string]any{"journal_mode": inspection["journal_mode"], "tables": tables, "errors": problems,
		"warnings": inspection["warnings"]}
	// Partial recovery reconstructs rows from raw pages for any core tables with unreadable schemas.
	var unreadable []string
	for _, table := range []string{"sessions", "messages"} {
		if len(tables[table].Columns) == 0 {
			unreadable = append(unreadable, table)
		}
	}
	from, bestEffort, notes := snapshot, false, map[string]any{}
	if recovery.Partial && len(unreadable) > 0 {
		progress("Rebuilding rows from raw pages with sqlite3 .recover...", sessions.ToneSaid)
		salvaged, shell, found, err := lostAndFound(ctx, snapshot, work)
		if err != nil {
			return nil, rescued{}, sessions.ErrRecoverySource.With(fmt.Sprintf("Schema for %s is unreadable, so partial recovery tried "+
				"rebuilding rows from raw pages and failed: %s", strings.Join(unreadable, " and "), strs.Sentence(err.Error())), err)
		}
		from, bestEffort, notes = salvaged, true, found
		doc["lost_and_found"], doc["sqlite3_cli"], doc["mode"], doc["best_effort"], doc["unreadable_schemas"] = notes, shell, lostAndFoundMode,
			true, unreadable
	}
	// Staging the new database under a temporary name beside output and promoting it only when complete,
	// so failed runs never leave a partial file at output or expose it to active stores.
	made, err := os.CreateTemp(outputDir, filepath.Base(output)+".rescue-*")
	if err != nil {
		return nil, rescued{}, safety.With(fmt.Sprintf("Cannot create temporary recovery file in %s: %s", outputDir, strs.Sentence(err.Error())), err)
	}
	staged := made.Name()
	made.Close()
	kept := false
	defer func() {
		if kept {
			return
		}
		for _, sidecar := range rescueSidecars {
			os.Remove(staged + sidecar)
		}
	}()
	failed := func(err error) error {
		return sessions.ErrRecovery.With(fmt.Sprintf("Recovery failed: %s\nThe damaged database was not modified or deleted.",
			strs.Sentence(err.Error())), err)
	}
	// Unplaceable rows are staged in a sidecar file and deleted if recovery fails.
	unplaced := newKeeper(outputDir, filepath.Base(output))
	published := false
	defer func() {
		if !published {
			unplaced.discard()
		}
	}()
	copies, ledger, err := s.copyCanonical(ctx, from, staged, chunk, recovery.Partial, progress)
	if err != nil {
		return nil, rescued{}, failed(err)
	}
	var parents map[string]int64
	if bestEffort {
		direct := map[string]int64{}
		for table, c := range copies {
			if c != nil && c.Status != "missing" {
				direct[table] = c.CopiedRows
			}
		}
		notes["direct_table_rows"] = direct
		progress("Placing orphaned rows recovered from raw pages...", sessions.ToneSaid)
		placed, err := mapLostAndFound(ctx, from, staged, chunk, notes, unplaced, progress)
		if err != nil {
			return nil, rescued{}, failed(err)
		}
		ledger.Retired = mergedEpochs(ledger.Retired, placed.Ledger.Retired)
		ledger.Settled = mergedEpochs(ledger.Settled, placed.Ledger.Settled)
		for name, seq := range placed.Ledger.Sequences {
			ledger.Sequences[name] = max(ledger.Sequences[name], seq)
		}
		// Rows rebuilt from raw pages cannot be verified against source table counts,
		// so core transcript tables and any tables receiving lost_and_found rows are marked partial and uncounted.
		for table, c := range copies {
			if c == nil || placed.Placed[table] == 0 && table != "sessions" && table != "messages" && table != "session_model_usage" {
				continue
			}
			c.CopiedRows += placed.Placed[table]
			c.Mode, c.Status, c.Uncounted = lostAndFoundMode, "partial", true
			c.Error = "rebuilt from raw pages, so completeness cannot be verified against the damaged database"
		}
		standing, usage, err := standInUsage(ctx, staged, placed.Unprofiled)
		if err != nil {
			return nil, rescued{}, failed(err)
		}
		parents = map[string]int64{"sessions_made": standing, "usage_rows_retained": usage}
	}
	renew()
	if err := unplaced.keepSkipped(ctx, from, copies); err != nil {
		return nil, rescued{}, failed(err)
	}
	renew()
	cleanup, err := finalize(ctx, staged, recovery.Partial, unplaced)
	if err != nil {
		return nil, rescued{}, failed(err)
	}
	if bestEffort {
		// Combine placeholder sessions created for usage rows with those synthesized during finalize.
		cleanup["sessions_reconstructed"] += parents["sessions_made"]
		parents["sessions_made"], parents["messages_retained"] = cleanup["sessions_reconstructed"], cleanup["messages_retained"]
		rebuilt := map[string]string{}
		for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
			rebuilt[i.table] = "rebuilt"
		}
		doc["stand_ins"], doc["fts_rebuild"] = parents, rebuilt
	}
	renew()
	verified, checks, sessionCount, messageCount := verify(ctx, staged, copies, cleanup, recovery.Partial, s.indexedKeys()...)
	if bestEffort {
		verified = verifyBestEffort(ctx, staged, notes, checks)
	}
	unchanged := unchangedSince(source, before)
	if !unchanged {
		// Source mutations invalidate copy completeness or raw-page rebuild health depending on the recovery path.
		errs, _ := checks["errors"].([]string)
		checks["errors"] = append(errs, "The damaged database changed while recovery read it, so the new database may be missing concurrent writes.")
		if bestEffort {
			checks["healthy"] = false
		} else {
			checks["complete"] = false
		}
	}
	loss := bestEffort || checks["loss_detected"] == true
	for _, c := range copies {
		loss = loss || c.Status == "partial" || c.Status == "failed"
	}
	out := rescued{Output: output, AllowPartial: recovery.Partial, Verified: verified && unchanged, BestEffort: bestEffort, Unchanged: unchanged,
		Sessions: sessionCount, Messages: messageCount}
	out.Complete = out.Verified && !loss
	why, err := s.rescuePublish(staged, output)
	if err != nil {
		return nil, rescued{}, failed(err)
	}
	// Preserving the staged file if it could not be moved to output, deleting only the temporary name when promotion succeeded.
	kept = why != ""
	if why != "" {
		out.Output, out.Requested, out.Kept = staged, output, why
		doc["output"], doc["requested_output"], doc["output_kept_because"] = staged, output, why
	}
	// Failure to write unplaced rows is reported without failing the already-placed recovery database.
	out.Unplaced = unplaced.total()
	file, keepErr := unplaced.publish(out.Output)
	published = keepErr == nil
	report := map[string]any{"file": file, "rows": unplaced.counts, "total": out.Unplaced}
	switch {
	case keepErr != nil:
		report["file"], report["error"] = "", strs.Sentence(keepErr.Error())
		progress(fmt.Sprintf("  %s could not be placed in the new database and could not be saved: %s", strs.Count(int(out.Unplaced), "row"),
			strs.Sentence(keepErr.Error())), sessions.ToneWarn)
	case file != "":
		out.UnplacedFile = file
		progress(fmt.Sprintf("  %s that the new database could not take %s kept in %s.", strs.Count(int(out.Unplaced), "row"), were(out.Unplaced),
			file), sessions.ToneWarn)
	}
	doc["unplaced"] = report
	excluded := map[string]tableReport{}
	for _, table := range runtimeTables {
		excluded[table] = tables[table]
	}
	doc["copy"], doc["orphan_cleanup"], doc["verification"] = copies, cleanup, checks
	doc["source_unchanged"], doc["verified"], doc["complete"], doc["partial"], doc["installed"] = unchanged, out.Verified, out.Complete, loss, false
	doc["recovered"] = map[string]int64{"sessions": sessionCount, "messages": messageCount}
	doc["runtime_state"] = map[string]any{"policy": rescuePolicy, "excluded_tables": excluded, "ledger": ledger}
	return doc, out, nil
}

// mergedEpochs returns the sorted, deduplicated union of two epoch lists.
func mergedEpochs(a, b []int64) []int64 {
	out := append(append([]int64{}, a...), b...)
	slices.Sort(out)
	return slices.Compact(out)
}

// rescuePaths validates recovery paths before I/O and returns resolved source, resolved output, and work directory
// (explicit work, otherwise output's directory, otherwise source's directory). Refuses invalid or colliding paths with ErrRecoverySafety.
func rescuePaths(source, output, work string) (string, string, string, error) {
	safety := sessions.ErrRecoverySafety
	resolved, err := fsx.Real(fsx.ExpandHome(source))
	if err == nil {
		resolved, err = filepath.Abs(resolved)
	}
	if err != nil || !fsx.IsFile(resolved) {
		return "", "", "", safety.With(fmt.Sprintf("Source file %s does not exist.", source), err)
	}
	if output != "" {
		written := fsx.ExpandHome(output)
		name := filepath.Base(written)
		if strings.HasSuffix(written, string(filepath.Separator)) || strings.HasSuffix(written, "/") || name == "." || name == ".." ||
			name == string(filepath.Separator) {
			return "", "", "", safety.With(fmt.Sprintf("%s is a directory. Specify a file in Output.", output), nil)
		}
		abs, err := filepath.Abs(written)
		if err != nil {
			return "", "", "", safety.With(fmt.Sprintf("Cannot resolve full path for %s: %s", output, strs.Sentence(err.Error())), err)
		}
		folder, err := fsx.Real(filepath.Dir(abs))
		if err != nil || !fsx.IsDir(folder) {
			return "", "", "", safety.With(fmt.Sprintf("Directory %s for the new database does not exist. Create it or specify an "+
				"existing directory in Output.", filepath.Dir(abs)), err)
		}
		output = filepath.Join(folder, name)
		for _, sidecar := range rescueSidecars {
			if output == resolved+sidecar || output == fsx.Resolved(resolved+sidecar) {
				return "", "", "", safety.With("Output must be a new file, not the damaged database or any of its journal files.", nil)
			}
		}
		for _, sidecar := range rescueSidecars {
			if fsx.Lexists(output + sidecar) {
				return "", "", "", safety.With(fmt.Sprintf("%s already exists, and recovery never overwrites files. Specify a different Output file.",
					output+sidecar), nil)
			}
		}
	}
	root := filepath.Dir(resolved)
	switch {
	case work != "":
		root, err = fsx.Real(fsx.ExpandHome(work))
		if err == nil {
			root, err = filepath.Abs(root)
		}
		if err != nil {
			root = work
		}
	case output != "":
		root = filepath.Dir(output)
	}
	if !fsx.IsDir(root) {
		return "", "", "", safety.With(fmt.Sprintf("%s is not a directory. Specify a valid directory in Scratch.", root), nil)
	}
	return resolved, output, root, nil
}

// rescueSameDisk reports whether two directories reside on the same filesystem
// using OS device identity when available or case-insensitive volume name otherwise.
func rescueSameDisk(a, b string) bool {
	if x, ok := sqlitex.IdentityAt(a); ok {
		if y, ok := sqlitex.IdentityAt(b); ok {
			return x.Dev == y.Dev
		}
	}
	return strings.EqualFold(filepath.VolumeName(a), filepath.VolumeName(b))
}

// rescueSpace verifies sufficient free disk space for the snapshot copy, optional output database, and safety headroom
// (at least 256 MiB or 5% of total required space). Filesystems with unknown free space are allowed through.
func rescueSpace(source, root, outputDir string) (map[string]any, error) {
	parts, _ := bundleFingerprint(source)
	var bundle int64
	for _, p := range parts {
		bundle += p.Size
	}
	allowance := int64(0)
	if outputDir != "" {
		allowance = bundle
	}
	headroom := max(256<<20, (bundle+allowance)/20)
	report := map[string]any{"source_bundle_bytes": bundle, "estimated_output_bytes": allowance, "headroom_bytes": headroom, "work_dir": root}
	freeOf := func(folder, key string) (int64, bool) {
		free, ok := freeSpace(folder)
		report[key] = nil
		if ok {
			report[key] = free
		}
		return free, ok
	}
	workFree, workKnown := freeOf(root, "work_dir_free_bytes")
	if outputDir == "" || rescueSameDisk(root, outputDir) {
		required := bundle + allowance + headroom
		report["shared_filesystem"], report["work_dir_required_bytes"] = true, required
		if workKnown && workFree < required {
			return report, sessions.ErrRecoverySafety.With(fmt.Sprintf("Disk at %s has %s free, but safe recovery requires %s: %s for copying "+
				"damaged files, %s for the new database, and %s headroom. Choose a Scratch directory or Output file with more free space.", root,
				bytesOf(workFree), bytesOf(required), bytesOf(bundle), bytesOf(allowance), bytesOf(headroom)), nil)
		}
		return report, nil
	}
	outputFree, outputKnown := freeOf(outputDir, "output_dir_free_bytes")
	workRequired, outputRequired := bundle+headroom, allowance+headroom
	report["shared_filesystem"], report["work_dir_required_bytes"] = false, workRequired
	report["output_dir"], report["output_dir_required_bytes"] = outputDir, outputRequired
	var short []string
	if workKnown && workFree < workRequired {
		short = append(short, fmt.Sprintf("disk at %s has %s free and needs %s for the snapshot and headroom", root,
			bytesOf(workFree), bytesOf(workRequired)))
	}
	if outputKnown && outputFree < outputRequired {
		short = append(short, fmt.Sprintf("disk at %s has %s free and needs %s for the new database and headroom", outputDir,
			bytesOf(outputFree), bytesOf(outputRequired)))
	}
	if len(short) > 0 {
		return report, sessions.ErrRecoverySafety.With("Safe recovery requires more free space: "+strings.Join(short, ", and ")+". Choose a Scratch "+
			"directory and Output file on disks with more space.", nil)
	}
	return report, nil
}

// servedFile reports whether path matches the store's currently open or configured database file.
func (s *store) servedFile(path string) bool {
	s.mu.Lock()
	open := s.path
	s.mu.Unlock()
	file, _ := s.file()
	id, known := sqlitex.IdentityAt(path)
	for _, candidate := range []string{open, file} {
		if candidate == "" {
			continue
		}
		if other, ok := sqlitex.IdentityAt(candidate); known && ok && other == id {
			return true
		}
		if fsx.Resolved(candidate) == path {
			return true
		}
	}
	return false
}

// rescueSnapshot closes open connections if source is served by this store, waits for the source bundle
// to settle, copies it to snapshot, and verifies the source did not change during the copy.
func (s *store) rescueSnapshot(ctx context.Context, source, snapshot string) (map[string]part, error) {
	if s.servedFile(source) {
		s.gate.Lock()
		defer s.gate.Unlock()
		if err := s.shut(); err != nil {
			log.Warn().Err(err).Str("path", source).Msg("Failed to close session database cleanly before snapshot copy")
		}
	}
	// Wait for file versions to settle so concurrent updates within the same clock tick are detected.
	before, settled := bundleFingerprint(source)
	for deadline := time.Now().Add(settleWait); !settled && time.Now().Before(deadline); before, settled = bundleFingerprint(source) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	if !settled {
		return nil, sessions.ErrRecoverySafety.With("The damaged database is still being modified, so a consistent snapshot cannot be copied. Quit all icebath "+
			"processes using it and retry, or recover from a static copy.", nil)
	}
	if _, err := copyBundle(source, snapshot); err != nil {
		return nil, sessions.ErrRecovery.With(fmt.Sprintf("Failed to copy the damaged database: %s The damaged database was not "+
			"modified.", strs.Sentence(err.Error())), err)
	}
	if !unchangedSince(source, before) {
		return nil, sessions.ErrRecoverySafety.With("The damaged database changed while being copied. Quit all icebath processes using it and "+
			"retry, or recover from a static copy.", nil)
	}
	return before, nil
}

// canonicalOutput reports whether output matches the configured settings database path.
func (s *store) canonicalOutput(output string) bool {
	file, err := s.file()
	if err != nil || !strings.EqualFold(filepath.Base(file), filepath.Base(output)) {
		return false
	}
	a, b := filepath.Dir(output), fsx.Resolved(filepath.Dir(file))
	if x, ok := sqlitex.IdentityAt(a); ok {
		if y, ok := sqlitex.IdentityAt(b); ok {
			return x == y
		}
	}
	return a == b
}

// rescuePublish atomically places staged at output without overwriting existing files or journals.
// If a target or sidecar file appeared concurrently, staged stays in place and the returned reason explains why.
func (s *store) rescuePublish(staged, output string) (string, error) {
	for _, sidecar := range rescueSidecars[1:] {
		if fsx.Lexists(staged + sidecar) {
			return "", fmt.Errorf("SQLite left journal file %s beside the new database, so it was not published", staged+sidecar)
		}
	}
	place := func() (string, error) {
		for _, sidecar := range rescueSidecars {
			if fsx.Lexists(output + sidecar) {
				return output + sidecar + " appeared during recovery, and recovery never overwrites files", nil
			}
		}
		// Preferring hard links prevents overwrites, and caller removes staged on success.
		err := os.Link(staged, output)
		switch {
		case err == nil:
			return "", nil
		case errors.Is(err, fs.ErrExist):
			return output + " appeared during recovery, and recovery never overwrites files", nil
		}
		// Fall back to rename after the existence checks above on filesystems without hard links.
		return "", os.Rename(staged, output)
	}
	if !s.canonicalOutput(output) {
		return place()
	}
	why := "another icebath process locked first-open on " + output
	err := sqlitex.FirstOpen(output, rescueReserve, func(locked bool) error {
		if !locked {
			return nil
		}
		var err error
		why, err = place()
		return err
	})
	return why, err
}

// toned pairs a reported progress line with its display tone.
type toned struct {
	text string
	tone sessions.Tone
}

// told splits a verdict into lines, applying tone to the first line and ToneSaid to remaining lines.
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

// inspected formats per-table inspection lines, warnings, summary verdict, and full-recoverability status.
func inspected(inspection map[string]any) ([]toned, toned, bool) {
	tables, _ := inspection["tables"].(map[string]tableReport)
	var lines []toned
	for _, name := range inventory() {
		switch report := tables[name]; {
		case report.Available && report.Rows != nil:
			lines = append(lines, toned{fmt.Sprintf("  %s: %s.", name, strs.Count(int(*report.Rows), "row")), sessions.ToneSaid})
		case report.Error != "":
			lines = append(lines, toned{fmt.Sprintf("  %s is unreadable: %s", name, strs.Sentence(report.Error)), sessions.ToneWarn})
		default:
			lines = append(lines, toned{fmt.Sprintf("  %s is missing.", name), sessions.ToneSaid})
		}
	}
	warnings, _ := inspection["warnings"].([]string)
	for _, warning := range warnings {
		lines = append(lines, toned{"  " + strs.Sentence(warning), sessions.ToneWarn})
	}
	if inspection["recoverable"] == true {
		return lines, toned{"All sessions and messages are readable and can be recovered in full.", sessions.ToneGood}, true
	}
	return lines, toned{"Some sessions or messages are unreadable. Re-run with Partial enabled to salvage readable rows.",
		sessions.ToneBad}, false
}

// finishReport emits detail lines, writes doc to path if requested, and emits verdict lines (or returns them as an error when !good).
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
			return fmt.Errorf("Failed to write recovery report: %w.", err)
		}
		_, err = f.Write(append(data, '\n'))
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("Failed to write recovery report: %w.", err)
		}
		progress("Report written to "+path+".", sessions.ToneSaid)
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

// inspectCopy reports table readability, journal mode, and full-recovery viability for the snapshot at path.
// A table is available when its columns are readable, and Rows is nil if row counting fails.
func inspectCopy(ctx context.Context, path string) map[string]any {
	tables := map[string]tableReport{}
	var errs, warnings []string
	journal := ""
	uri, err := sqlitex.URI(path, "_pragma=busy_timeout(1000)&_pragma=writable_schema(1)")
	var db *sql.DB
	if err == nil {
		db, err = sql.Open("sqlite", uri)
	}
	if err == nil {
		defer db.Close()
		if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal); err != nil {
			warnings = append(warnings, "journal mode: "+err.Error())
		}
		journal = strings.ToLower(journal)
	}
	for _, table := range inventory() {
		report := tableReport{Columns: []string{}}
		if err != nil {
			report.Error = err.Error()
			tables[table] = report
			continue
		}
		rows, columnsErr := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
		if columnsErr == nil {
			var columns []string
			if columns, columnsErr = collect(rows); columns != nil {
				report.Columns = columns
			}
		}
		switch {
		case columnsErr != nil:
			report.Error = columnsErr.Error()
		case len(report.Columns) > 0:
			report.Available = true
			var count int64
			if countErr := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+sqlitex.Quote(table)).Scan(&count); countErr != nil {
				report.Error = countErr.Error()
			} else {
				report.Rows = &count
			}
		}
		tables[table] = report
	}
	for _, table := range []string{"sessions", "messages"} {
		if !tables[table].Available || tables[table].Rows == nil {
			errs = append(errs, "required table "+table+" is not completely readable")
		}
	}
	return map[string]any{"tables": tables, "errors": errs, "warnings": warnings, "journal_mode": journal, "recoverable": len(errs) == 0}
}
