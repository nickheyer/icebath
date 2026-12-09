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
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// runtimeTables lists the tables that a rescue leaves out of the new database and reports with what the inspection found in them: the
// change feed, which only the processes that used the damaged file read
var runtimeTables = []string{"changes"}

// inventory lists every table that the inspection reports, including the runtime tables.
var inventory = slices.Concat(canonical, runtimeTables)

// rescueSidecars are the suffixes of the files that make up one database: the main file, then its journals
var rescueSidecars = []string{"", "-wal", "-shm", "-journal"}

// rescuePolicy says in the report what the new database keeps of the runtime state of the damaged one
const rescuePolicy = "Transcripts and ledgers are copied. Every epoch of the damaged database is retired, so a turn it was running is " +
	"unknown until it is continued or discarded, and a process that uses the new database begins a new epoch. The tables in " +
	"excluded_tables are left out."

// rescueReserve caps how long a rescue into the database file that the settings name waits for the first-open lock of that file
const rescueReserve = 30 * time.Second

// recoverLease is the progress lease a rescue takes from the startup watchdog at each of its steps and each line of its progress
const recoverLease = 15 * time.Minute

// tableReport is the inspection result for one table: whether its columns could be read, its columns, the row count, nil when the rows
// could not be counted, and any error.
type tableReport struct {
	Available bool     `json:"available"`
	Columns   []string `json:"columns"`
	Rows      *int64   `json:"rows"`
	Error     string   `json:"error,omitempty"`
}

// part is the size, modification time and fsx.Settled version for one database file.
type part struct {
	Size    int64  `json:"size"`
	MTime   int64  `json:"mtime_ns"`
	Version string `json:"version"`
}

// bundleFingerprint returns a part for each file in the database at path, keyed main, main-wal, main-shm and main-journal. It also
// reports whether every file was settled: a file changed a moment ago may change again without a new version.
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

// unchangedSince reports whether the database files at path still have the fingerprint they had
func unchangedSince(path string, before map[string]part) bool {
	after, _ := bundleFingerprint(path)
	return maps.Equal(before, after)
}

// settleWait caps how long a rescue waits for the damaged database files to settle before it copies them.
const settleWait = 10 * time.Second

// recover reads a damaged session database from a settled private copy and never changes it. With CheckOnly it reports how readable
// each table is. Otherwise it rescues the rows into a new database at Output and writes a JSON report, by default next to Output.
func (s *store) recover(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	inspect, output, report := r.GetCheckOnly(), r.GetOutput(), r.GetReport()
	if report == "" && !inspect && output != "" {
		report = fsx.Resolved(fsx.ExpandHome(output)) + ".recovery.json"
	}
	if report != "" {
		report = fsx.Resolved(fsx.ExpandHome(report))
		if fsx.Lexists(report) {
			return sessions.ErrRecoverySafety.With(fmt.Sprintf("The report %s already exists, and a rescue never overwrites a file. Enter another "+
				"file in Report.", report), nil)
		}
		for _, sidecar := range rescueSidecars {
			for _, database := range []string{r.GetPath(), output} {
				if database != "" && report == fsx.Resolved(fsx.ExpandHome(database))+sidecar {
					return sessions.ErrRecoverySafety.With("The report must be a file of its own, not the damaged database, the new database or "+
						"one of their journal files. Enter another file in Report.", nil)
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

// rescued is what a rescue made, as its verdict reads it: where the new database is, the file the request named when the database could
// not go there and why, whether the rescue kept every row it could read, whether the new database checks out and lost nothing, whether a
// rebuild from the raw pages made it, whether the damaged files stayed as they were copied, how many sessions and messages it holds, and
// how many rows it read and could not place, with the file beside it that keeps them, empty when they could not be kept
type rescued struct {
	Output, Requested, Kept, UnplacedFile                   string
	AllowPartial, Verified, Complete, BestEffort, Unchanged bool
	Sessions, Messages, Unplaced                            int64
}

// rescueVerdict returns the verdict of a rescue and its tone
func rescueVerdict(out rescued) (string, sessions.Tone) {
	notes := ""
	if out.Requested != "" {
		notes += "\n  The new database is at " + out.Output + " and not at " + out.Requested + ", because " + out.Kept + "."
	}
	if !out.Unchanged {
		notes += "\n  The damaged database changed while the rescue ran, so the new database may lack what was written to it meanwhile."
	}
	switch {
	case out.Unplaced > 0 && out.UnplacedFile != "":
		notes += fmt.Sprintf("\n  %s that the new database could not take %s kept in %s.", strs.Count(int(out.Unplaced), "row"),
			were(out.Unplaced), out.UnplacedFile)
	case out.Unplaced > 0:
		notes += fmt.Sprintf("\n  %s that the new database could not take could not be kept beside it. The report says why.",
			strs.Count(int(out.Unplaced), "row"))
	}
	switch {
	case out.Complete:
		return "Rescued the sessions into " + out.Output + ", and the new database checks out.\n  The session database in use was not changed.\n" +
			"  Read the report before you use the new database." + notes, sessions.ToneGood
	case out.AllowPartial && out.Verified && out.BestEffort:
		return fmt.Sprintf("Rescued what could be read into %s, and the new database checks out.\n  The table layout could not be read, so "+
			"the rows were rebuilt from the raw pages with sqlite3 .recover.\n  It has %s and %s.\n  The session database in use was not changed.\n"+
			"  The new database is incomplete. Read every skipped range and lost row in the report before you use it.", out.Output,
			strs.Count(int(out.Sessions), "session"), strs.Count(int(out.Messages), "message")) + notes, sessions.ToneGood
	case out.AllowPartial && out.Verified:
		return fmt.Sprintf("Rescued part of the sessions into %s, and the new database checks out.\n  It has %s and %s.\n  The session "+
			"database in use was not changed.\n  The new database is incomplete. Read every skipped range and lost row in the report before you use it.",
			out.Output, strs.Count(int(out.Sessions), "session"), strs.Count(int(out.Messages), "message")) + notes, sessions.ToneGood
	}
	return "The new database at " + out.Output + " did not pass every check.\n  Do not use it. Read the report for the missing data or errors." +
		notes, sessions.ToneBad
}

// rescueTranscripts reads the damaged database at source from a settled private copy and never opens or changes source itself. With
// recovery.Inspect it reports how readable each table is. Otherwise it rescues the rows into a new database at output, which it never
// lets replace a file, and returns the report and what the rescue made. A guard on a path, a file or the disk refuses with
// ErrRecoverySafety, a source without readable sessions and messages refuses with ErrRecoverySource unless recovery.Partial is set, and
// every other failure is an ErrRecovery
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
		return nil, rescued{}, safety.With("Reading what can be rescued does not write a new database, so leave Output empty.", nil)
	case recovery.Inspect && recovery.Partial:
		return nil, rescued{}, safety.With("Reading what can be rescued rescues nothing, so leave Partial off.", nil)
	case !recovery.Inspect && output == "":
		return nil, rescued{}, safety.With("Enter a file for the new database in Output.", nil)
	case recovery.Chunk < 0:
		return nil, rescued{}, safety.With("Batch must be more than 0.", nil)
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
		return nil, rescued{}, safety.With(fmt.Sprintf("A private folder for the copy of the damaged files can't be made in %s: %s", root,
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
		return nil, rescued{}, sessions.ErrRecoverySource.With(fmt.Sprintf("The tables of sessions and messages can't be read: %s. Rescue again "+
			"with Partial on to keep every row that can be read. The damaged database is never changed.", strings.Join(problems, ", ")), nil)
	}
	progress("Rescuing the sessions and messages into a new database...", sessions.ToneSaid)
	doc["operation"], doc["output"], doc["allow_partial"] = "recover", output, recovery.Partial
	doc["inspection"] = map[string]any{"journal_mode": inspection["journal_mode"], "tables": tables, "errors": problems,
		"warnings": inspection["warnings"]}
	// A partial rescue rebuilds the rows of the tables whose layout can't be read from the raw pages, and names those tables
	var unreadable []string
	for _, table := range []string{"sessions", "messages"} {
		if len(tables[table].Columns) == 0 {
			unreadable = append(unreadable, table)
		}
	}
	from, bestEffort, notes := snapshot, false, map[string]any{}
	if recovery.Partial && len(unreadable) > 0 {
		progress("Rebuilding the rows from the raw pages with sqlite3 .recover...", sessions.ToneSaid)
		salvaged, shell, found, err := lostAndFound(ctx, snapshot, work)
		if err != nil {
			return nil, rescued{}, sessions.ErrRecoverySource.With(fmt.Sprintf("The layout of %s can't be read, so a partial rescue rebuilds "+
				"their rows from the raw pages, and that failed: %s", strings.Join(unreadable, " and "), strs.Sentence(err.Error())), err)
		}
		from, bestEffort, notes = salvaged, true, found
		doc["lost_and_found"], doc["sqlite3_cli"], doc["mode"], doc["best_effort"], doc["unreadable_schemas"] = notes, shell, lostAndFoundMode,
			true, unreadable
	}
	// The new database is made under a name of its own beside output and put in place only once it is whole, so a rescue that fails
	// leaves no file at output, and no store opens the file at output while the rescue writes it
	made, err := os.CreateTemp(outputDir, filepath.Base(output)+".rescue-*")
	if err != nil {
		return nil, rescued{}, safety.With(fmt.Sprintf("The new database can't be made in %s: %s", outputDir, strs.Sentence(err.Error())), err)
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
		return sessions.ErrRecovery.With(fmt.Sprintf("The rescue failed: %s\nThe damaged database was not replaced or deleted.",
			strs.Sentence(err.Error())), err)
	}
	// Every row the rescue reads and can't place in the new database is kept in a file beside it, which a rescue that fails removes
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
		progress("Placing the rows that the raw pages hold outside any table...", sessions.ToneSaid)
		placed, err := mapLostAndFound(ctx, from, staged, chunk, notes, unplaced, progress)
		if err != nil {
			return nil, rescued{}, failed(err)
		}
		ledger.Retired = mergedEpochs(ledger.Retired, placed.Ledger.Retired)
		ledger.Settled = mergedEpochs(ledger.Settled, placed.Ledger.Settled)
		for name, seq := range placed.Ledger.Sequences {
			ledger.Sequences[name] = max(ledger.Sequences[name], seq)
		}
		// Rows rebuilt from the raw pages can't be counted against the damaged tables, so the tables of a transcript and every table that
		// took a row from the lost_and_found tables are partial and no count holds them
		for table, c := range copies {
			if c == nil || placed.Placed[table] == 0 && table != "sessions" && table != "messages" && table != "session_model_usage" {
				continue
			}
			c.CopiedRows += placed.Placed[table]
			c.Mode, c.Status, c.Uncounted = lostAndFoundMode, "partial", true
			c.Error = "rebuilt from the raw pages, so whether every row is there can't be checked against the damaged database"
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
		// The stand-ins of the usage rows join those that finalize made for the messages, so the checks count every stand-in session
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
		// A source that changed while the rescue read it fails a check, which takes back what the change can undo: that a copy is
		// complete, and that a rebuild from the raw pages is healthy
		errs, _ := checks["errors"].([]string)
		checks["errors"] = append(errs, "The damaged database changed while the rescue read it, so the new database may lack what was "+
			"written to it meanwhile.")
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
	// A database put in place at output leaves only the name it was made under to remove, and one that could not go there stays where it is
	kept = why != ""
	if why != "" {
		out.Output, out.Requested, out.Kept = staged, output, why
		doc["output"], doc["requested_output"], doc["output_kept_because"] = staged, output, why
	}
	// The new database is in place, so a failure to keep the rows it could not take is reported and fails nothing
	out.Unplaced = unplaced.total()
	file, keepErr := unplaced.publish(out.Output)
	published = keepErr == nil
	report := map[string]any{"file": file, "rows": unplaced.counts, "total": out.Unplaced}
	switch {
	case keepErr != nil:
		report["file"], report["error"] = "", strs.Sentence(keepErr.Error())
		progress(fmt.Sprintf("  %s that the new database could not take could not be kept: %s", strs.Count(int(out.Unplaced), "row"),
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

// mergedEpochs returns the epochs of both lists in order, each once
func mergedEpochs(a, b []int64) []int64 {
	out := append(append([]int64{}, a...), b...)
	slices.Sort(out)
	return slices.Compact(out)
}

// rescuePaths checks the paths of a rescue before it reads or writes anything, and returns the source with its links followed, the
// output with the links of its folder followed, and the folder the rescue works in: the given work folder, else the folder of the output,
// else the folder of the source. The source must be a file. The output must be in a folder that is there, must not be the source or one
// of its journal files, and must not be there yet, nor any journal file of it. Each refusal is an ErrRecoverySafety
func rescuePaths(source, output, work string) (string, string, string, error) {
	safety := sessions.ErrRecoverySafety
	resolved, err := filepath.EvalSymlinks(fsx.ExpandHome(source))
	if err == nil {
		resolved, err = filepath.Abs(resolved)
	}
	if err != nil || !fsx.IsFile(resolved) {
		return "", "", "", safety.With(fmt.Sprintf("There is no file at %s to recover from.", source), err)
	}
	if output != "" {
		written := fsx.ExpandHome(output)
		name := filepath.Base(written)
		if strings.HasSuffix(written, string(filepath.Separator)) || strings.HasSuffix(written, "/") || name == "." || name == ".." ||
			name == string(filepath.Separator) {
			return "", "", "", safety.With(fmt.Sprintf("%s is a folder. Enter a file for the new database in Output.", output), nil)
		}
		abs, err := filepath.Abs(written)
		if err != nil {
			return "", "", "", safety.With(fmt.Sprintf("%s can't be made a full path: %s", output, strs.Sentence(err.Error())), err)
		}
		folder, err := filepath.EvalSymlinks(filepath.Dir(abs))
		if err != nil || !fsx.IsDir(folder) {
			return "", "", "", safety.With(fmt.Sprintf("The folder %s for the new database is not there. Make it, or enter a file in another "+
				"folder in Output.", filepath.Dir(abs)), err)
		}
		output = filepath.Join(folder, name)
		for _, sidecar := range rescueSidecars {
			if output == resolved+sidecar || output == fsx.Resolved(resolved+sidecar) {
				return "", "", "", safety.With("Output must be a new file, not the damaged database or one of its journal files.", nil)
			}
		}
		for _, sidecar := range rescueSidecars {
			if fsx.Lexists(output + sidecar) {
				return "", "", "", safety.With(fmt.Sprintf("%s already exists, and a rescue never overwrites a file. Enter another file in Output.",
					output+sidecar), nil)
			}
		}
	}
	root := filepath.Dir(resolved)
	switch {
	case work != "":
		root, err = filepath.EvalSymlinks(fsx.ExpandHome(work))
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
		return "", "", "", safety.With(fmt.Sprintf("%s is not a folder, so a rescue can't work in it. Enter another folder in Scratch.", root), nil)
	}
	return resolved, output, root, nil
}

// rescueSameDisk reports whether two folders are on one file system: the same device by the identity of each folder, or, where the
// system gives no identity, the same volume name with case ignored
func rescueSameDisk(a, b string) bool {
	if x, ok := sqlitex.IdentityAt(a); ok {
		if y, ok := sqlitex.IdentityAt(b); ok {
			return x.Dev == y.Dev
		}
	}
	return strings.EqualFold(filepath.VolumeName(a), filepath.VolumeName(b))
}

// rescueSpace checks that the disks of a rescue have room for the private copy of the damaged files, for the new database when outputDir
// is set, and to spare: the larger of 256 MiB and a twentieth of the two. When the work folder and the output folder are on one file
// system the sum must fit there, otherwise each folder must have room for its own part and the spare. A disk whose free space can't be
// read is reported as unknown and not refused. It returns the figures for the report, and an ErrRecoverySafety when a disk is short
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
			return report, sessions.ErrRecoverySafety.With(fmt.Sprintf("The disk at %s has %s free, and a safe rescue needs %s: %s for the copy of "+
				"the damaged files, %s for the new database and %s to spare. Pick a Scratch folder or an Output file on a disk with more space.", root,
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
		short = append(short, fmt.Sprintf("the disk at %s has %s free and needs %s for the copy of the damaged files and the spare", root,
			bytesOf(workFree), bytesOf(workRequired)))
	}
	if outputKnown && outputFree < outputRequired {
		short = append(short, fmt.Sprintf("the disk at %s has %s free and needs %s for the new database and the spare", outputDir,
			bytesOf(outputFree), bytesOf(outputRequired)))
	}
	if len(short) > 0 {
		return report, sessions.ErrRecoverySafety.With("A safe rescue needs more free space: "+strings.Join(short, ", and ")+". Pick a Scratch "+
			"folder and an Output file on disks with more space.", nil)
	}
	return report, nil
}

// servedFile reports whether path is the database file the store has open or the file its settings name, compared by file identity where
// the system gives one and by the path with its links followed otherwise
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

// rescueSnapshot copies the damaged database and its journals to snapshot once they settle, and returns the fingerprint the copy must not
// change. When the store has source open, its connections close first and none opens until the copy is done, so no connection of this
// process changes the files during the copy or loses its locks when the copy closes them
func (s *store) rescueSnapshot(ctx context.Context, source, snapshot string) (map[string]part, error) {
	if s.servedFile(source) {
		s.gate.Lock()
		defer s.gate.Unlock()
		if err := s.shut(); err != nil {
			log.Warn().Err(err).Str("path", source).Msg("The session database did not close cleanly before its rescue copy")
		}
	}
	// The copy waits for the files to settle, because a change during the copy in the same clock tick as an earlier change would keep
	// the old file versions.
	before, settled := bundleFingerprint(source)
	for deadline := time.Now().Add(settleWait); !settled && time.Now().Before(deadline); before, settled = bundleFingerprint(source) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	if !settled {
		return nil, sessions.ErrRecoverySafety.With("The damaged database keeps changing, so icebath can't copy it whole. Quit every icebath that "+
			"uses it and try again, or rescue from a copy of the database that nothing changes.", nil)
	}
	if _, err := copyBundle(source, snapshot); err != nil {
		return nil, sessions.ErrRecovery.With(fmt.Sprintf("The damaged database could not be copied aside: %s The damaged database was not "+
			"changed.", strs.Sentence(err.Error())), err)
	}
	if !unchangedSince(source, before) {
		return nil, sessions.ErrRecoverySafety.With("The damaged database changed while icebath copied it. Quit every icebath that uses it and "+
			"try again, or rescue from a copy of the database that nothing changes.", nil)
	}
	return before, nil
}

// canonicalOutput reports whether output is the database file that the settings name, which every icebath of the settings folder opens:
// the same folder, by identity where the system gives one, and the same name with case ignored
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

// rescuePublish puts the finished database at staged in place at output. It never replaces a file: when output or a journal file of it
// appeared while the rescue ran, the database stays at staged and the returned reason says why. The database file that the settings name
// is put in place holding the first-open lock that every store takes before it first opens or makes the file. The error is a failure to
// move the file
func (s *store) rescuePublish(staged, output string) (string, error) {
	for _, sidecar := range rescueSidecars[1:] {
		if fsx.Lexists(staged + sidecar) {
			return "", fmt.Errorf("SQLite left the journal file %s beside the new database, so it was not put in place", staged+sidecar)
		}
	}
	place := func() (string, error) {
		for _, sidecar := range rescueSidecars {
			if fsx.Lexists(output + sidecar) {
				return output + sidecar + " appeared while the rescue ran, and a rescue never overwrites a file", nil
			}
		}
		// A link never replaces a file, and the caller removes the name the database was made under
		err := os.Link(staged, output)
		switch {
		case err == nil:
			return "", nil
		case errors.Is(err, fs.ErrExist):
			return output + " appeared while the rescue ran, and a rescue never overwrites a file", nil
		}
		// A file system without hard links takes a rename, after the check above
		return "", os.Rename(staged, output)
	}
	if !s.canonicalOutput(output) {
		return place()
	}
	why := "another icebath held the first open of " + output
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

// toned is one line that a task reports, with its tone.
type toned struct {
	text string
	tone sessions.Tone
}

// told splits a verdict into lines. The first line takes the given tone and the lines under it take ToneSaid.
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

// inspected returns the lines for an inspection, one per table and one per warning, then the verdict and whether every session and
// message can be rescued in full.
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

// finishReport sends the detail lines to progress, writes doc as JSON to a new file at path when path is set, and then sends the verdict
// lines. When good is false it returns the verdict lines as the error in place of sending them.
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

// inspectCopy reports how readable each inventory table is in the copy at path, its journal mode, and whether the sessions and messages
// tables can be read in full. A table is available when its columns can be read, and its rows are nil when they can't be counted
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
	for _, table := range inventory {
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
