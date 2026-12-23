package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Timeouts and buffer limits for raw-page recovery with the sqlite3 shell.
const (
	shellTimeout = time.Hour
	probeTimeout = 30 * time.Second
	drainWait    = time.Minute
	stderrKept   = 64 << 10
	tailRunes    = 2000
)

// headerBytes is the SQLite file header size cleared in the private snapshot when sqlite3 rejects it as not a database.
const headerBytes = 100

// plausibleCeiling is the maximum Unix timestamp (year 2096) accepted for recovered session or message times; plausibleFloor in verify.go is the minimum.
const plausibleCeiling = 4e9

// sampleCap limits distinct sample values collected per column position during layout inference.
const sampleCap = 512

// lostFile is the filename of the database rebuilt by sqlite3 .recover in the rescue work directory.
const lostFile = "lost_and_found.db"

// walResetGuide explains the SQLite WAL-reset bug and which versions fix it.
const walResetGuide = "the WAL-reset bug (https://sqlite.org/wal.html#walresetbug), where opening a database with sqlite3 can truncate a " +
	"write-ahead log still used by another process and lose saved writes. Versions 3.51.3+, 3.50.7+, and 3.44.6+ include the fix"

// shellGuide explains how to install a compatible sqlite3 binary.
const shellGuide = "Install sqlite3 3.51.3 or later with the sqlite_dbpage extension (such as official sqlite.org builds), add it to PATH, " +
	"and retry with Partial enabled."

// shellRefusal describes why no sqlite3 binary on PATH can run raw-page recovery.
type shellRefusal struct {
	Reason  string `json:"reason"`
	Binary  string `json:"binary,omitempty"`
	Version string `json:"version,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// Error formats the refusal reason and installation instructions.
func (r *shellRefusal) Error() string {
	switch r.Reason {
	case "missing":
		return "no sqlite3 binary is on PATH, and raw-page recovery requires its .recover command. " + shellGuide
	case "no_dbpage":
		return "sqlite3 at " + r.Binary + " cannot run .recover because it was built without the sqlite_dbpage extension. " +
			shellGuide
	}
	return "sqlite3 at " + r.Binary + " is unsafe for a session database copy: it " + r.Detail + ". " + shellGuide
}

// versionShape matches the X.Y.Z version printed by sqlite3 --version.
var versionShape = lazyRegexp(`(\d+)\.(\d+)\.(\d+)`)

// findShell locates a sqlite3 binary on PATH that supports .recover and is not
// affected by the WAL-reset bug (via resetBug). Binaries with unreadable versions
// are allowed; the .recover probe uses a temporary database under probes.
func findShell(ctx context.Context, probes string) (string, string, *shellRefusal) {
	bin, err := exec.LookPath("sqlite3")
	if err != nil {
		return "", "", &shellRefusal{Reason: "missing"}
	}
	if !shellRecovers(ctx, bin, probes) {
		return "", "", &shellRefusal{Reason: "no_dbpage", Binary: bin}
	}
	version, known := shellVersion(ctx, bin)
	if !known {
		return bin, "", nil
	}
	text := fmt.Sprintf("%d.%d.%d", version[0], version[1], version[2])
	if resetBug(text) {
		log.Warn().Str("shell", bin).Str("version", text).Msg("Skipping sqlite3 shell affected by the WAL-reset bug")
		return "", "", &shellRefusal{Reason: "wal_reset_vulnerable", Binary: bin, Version: text,
			Detail: "has version " + text + ", which is affected by " + walResetGuide}
	}
	return bin, text, nil
}

// shellVersion returns the X.Y.Z version reported by bin, or false if unavailable.
func shellVersion(ctx context.Context, bin string) ([3]int, bool) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := proc.Helper(ctx, nil, bin, "--version")
	printed := &tailBuffer{limit: stderrKept}
	cmd.Stdout = printed
	if err := cmd.Run(); err != nil {
		return [3]int{}, false
	}
	match := versionShape().FindSubmatch(printed.data)
	if match == nil {
		return [3]int{}, false
	}
	var version [3]int
	for i := range version {
		n, err := strconv.Atoi(string(match[i+1]))
		if err != nil {
			return [3]int{}, false
		}
		version[i] = n
	}
	return version, true
}

// shellRecovers reports whether bin can execute .recover on a single-row probe database under probes.
func shellRecovers(ctx context.Context, bin, probes string) bool {
	dir, err := os.MkdirTemp(probes, "recover-probe-")
	if err != nil {
		return false
	}
	defer os.RemoveAll(dir)
	scratch := filepath.Join(dir, "probe.db")
	uri, err := sqlitex.URI(scratch, "_pragma=busy_timeout(5000)")
	if err != nil {
		return false
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return false
	}
	_, err = db.ExecContext(ctx, `CREATE TABLE t (x)`)
	if err == nil {
		_, err = db.ExecContext(ctx, `INSERT INTO t VALUES (1)`)
	}
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := proc.Helper(ctx, nil, bin, "-readonly", scratch, ".recover")
	said := &tailBuffer{limit: stderrKept}
	cmd.Stderr = said
	return cmd.Run() == nil && !strings.Contains(string(said.data), "sqlite_dbpage")
}

// tailBuffer retains only the last limit bytes written to it.
type tailBuffer struct {
	limit int
	data  []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n >= b.limit {
		b.data = append(b.data[:0], p[n-b.limit:]...)
		return n, nil
	}
	if over := len(b.data) + n - b.limit; over > 0 {
		b.data = append(b.data[:0], b.data[over:]...)
	}
	b.data = append(b.data, p...)
	return n, nil
}

// tail returns up to the last tailRunes valid UTF-8 characters stored in the buffer.
func (b *tailBuffer) tail() string {
	return strs.Tail(strings.ToValidUTF8(string(b.data), string(utf8.RuneError)), tailRunes)
}

// shellAttempt records one .recover dump-and-load invocation and whether it produced a table.
type shellAttempt struct {
	Command  string `json:"command"`
	Dump     int    `json:"dump_returncode"`
	Load     int    `json:"load_returncode"`
	DumpTail string `json:"dump_stderr_tail"`
	LoadTail string `json:"load_stderr_tail"`
	Usable   bool   `json:"usable"`
}

// shellRun records the sqlite3 binary, version, attempts, and whether the snapshot header was zeroed.
type shellRun struct {
	Binary   string         `json:"binary"`
	Version  string         `json:"version,omitempty"`
	Attempts []shellAttempt `json:"attempts"`
	Zeroed   bool           `json:"header_zeroed,omitempty"`
}

// recoverOnce streams "sqlite3 -readonly snapshot <command>" into a new database
// at out, retaining only the trailing stderr of both processes to prevent pipe stalls.
func recoverOnce(ctx context.Context, bin, snapshot, out, command string) (shellAttempt, error) {
	attempt := shellAttempt{Command: command, Dump: -1, Load: -1}
	if err := os.Remove(out); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return attempt, err
	}
	run, cancel := context.WithTimeout(ctx, shellTimeout)
	defer cancel()
	reader, writer, err := os.Pipe()
	if err != nil {
		return attempt, err
	}
	dumpErr, loadErr := &tailBuffer{limit: stderrKept}, &tailBuffer{limit: stderrKept}
	dump := proc.Helper(run, nil, bin, "-readonly", snapshot, command)
	dump.Stdout, dump.Stderr = writer, dumpErr
	load := proc.Helper(run, nil, bin, out)
	load.Stdin, load.Stderr = reader, loadErr
	if err := dump.Start(); err != nil {
		reader.Close()
		writer.Close()
		return attempt, err
	}
	dumped := make(chan struct{})
	go func() {
		dump.Wait()
		close(dumped)
	}()
	if err := load.Start(); err != nil {
		reader.Close()
		writer.Close()
		dump.Process.Kill()
		<-dumped
		return attempt, err
	}
	// Close parent pipe ends so load sees EOF when dump finishes and dump stops if load exits.
	reader.Close()
	writer.Close()
	load.Wait()
	select {
	case <-dumped:
	case <-time.After(drainWait):
		dump.Process.Kill()
		<-dumped
	}
	if run.Err() != nil {
		if err := ctx.Err(); err != nil {
			return attempt, err
		}
		return attempt, fmt.Errorf("sqlite3 %s timed out after %s", command, shellTimeout)
	}
	attempt.Dump, attempt.Load = dump.ProcessState.ExitCode(), load.ProcessState.ExitCode()
	attempt.DumpTail, attempt.LoadTail = dumpErr.tail(), loadErr.tail()
	attempt.Usable = usableRebuild(ctx, out)
	return attempt, nil
}

// recoverAttempts tries .recover --ignore-freelist, then plain .recover for older shells, until one produces a usable database.
func recoverAttempts(ctx context.Context, bin, snapshot, out string) ([]shellAttempt, error) {
	var attempts []shellAttempt
	for _, command := range []string{".recover --ignore-freelist", ".recover"} {
		attempt, err := recoverOnce(ctx, bin, snapshot, out, command)
		if err != nil {
			return attempts, err
		}
		attempts = append(attempts, attempt)
		if attempt.Usable {
			break
		}
	}
	return attempts, nil
}

// usableRebuild reports whether path exists, is non-empty, and contains at least one table.
func usableRebuild(ctx context.Context, path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.Size() == 0 {
		return false
	}
	uri, err := sqlitex.URI(path, "mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return false
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return false
	}
	defer db.Close()
	var one int
	return db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE type = 'table' LIMIT 1`).Scan(&one) == nil
}

// runRecover runs .recover on the private snapshot into out. If sqlite3 rejects
// a damaged page-1 header as not a database, it zeroes the header in the snapshot
// and retries so .recover infers page size and layout from the remaining pages.
func runRecover(ctx context.Context, bin, snapshot, out string) (shellRun, error) {
	run := shellRun{Binary: bin}
	attempts, err := recoverAttempts(ctx, bin, snapshot, out)
	run.Attempts = attempts
	if err != nil {
		return run, err
	}
	if attempts[len(attempts)-1].Usable {
		return run, nil
	}
	if slices.ContainsFunc(attempts, func(a shellAttempt) bool { return strings.Contains(a.DumpTail, "not a database") }) {
		if err := zeroHeader(snapshot); err != nil {
			return run, err
		}
		more, err := recoverAttempts(ctx, bin, snapshot, out)
		run.Attempts = append(run.Attempts, more...)
		if err != nil {
			return run, err
		}
		if more[len(more)-1].Usable {
			run.Zeroed = true
			return run, nil
		}
	}
	details := make([]string, len(run.Attempts))
	for i, a := range run.Attempts {
		details[i] = fmt.Sprintf("%s exited with dump=%d, load=%d", a.Command, a.Dump, a.Load)
		if said := strings.TrimSpace(cmp.Or(a.DumpTail, a.LoadTail)); said != "" {
			details[i] += ": " + said
		}
	}
	return run, errors.New("sqlite3 .recover failed to produce a database with tables: " + strings.Join(details, "; "))
}

// zeroHeader overwrites the SQLite file header at path with zeros so .recover scans pages past a corrupt header.
func zeroHeader(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteAt(make([]byte, headerBytes), 0)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// lostAndFound runs sqlite3 .recover on snapshot into a new database in work,
// returning the output path, run metadata, report notes, or *shellRefusal if unavailable.
func lostAndFound(ctx context.Context, snapshot, work string) (string, shellRun, map[string]any, error) {
	bin, version, refusal := findShell(ctx, work)
	if refusal != nil {
		return "", shellRun{}, nil, refusal
	}
	salvaged := filepath.Join(work, lostFile)
	run, err := runRecover(ctx, bin, snapshot, salvaged)
	run.Version = version
	if err != nil {
		return "", run, nil, err
	}
	return salvaged, run, map[string]any{"best_effort": true, "header_zeroed": run.Zeroed}, nil
}

// messageRoles lists valid stored message roles.
var messageRoles = []string{"user", "assistant", "tool", "system"}

// sourceShape matches valid session source identifiers.
var sourceShape = lazyRegexp(`^[a-z][a-z0-9_-]{0,31}$`)

// tokenShape matches lowercase machine token values without spaces.
var tokenShape = lazyRegexp(`^[a-z][a-z0-9_.:-]*$`)

// hashShape matches SHA-256 hex digests for stored prompts.
var hashShape = lazyRegexp(`^[0-9a-f]{64}$`)

// identityColumns returns the required non-substitutable identity columns for the three
// transcript tables; other tables use their primary key columns.
var identityColumns = sync.OnceValue(func() map[string][]string {
	return map[string][]string{
		"sessions":            {"id", "source"},
		"messages":            {"session_id", "role"},
		"session_model_usage": {"session_id", "model"},
	}
})

// sentinels returns the per-table cell validators used to reject misaligned column layouts.
var sentinels = sync.OnceValue(func() map[string]map[string]func(any) bool {
	return map[string]map[string]func(any) bool{
		"sessions":            {"id": knownID, "source": looksLikeSource, "started_at": plausibleTime},
		"messages":            {"session_id": nonEmptyText, "role": isRole, "timestamp": plausibleTime},
		"session_model_usage": {"session_id": nonEmptyText, "model": nonEmptyText},
	}
})

// textShapes returns the format validators for non-empty text columns in transcript tables.
var textShapes = sync.OnceValue(func() map[string]map[string]func(string) bool {
	hash, token := hashShape().MatchString, tokenShape().MatchString
	return map[string]map[string]func(string) bool{
		"sessions": {
			"profile":            blankOr(profile.Shaped),
			"title_source":       blankOr(oneOf(sessions.TitleDerived, sessions.TitleLLM, sessions.TitleUser)),
			"handoff_state":      blankOr(oneOf("pending", "running", "completed", "failed")),
			"approval_mode":      blankOr(oneOf(approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off)),
			"parent_session_id":  sessions.KnownID,
			"system_prompt_hash": blankOr(hash),
			"tools_hash":         blankOr(hash),
			"model_config":       blankOr(isJSON),
			"origin_json":        blankOr(isJSON),
			"cwd":                blankOr(isPath),
			"git_repo_root":      blankOr(isPath),
			"billing_base_url":   blankOr(isURL),
			"billing_mode":       blankOr(token),
			"cost_status":        blankOr(token),
			"cost_source":        blankOr(token),
			"handoff_platform":   blankOr(token),
		},
		"messages": {
			"tool_calls":            blankOr(isJSON),
			"api_content":           blankOr(isJSON),
			"display_metadata":      blankOr(isJSON),
			"absorbed_message_uids": blankOr(isJSON),
			"tool_call_uids":        blankOr(isJSON),
		},
		"session_model_usage": {
			"billing_base_url": blankOr(isURL),
			"billing_mode":     blankOr(token),
			"cost_status":      blankOr(token),
			"cost_source":      blankOr(token),
		},
	}
})

// freshValues returns the generators of unique replacement values for NULL cells where a constant
// default would violate uniqueness constraints.
var freshValues = sync.OnceValue(func() map[string]map[string]func() any {
	return map[string]map[string]func() any{
		"messages": {"message_uid": func() any { return strs.Random(16) }},
	}
})

// knownID reports whether v is a generated session ID.
func knownID(v any) bool {
	text, ok := v.(string)
	return ok && sessions.KnownID(text)
}

// looksLikeSource reports whether v matches sourceShape.
func looksLikeSource(v any) bool {
	text, ok := v.(string)
	return ok && sourceShape().MatchString(text)
}

// plausibleTime reports whether v is a timestamp between plausibleFloor and plausibleCeiling.
func plausibleTime(v any) bool {
	switch n := v.(type) {
	case int64:
		return float64(n) >= plausibleFloor && float64(n) <= plausibleCeiling
	case float64:
		return n >= plausibleFloor && n <= plausibleCeiling
	}
	return false
}

// nonEmptyText reports whether v is a non-empty string.
func nonEmptyText(v any) bool {
	text, ok := v.(string)
	return ok && text != ""
}

// isRole reports whether v is a valid message role.
func isRole(v any) bool {
	text, ok := v.(string)
	return ok && slices.Contains(messageRoles, text)
}

// blankOr accepts an empty string or any string matching rule.
func blankOr(rule func(string) bool) func(string) bool {
	return func(text string) bool { return text == "" || rule(text) }
}

// oneOf matches strings present in set.
func oneOf(set ...string) func(string) bool {
	return func(text string) bool { return slices.Contains(set, text) }
}

// isJSON reports whether text starts with a JSON object or array delimiter.
func isJSON(text string) bool {
	return strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[")
}

// isPath reports whether text starts like an absolute, home-relative, drive, or UNC path.
func isPath(text string) bool {
	return strings.HasPrefix(text, "/") || strings.HasPrefix(text, "~") || strings.HasPrefix(text, `\\`) || len(text) > 1 && text[1] == ':'
}

// isURL reports whether text contains a URL scheme separator.
func isURL(text string) bool {
	return strings.Contains(text, "://")
}

// typeConflicts reports whether a recovered value is incompatible with the declared SQLite column type.
// It is stricter than SQLite affinity rules because writers never store text in numeric columns.
func typeConflicts(value any, declared string) bool {
	if value == nil {
		return false
	}
	affinity := strings.ToUpper(declared)
	switch {
	case strings.Contains(affinity, "INT"):
		_, ok := value.(int64)
		return !ok
	case strings.Contains(affinity, "CHAR"), strings.Contains(affinity, "CLOB"), strings.Contains(affinity, "TEXT"):
		_, ok := value.(string)
		return !ok
	case strings.Contains(affinity, "REAL"), strings.Contains(affinity, "FLOA"), strings.Contains(affinity, "DOUB"):
		switch value.(type) {
		case int64, float64:
			return false
		}
		return true
	}
	return false
}

// parseDefault parses a default value string from PRAGMA table_info.
func parseDefault(text string) any {
	if len(text) >= 2 && strings.HasPrefix(text, "'") && strings.HasSuffix(text, "'") {
		return strings.ReplaceAll(text[1:len(text)-1], "''", "'")
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(text, 64); err == nil {
		return f
	}
	return text
}

// cellKey returns a type-tagged map key for a recovered cell value.
func cellKey(v any) string {
	switch x := v.(type) {
	case nil:
		return "n"
	case int64:
		return "i" + strconv.FormatInt(x, 10)
	case float64:
		return "f" + strconv.FormatFloat(x, 'g', -1, 64)
	case string:
		return "s" + x
	case []byte:
		return "b" + string(x)
	}
	return fmt.Sprintf("o%v", v)
}

// placement describes how recovered rows map into a target table, including column order,
// declared types, NOT NULL substitutes, identity columns, rowid alias, and copy rules.
type placement struct {
	table    string
	columns  []string
	types    map[string]string
	spelled  map[string]string
	subs     map[string]any
	fixed    []string
	required []string
	alias    string
	rule     copyRule
	runtime  bool
}

// readPlacement inspects table metadata from the target database, returning nil if the table is absent.
func readPlacement(ctx context.Context, q querier, table string) (*placement, error) {
	rows, err := q.QueryContext(ctx, `SELECT name, type, "notnull", dflt_value, pk FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	p := &placement{table: table, types: map[string]string{}, spelled: map[string]string{}, subs: map[string]any{},
		runtime: slices.Contains(runtimeTables, table)}
	type column struct {
		name, declared string
		notNull        bool
		fallback       sql.NullString
	}
	var refusing []column
	var keys []column
	for rows.Next() {
		var c column
		var pk int
		if err := rows.Scan(&c.name, &c.declared, &c.notNull, &c.fallback, &pk); err != nil {
			return nil, err
		}
		p.columns = append(p.columns, c.name)
		p.types[strings.ToLower(c.name)], p.spelled[strings.ToLower(c.name)] = c.declared, c.name
		if pk > 0 {
			keys = append(keys, c)
		}
		if c.notNull {
			refusing = append(refusing, c)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(p.columns) == 0 {
		return nil, nil
	}
	// A single-column INTEGER PRIMARY KEY aliases rowid; SQLite stores NULL in the record and .recover puts it in id.
	if len(keys) == 1 && strings.EqualFold(keys[0].declared, "INTEGER") {
		p.alias, keys = keys[0].name, nil
	}
	// Non-row-id primary keys without defaults identify the row in non-transcript tables and never store NULL.
	var owned []string
	for _, c := range keys {
		p.required = append(p.required, c.name)
		if !c.fallback.Valid {
			owned = append(owned, c.name)
		}
	}
	p.fixed = identityColumns()[table]
	if p.fixed == nil {
		p.fixed = owned
	}
	for _, c := range refusing {
		if c.name == p.alias {
			continue
		}
		if !slices.Contains(p.required, c.name) {
			p.required = append(p.required, c.name)
		}
		if slices.Contains(p.fixed, c.name) {
			continue
		}
		affinity := strings.ToUpper(c.declared)
		switch {
		case c.fallback.Valid:
			p.subs[c.name] = parseDefault(c.fallback.String)
		case strings.Contains(affinity, "INT") || strings.Contains(affinity, "REAL") || strings.Contains(affinity, "FLOA") ||
			strings.Contains(affinity, "DOUB"):
			p.subs[c.name] = int64(0)
		default:
			p.subs[c.name] = ""
		}
	}
	return p, rows.Err()
}

// column returns the target table's exact column casing for name, or empty if missing.
func (p *placement) column(name string) string {
	return p.spelled[strings.ToLower(name)]
}

// substituted reports whether column has a non-NULL fallback value.
func (p *placement) substituted(column string) bool {
	_, ok := p.subs[column]
	return ok
}

// substitute returns the fallback value for a NULL cell in column.
func (p *placement) substitute(column string) any {
	if fresh := freshValues()[p.table][strings.ToLower(column)]; fresh != nil {
		return fresh()
	}
	return p.subs[column]
}

// shapedLayout pairs a table name with one reachable historical column order.
type shapedLayout struct {
	table  string
	layout []string
}

// layoutEvidence collects per-width column samples from a single pass over lost_and_found
// rows so layouts can be inferred without buffering the entire database in memory.
type layoutEvidence struct {
	widths map[int]bool
	values []map[string]any
	held   map[int][][]bool
}

// add records one recovered row's width, sample values, and non-NULL positions.
func (e *layoutEvidence) add(table string, cells []any) {
	e.widths[len(cells)] = true
	for len(e.values) < len(cells) {
		e.values = append(e.values, map[string]any{})
	}
	for i, v := range cells {
		if v != nil && len(e.values[i]) < sampleCap {
			e.values[i][cellKey(v)] = v
		}
	}
	if table == "sessions" {
		held := make([]bool, len(cells))
		for i, v := range cells {
			held[i] = v != nil
		}
		e.held[len(cells)] = append(e.held[len(cells)], held)
	}
}

// lostRecord represents one row scanned from a lost_and_found table.
type lostRecord struct {
	table   string
	columns []string
	values  []any
	nfield  int
	counted bool
	id      any
	cells   []any
}

// fieldCount parses the nfield column of a lost_and_found row, treating NULL as 0.
func fieldCount(v any) (int, bool) {
	switch n := v.(type) {
	case nil:
		return 0, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	case string:
		count, err := strconv.Atoi(strings.TrimSpace(n))
		return count, err == nil
	case []byte:
		count, err := strconv.Atoi(strings.TrimSpace(string(n)))
		return count, err == nil
	}
	return 0, false
}

// lostPlacement summarizes rows inserted from lost_and_found, unprofiled sessions, and settled epochs.
type lostPlacement struct {
	Placed     map[string]int64
	Unprofiled []string
	Ledger     carriedLedger
}

// mapper classifies and inserts records from lost_and_found tables into the target database.
type mapper struct {
	ctx      context.Context
	out      *sql.DB
	keep     *keeper
	at       int64
	places   map[string]*placement
	shaped   map[int][]shapedLayout
	layouts  map[string]map[int][]string
	sessions int
	sourceAt []int
	usage    int
	// autoNumbered tracks AUTOINCREMENT tables (lowercased) in the target database.
	autoNumbered map[string]bool
	// Counters and metadata for the rescue report; sequences tracks max sqlite_sequence values.
	mapped, excluded                    map[string]int64
	sequences                           map[string]int64
	guessedWidths                       map[string][]int
	byLayout, guessed, unmapped, missed int64
	conflicts, refused, derived         int64
	sequenceRows                        int64
	unprofiled                          []string
}

// newMapper initializes a mapper with target table placements, reachable layouts, and AUTOINCREMENT tables.
func newMapper(ctx context.Context, out *sql.DB, widest int, keep *keeper) (*mapper, error) {
	m := &mapper{ctx: ctx, out: out, keep: keep, at: time.Now().Unix(), places: map[string]*placement{}, shaped: map[int][]shapedLayout{},
		layouts: map[string]map[int][]string{}, mapped: map[string]int64{"sessions": 0, "messages": 0, "session_model_usage": 0},
		excluded: map[string]int64{}, guessedWidths: map[string][]int{}, autoNumbered: map[string]bool{}, sequences: map[string]int64{}}
	rules := copyRules(m.at)
	for _, table := range slices.Sorted(maps.Keys(schemaHistory())) {
		p, err := readPlacement(ctx, out, table)
		if err != nil {
			return nil, err
		}
		if p == nil {
			continue
		}
		p.rule = rules[table]
		m.places[table] = p
		if _, kind := identityColumns()[table]; kind {
			continue
		}
		layouts, err := reachableLayouts(table, func(layout []string, _ int) bool { return len(layout) <= widest })
		if err != nil {
			return nil, err
		}
		for layout := range layouts {
			m.shaped[len(layout)] = append(m.shaped[len(layout)], shapedLayout{table: table, layout: layout})
		}
	}
	snapshots, err := declaredSnapshots("sessions")
	if err != nil {
		return nil, err
	}
	m.sessions = math.MaxInt
	for _, snapshot := range snapshots {
		m.sessions = min(m.sessions, len(snapshot))
		if at := columnIndex(snapshot, "source"); at >= 0 && !slices.Contains(m.sourceAt, at) {
			m.sourceAt = append(m.sourceAt, at)
		}
	}
	usage, err := declaredColumns("session_model_usage")
	if err != nil {
		return nil, err
	}
	m.usage = len(usage)
	rows, err := out.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND sql LIKE '%AUTOINCREMENT%'`)
	if err != nil {
		return nil, err
	}
	numbered, err := collect(rows)
	if err != nil {
		return nil, err
	}
	for _, table := range numbered {
		m.autoNumbered[strings.ToLower(table)] = true
	}
	return m, nil
}

// sequenceOf recognizes recovered sqlite_sequence rows (table name and integer sequence) and returns the lowercased table name and value.
func (m *mapper) sequenceOf(r lostRecord) (string, int64, bool) {
	if !r.counted || len(r.cells) != 2 {
		return "", 0, false
	}
	name, named := r.cells[0].(string)
	seq, numbered := r.cells[1].(int64)
	if !named || !numbered || !m.autoNumbered[strings.ToLower(name)] {
		return "", 0, false
	}
	return strings.ToLower(name), seq, true
}

// fits reports whether value is valid for column in table according to sentinels, declared type, and textShapes.
func (m *mapper) fits(table, column string, value any) bool {
	if value == nil {
		return true
	}
	lower := strings.ToLower(column)
	if rule := sentinels()[table][lower]; rule != nil && !rule(value) {
		return false
	}
	p := m.places[table]
	if p == nil {
		return true
	}
	declared, ok := p.types[lower]
	if !ok {
		return true
	}
	if typeConflicts(value, declared) {
		return false
	}
	text, ok := value.(string)
	if !ok {
		return true
	}
	rule := textShapes()[table][lower]
	return rule == nil || rule(text)
}

// recordFits reports whether cells satisfy all column constraints for layout in table.
func (m *mapper) recordFits(table string, layout []string, cells []any) bool {
	p := m.places[table]
	for i, column := range layout {
		value := cells[i]
		switch {
		case strings.EqualFold(column, p.alias):
			if value != nil {
				return false
			}
		case value == nil:
			if slices.ContainsFunc(p.required, func(c string) bool { return strings.EqualFold(c, column) }) {
				return false
			}
		case !m.fits(table, column, value):
			return false
		}
	}
	return true
}

// kindOf identifies the target table for a lostRecord, or returns matching candidates if ambiguous.
// Transcript tables match by structural cells at any width; other tables match unique layouts.
func (m *mapper) kindOf(r lostRecord) (string, []string) {
	if !r.counted {
		return "", nil
	}
	cells := r.cells
	switch {
	case len(cells) >= 3 && cells[0] == nil:
		if nonEmptyText(cells[1]) && isRole(cells[2]) {
			return "messages", nil
		}
	case len(cells) > 1 && knownID(cells[0]):
		if r.nfield == m.usage && nonEmptyText(cells[1]) {
			return "session_model_usage", nil
		}
		if r.nfield >= m.sessions && slices.ContainsFunc(m.sourceAt, func(at int) bool { return at < len(cells) && looksLikeSource(cells[at]) }) {
			return "sessions", nil
		}
	}
	var fits []string
	for _, s := range m.shaped[len(cells)] {
		if !slices.Contains(fits, s.table) && m.recordFits(s.table, s.layout, cells) {
			fits = append(fits, s.table)
		}
	}
	if len(fits) == 1 {
		return fits[0], nil
	}
	return "", fits
}

// inferLayouts determines column names per row width by walking schema history and filtering
// out orders contradicted by cell types, sentinels, text shapes, or session handoff invariants.
func (m *mapper) inferLayouts(table string, e *layoutEvidence) map[int][]string {
	if e == nil || len(e.widths) == 0 {
		return nil
	}
	widest := slices.Max(slices.Collect(maps.Keys(e.widths)))
	verdicts := map[string]bool{}
	fits := func(column string, value any) bool {
		key := strings.ToLower(column) + "\x00" + cellKey(value)
		verdict, ok := verdicts[key]
		if !ok {
			verdict = m.fits(table, column, value)
			verdicts[key] = verdict
		}
		return verdict
	}
	invariants := map[[3]int]bool{}
	holds := func(layout []string) bool {
		rows := e.held[len(layout)]
		errorAt, stateAt := columnIndex(layout, "handoff_error"), columnIndex(layout, "handoff_state")
		if len(rows) == 0 || errorAt < 0 || stateAt < 0 {
			return true
		}
		key := [3]int{len(layout), errorAt, stateAt}
		verdict, ok := invariants[key]
		if !ok {
			verdict = !slices.ContainsFunc(rows, func(held []bool) bool { return held[errorAt] && !held[stateAt] })
			invariants[key] = verdict
		}
		return verdict
	}
	accept := func(layout []string, first int) bool {
		if len(layout) > widest {
			return false
		}
		for i := first; i < min(len(layout), len(e.values)); i++ {
			for _, v := range e.values[i] {
				if !fits(layout[i], v) {
					return false
				}
			}
		}
		return holds(layout)
	}
	layouts, err := reachableLayouts(table, accept)
	if err != nil {
		return nil
	}
	survivors := map[int][][]string{}
	for layout := range layouts {
		if e.widths[len(layout)] {
			survivors[len(layout)] = append(survivors[len(layout)], layout)
		}
	}
	out := map[int][]string{}
	for width, found := range survivors {
		consensus := make([]string, width)
		for i := range consensus {
			name := found[0][i]
			for _, other := range found[1:] {
				if !strings.EqualFold(other[i], name) {
					name = ""
					break
				}
			}
			consensus[i] = name
		}
		out[width] = consensus
	}
	return out
}

// eachRecord invokes fn for every row across all lost_and_found tables.
func eachRecord(ctx context.Context, lf *sql.DB, tables []string, fn func(r lostRecord) error) error {
	for _, table := range tables {
		if err := tableRecords(ctx, lf, table, fn); err != nil {
			return err
		}
	}
	return nil
}

// tableRecords scans and invokes fn for every row in one lost_and_found table.
func tableRecords(ctx context.Context, lf *sql.DB, table string, fn func(r lostRecord) error) error {
	rows, err := lf.QueryContext(ctx, `SELECT * FROM `+sqlitex.Quote(table))
	if err != nil {
		return err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return err
	}
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return err
		}
		r := lostRecord{table: table, columns: columns, values: values, id: values[3]}
		if r.nfield, r.counted = fieldCount(values[2]); r.counted {
			r.cells = values[4 : 4+min(max(r.nfield, 0), len(values)-4)]
		}
		if err := fn(r); err != nil {
			return err
		}
	}
	return rows.Err()
}

// schemaKinds lists object types stored in sqlite_master.
var schemaKinds = []string{"table", "index", "view", "trigger"}

// derived reports whether a record is a recreatable index, FTS shadow block, or sqlite_master entry.
func derived(r lostRecord) bool {
	if !r.counted {
		return false
	}
	if r.id == nil {
		return true
	}
	if len(r.cells) == 5 {
		if kind, ok := r.cells[0].(string); ok && slices.Contains(schemaKinds, kind) && nonEmptyText(r.cells[1]) && nonEmptyText(r.cells[2]) {
			return true
		}
	}
	if len(r.cells) != 2 || r.cells[0] != nil {
		return false
	}
	_, block := r.cells[1].([]byte)
	return block
}

// unplacedWhy explains why a lostRecord could not be assigned to a single table.
func unplacedWhy(r lostRecord, fits []string) string {
	switch {
	case !r.counted:
		return "cannot parse record field count"
	case len(fits) > 1:
		return "record matches multiple tables: " + strings.Join(fits, ", ")
	}
	return "record matches no table schema"
}

// place inserts one lostRecord into table using its inferred layout or positional fallback.
// Unmapped, excluded, conflicted, or constraint-rejected rows are recorded or routed to keeper.
func (m *mapper) place(tx *sql.Tx, statements map[string]*sql.Stmt, r lostRecord, table string) error {
	p := m.places[table]
	if p.runtime {
		m.excluded[table]++
		return nil
	}
	values := map[string]any{}
	var order []string
	set := func(column string, value any) {
		if _, ok := values[column]; !ok {
			order = append(order, column)
		}
		values[column] = value
	}
	fill := func(column string, value any) {
		if value == nil && p.substituted(column) {
			value = p.substitute(column)
		}
		set(column, value)
	}
	layout := m.layouts[table][len(r.cells)]
	if layout != nil {
		for i, name := range layout {
			if column := p.column(name); name != "" && column != "" && column != p.alias {
				fill(column, r.cells[i])
			}
		}
	} else {
		m.guessed++
		if !slices.Contains(m.guessedWidths[table], len(r.cells)) {
			m.guessedWidths[table] = append(m.guessedWidths[table], len(r.cells))
		}
		for i, column := range p.columns[:min(len(r.cells), len(p.columns))] {
			if column != p.alias {
				fill(column, r.cells[i])
			}
		}
	}
	// Populate trailing NOT NULL columns absent from short historical rows with their fallback values.
	for _, column := range p.columns {
		if _, placed := values[column]; !placed && p.substituted(column) {
			set(column, p.substitute(column))
		}
	}
	if p.alias != "" {
		set(p.alias, r.id)
	}
	for _, column := range slices.Sorted(maps.Keys(p.rule.Values)) {
		if _, placed := values[column]; !placed {
			set(column, nil)
		}
	}
	keep := func(reason string) error {
		return m.keep.keep(m.ctx, r.table, r.columns, r.values, reason, table, r.id)
	}
	if len(order) == 0 {
		m.unmapped++
		return keep("no record cells map to columns of " + table)
	}
	if p.rule.Keep != "" {
		args := make([]any, len(p.columns))
		named := make([]string, len(p.columns))
		for i, column := range p.columns {
			args[i], named[i] = values[column], "? AS "+sqlitex.Quote(column)
		}
		var kept bool
		err := tx.QueryRowContext(m.ctx, `SELECT COALESCE((`+p.rule.Keep+`), 0) FROM (SELECT `+strings.Join(named, ", ")+`)`, args...).Scan(&kept)
		switch {
		case err != nil && !refusedRow(err):
			return err
		case err == nil && kept:
		case p.rule.Lost || err != nil:
			m.refused++
			return keep(cmp.Or(p.rule.Reason, "target database rejected the row"))
		default:
			m.excluded[table]++
			return nil
		}
	}
	key := table + "\x00" + strings.Join(order, "\x00")
	statement := statements[key]
	if statement == nil {
		written, read, given := make([]string, len(order)), make([]string, len(order)), make([]string, len(order))
		for i, column := range order {
			written[i] = sqlitex.Quote(column)
			read[i] = written[i]
			if expression, ok := p.rule.Values[column]; ok {
				read[i] = expression
			}
			given[i] = "? AS " + written[i]
		}
		var err error
		statement, err = tx.PrepareContext(m.ctx, `INSERT OR IGNORE INTO `+sqlitex.Quote(table)+` (`+strings.Join(written, ", ")+`) SELECT `+
			strings.Join(read, ", ")+` FROM (SELECT `+strings.Join(given, ", ")+`)`)
		if err != nil {
			return err
		}
		statements[key] = statement
	}
	args := make([]any, len(order))
	for i, column := range order {
		args[i] = values[column]
	}
	result, err := statement.ExecContext(m.ctx, args...)
	switch {
	case err != nil && refusedRow(err):
		m.unmapped++
		return keep("target database rejected the row: " + err.Error())
	case err != nil:
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		m.conflicts++
		return keep("target database already has a row in " + table + " with the same key")
	}
	m.mapped[table]++
	if layout != nil {
		m.byLayout++
	}
	if id, ok := values[p.column("id")].(string); ok && table == "sessions" {
		if owner, _ := values[p.column("profile")].(string); owner == "" {
			m.unprofiled = append(m.unprofiled, id)
		}
	}
	return nil
}

// run executes two passes: first collecting schema evidence and sequence floors while recording
// unclassifiable rows, then inferring layouts and inserting rows in chunked transactions.
func (m *mapper) run(lf *sql.DB, tables []string, chunk int, progress sessions.Progress) error {
	evidence := map[string]*layoutEvidence{}
	err := eachRecord(m.ctx, lf, tables, func(r lostRecord) error {
		if derived(r) {
			m.derived++
			return nil
		}
		// Exclude changes sequence numbers since the target database starts a fresh change feed.
		if name, seq, ok := m.sequenceOf(r); ok {
			m.sequenceRows++
			if slices.Contains(canonical, name) {
				m.sequences[name] = max(m.sequences[name], seq)
			}
			return nil
		}
		table, fits := m.kindOf(r)
		if table == "" {
			m.missed++
			return m.keep.keep(m.ctx, r.table, r.columns, r.values, unplacedWhy(r, fits), "", r.id)
		}
		e := evidence[table]
		if e == nil {
			e = &layoutEvidence{widths: map[int]bool{}, held: map[int][][]bool{}}
			evidence[table] = e
		}
		e.add(table, r.cells)
		return nil
	})
	if err != nil {
		return err
	}
	for table, e := range evidence {
		if layouts := m.inferLayouts(table, e); len(layouts) > 0 {
			m.layouts[table] = layouts
		}
	}
	var tx *sql.Tx
	statements := map[string]*sql.Stmt{}
	held, told := 0, time.Now()
	release := func() {
		for key, statement := range statements {
			statement.Close()
			delete(statements, key)
		}
	}
	defer func() {
		release()
		if tx != nil {
			tx.Rollback()
		}
	}()
	commit := func() error {
		if tx == nil {
			return nil
		}
		release()
		err := tx.Commit()
		tx, held = nil, 0
		return err
	}
	err = eachRecord(m.ctx, lf, tables, func(r lostRecord) error {
		if _, _, numbers := m.sequenceOf(r); derived(r) || numbers {
			return nil
		}
		table, _ := m.kindOf(r)
		if table == "" {
			return nil
		}
		if tx == nil {
			begun, err := m.out.BeginTx(m.ctx, nil)
			if err != nil {
				return err
			}
			tx = begun
		}
		if err := m.place(tx, statements, r, table); err != nil {
			return err
		}
		if held++; held >= chunk {
			if err := commit(); err != nil {
				return err
			}
		}
		if time.Since(told) >= time.Second {
			told = time.Now()
			progress(fmt.Sprintf("  Placed %s from raw pages so far", strs.Count(int(m.total()), "row")), sessions.ToneSaid)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return commit()
}

// total returns the total number of rows placed across all tables.
func (m *mapper) total() int64 {
	var n int64
	for _, count := range m.mapped {
		n += count
	}
	return n
}

// report populates lost_and_found metrics and inferred layouts into notes.
func (m *mapper) report(notes map[string]any) {
	notes["derived_rows"], notes["sequence_rows"] = m.derived, m.sequenceRows
	inferred := map[string]map[string][]any{}
	for table, byWidth := range m.layouts {
		widths := map[string][]any{}
		for width, layout := range byWidth {
			names := make([]any, len(layout))
			for i, name := range layout {
				if name != "" {
					names[i] = name
				}
			}
			widths[strconv.Itoa(width)] = names
		}
		inferred[table] = widths
	}
	notes["mapped"], notes["mapped_by_layout"], notes["inferred_layouts"] = m.mapped, m.byLayout, inferred
	notes["unrecognized_layout_rows"], notes["unrecognized_layout_widths"] = m.guessed, m.guessedWidths
	notes["unmapped_rows"], notes["insert_conflicts"], notes["refused_rows"], notes["excluded_rows"] = m.missed+m.unmapped, m.conflicts,
		m.refused, m.excluded
}

// mapLostAndFound classifies and inserts rows from lost_and_found tables into out,
// preserving unplaced rows in keep, restoring sequence floors, and settling rescued epochs.
func mapLostAndFound(ctx context.Context, lost, out string, chunk int, notes map[string]any, keep *keeper,
	progress sessions.Progress) (lostPlacement, error) {
	result := lostPlacement{Placed: map[string]int64{}}
	if err := registerFunctions(); err != nil {
		return result, err
	}
	from, err := sqlitex.URI(lost, "mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return result, err
	}
	lf, err := sql.Open("sqlite", from)
	if err != nil {
		return result, err
	}
	defer lf.Close()
	to, err := sqlitex.URI(out, "_pragma=busy_timeout(5000)&_pragma=foreign_keys(0)")
	if err != nil {
		return result, err
	}
	db, err := sql.Open("sqlite", to)
	if err != nil {
		return result, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := lf.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'lost_and_found%' ORDER BY name`)
	if err != nil {
		return result, err
	}
	named, err := collect(rows)
	if err != nil {
		return result, err
	}
	notes["lost_and_found_tables"] = append([]string{}, named...)
	var tables []string
	widest := 0
	for _, name := range named {
		rows, err := lf.QueryContext(ctx, `SELECT name FROM pragma_table_info(?) ORDER BY cid`, name)
		if err != nil {
			return result, err
		}
		columns, err := collect(rows)
		if err != nil {
			return result, err
		}
		if len(columns) < 4 || !slices.Equal(columns[:3], []string{"rootpgno", "pgno", "nfield"}) {
			continue
		}
		var most sql.NullInt64
		if err := lf.QueryRowContext(ctx, `SELECT MAX(CAST(nfield AS INTEGER)) FROM `+sqlitex.Quote(name)).Scan(&most); err != nil {
			return result, err
		}
		widest = max(widest, int(most.Int64))
		tables = append(tables, name)
	}
	m, err := newMapper(ctx, db, widest, keep)
	if err != nil {
		return result, err
	}
	if err := m.run(lf, tables, chunk, progress); err != nil {
		return result, err
	}
	m.report(notes)
	if err := floorSequences(ctx, db, m.sequences); err != nil {
		return result, err
	}
	result.Ledger, err = retireRescued(ctx, db, m.at)
	if err != nil {
		return result, err
	}
	result.Ledger.Sequences = m.sequences
	for table, n := range m.mapped {
		if n > 0 {
			result.Placed[table] = n
		}
	}
	result.Unprofiled = m.unprofiled
	return result, nil
}

// standInQuery resolves the best-available profile for an orphaned session from related tables, defaulting to ?2.
const standInQuery = `SELECT COALESCE(
	(SELECT s.profile FROM sessions AS s WHERE (s.parent_session_id = ?1 OR s.conversation_id = ?1) AND s.profile <> ''
		ORDER BY s.started_at, s.id LIMIT 1),
	(SELECT r.profile FROM session_receipts AS r WHERE r.session_id = ?1 AND r.profile <> ''),
	(SELECT b.profile FROM telegram_topic_bindings AS b WHERE b.session_id = ?1 AND b.profile <> '' ORDER BY b.linked_at LIMIT 1),
	(SELECT d.profile FROM async_delegations AS d WHERE d.parent_session_id = ?1 AND d.profile <> '' ORDER BY d.dispatched_at LIMIT 1),
	?2)`

// standInUsage assigns profiles to unprofiled sessions (deduplicating colliding titles)
// and creates placeholder sessions for orphaned usage rows that have no messages.
func standInUsage(ctx context.Context, out string, unprofiled []string) (int64, int64, error) {
	if err := registerFunctions(); err != nil {
		return 0, 0, err
	}
	uri, err := sqlitex.URI(out, "_pragma=busy_timeout(5000)&_pragma=foreign_keys(0)")
	if err != nil {
		return 0, 0, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return 0, 0, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var made, usage int64
	err = rescueTx(ctx, db, func(tx *sql.Tx) error {
		most := profile.Default
		err := tx.QueryRowContext(ctx, `SELECT profile FROM sessions WHERE source <> ? AND profile <> '' GROUP BY profile ORDER BY COUNT(*) DESC,
			profile LIMIT 1`, recoveredSource).Scan(&most)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		ownerOf := func(id string) (string, error) {
			var owner string
			err := tx.QueryRowContext(ctx, standInQuery, id, most).Scan(&owner)
			return owner, err
		}
		for _, id := range unprofiled {
			owner, err := ownerOf(id)
			if err != nil {
				return err
			}
			// Deduplicate titles that already exist in the resolved profile.
			var title sql.NullString
			switch err := tx.QueryRowContext(ctx, `SELECT title FROM sessions WHERE id = ? AND profile = ''`, id).Scan(&title); {
			case errors.Is(err, sql.ErrNoRows):
				continue
			case err != nil:
				return err
			}
			if title.Valid {
				var taken int64
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE profile = ? AND title = ?`, owner, title.String).
					Scan(&taken); err != nil {
					return err
				}
				if taken > 0 {
					if title.String, err = nextTitle(ctx, tx, owner, title.String); err != nil {
						return err
					}
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET profile = ?, title = ? WHERE id = ? AND profile = ''`, owner, title, id); err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT u.session_id, MIN(u.first_seen) FROM session_model_usage AS u WHERE NOT EXISTS (SELECT 1
			FROM sessions WHERE sessions.id = u.session_id) AND NOT EXISTS (SELECT 1 FROM messages AS m WHERE m.session_id = u.session_id)
			GROUP BY u.session_id ORDER BY 2, 1`)
		if err != nil {
			return err
		}
		type orphan struct {
			id    string
			start any
		}
		var orphans []orphan
		for rows.Next() {
			var o orphan
			if err := rows.Scan(&o.id, &o.start); err != nil {
				rows.Close()
				return err
			}
			if o.start == nil {
				o.start = 0.0
			}
			orphans = append(orphans, o)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		rows, err = tx.QueryContext(ctx, `SELECT title FROM sessions WHERE title LIKE ?`, strings.Replace(standInTitle, "%d", "%", 1))
		if err != nil {
			return err
		}
		titles, err := collect(rows)
		if err != nil {
			return err
		}
		taken := map[string]bool{}
		for _, title := range titles {
			taken[title] = true
		}
		number := 1
		for _, o := range orphans {
			owner, err := ownerOf(o.id)
			if err != nil {
				return err
			}
			title := fmt.Sprintf(standInTitle, number)
			for taken[title] {
				number++
				title = fmt.Sprintf(standInTitle, number)
			}
			taken[title] = true
			n, err := rowsChanged(ctx, tx, `INSERT INTO sessions (id, profile, source, started_at, title, title_source, message_count)
				VALUES (?, ?, ?, ?, ?, ?, 0)`, o.id, owner, recoveredSource, o.start, title, sessions.TitleUser)
			if err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("failed to create placeholder session for usage of %s", o.id)
			}
			made++
		}
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_model_usage`).Scan(&usage)
	})
	return made, usage, err
}

// keeper writes rows that could not be placed or were removed during finalization into
// a companion SQLite database beside the target file so no readable data is lost.
type keeper struct {
	dir, base string
	file      string
	db        *sql.DB
	tx        *sql.Tx
	// Prepared INSERT statements, used table names (lowercased), and kept row counts.
	inserts map[string]string
	named   map[string]bool
	counts  map[string]int64
}

// newKeeper creates a keeper for target database base inside dir.
func newKeeper(dir, base string) *keeper {
	return &keeper{dir: dir, base: base, inserts: map[string]string{}, named: map[string]bool{}, counts: map[string]int64{}}
}

// keptColumns are prepended to each kept table to record why and where the row originated.
var keptColumns = []string{"unplaced_reason", "unplaced_table", "unplaced_rowid"}

// keep appends one unplaced row to its corresponding kept table.
func (k *keeper) keep(ctx context.Context, table string, columns []string, values []any, reason, meant string, rowid any) error {
	if k.db == nil {
		made, err := os.CreateTemp(k.dir, k.base+".unplaced-*")
		if err != nil {
			return err
		}
		k.file = made.Name()
		if err := made.Close(); err != nil {
			return err
		}
		uri, err := sqlitex.URI(k.file, "_pragma=busy_timeout(5000)")
		if err != nil {
			return err
		}
		if k.db, err = sql.Open("sqlite", uri); err != nil {
			return err
		}
		k.db.SetMaxOpenConns(1)
		if k.tx, err = k.db.BeginTx(ctx, nil); err != nil {
			return err
		}
	}
	key := table + "\x00" + strings.Join(columns, "\x00")
	insert, ok := k.inserts[key]
	if !ok {
		kept := table
		for n := 2; k.named[strings.ToLower(kept)]; n++ {
			kept = table + "_" + strconv.Itoa(n)
		}
		k.named[strings.ToLower(kept)] = true
		names := slices.Concat(keptColumns, columns)
		seen := map[string]bool{}
		quoted := make([]string, len(names))
		for i, name := range names {
			unique := name
			for n := 1; seen[strings.ToLower(unique)]; n++ {
				unique = name + "_" + strconv.Itoa(n)
			}
			seen[strings.ToLower(unique)] = true
			quoted[i] = sqlitex.Quote(unique)
		}
		declared := slices.Clone(quoted)
		declared[0], declared[1], declared[2] = declared[0]+" TEXT", declared[1]+" TEXT", declared[2]+" INTEGER"
		if _, err := k.tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+sqlitex.Quote(kept)+` (`+strings.Join(declared, ", ")+`)`); err != nil {
			return err
		}
		insert = `INSERT INTO ` + sqlitex.Quote(kept) + ` (` + strings.Join(quoted, ", ") + `) VALUES (` + marks(len(quoted)) + `)`
		k.inserts[key] = insert
	}
	if _, err := k.tx.ExecContext(ctx, insert, slices.Concat([]any{reason, meant, rowid}, values)...); err != nil {
		return err
	}
	k.counts[table]++
	return nil
}

// keepSkipped copies readable rows from skipped rowid ranges in source into the keeper database.
func (k *keeper) keepSkipped(ctx context.Context, source string, copies map[string]*copyReport) error {
	var tables []string
	for _, table := range slices.Sorted(maps.Keys(copies)) {
		if c := copies[table]; c != nil && len(c.Skipped) > 0 {
			tables = append(tables, table)
		}
	}
	if len(tables) == 0 {
		return nil
	}
	uri, err := sqlitex.URI(source, "mode=ro&_pragma=busy_timeout(1000)&_pragma=writable_schema(1)")
	if err != nil {
		return err
	}
	in, err := sql.Open("sqlite", uri)
	if err != nil {
		return err
	}
	defer in.Close()
	for _, table := range tables {
		for _, r := range copies[table].Skipped {
			if err := k.keepRange(ctx, in, table, r); err != nil {
				return err
			}
		}
	}
	return nil
}

// keepRange reads rows within a skipped rowid range until the first scan or query error.
func (k *keeper) keepRange(ctx context.Context, in *sql.DB, table string, r skipped) error {
	rows, err := in.QueryContext(ctx, `SELECT rowid, * FROM `+sqlitex.Quote(table)+` WHERE rowid BETWEEN ? AND ? ORDER BY rowid`, r.Low, r.High)
	if err != nil {
		return ctx.Err()
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return ctx.Err()
	}
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if rows.Scan(targets...) != nil {
			break
		}
		if err := k.keep(ctx, table, columns[1:], values[1:], r.Error, table, values[0]); err != nil {
			return err
		}
	}
	// A read error inside the damaged range ends this range's salvage the same way a scan error does, so it is not reported.
	_ = rows.Err()
	return ctx.Err()
}

// total returns the total count of unplaced rows written to keeper.
func (k *keeper) total() int64 {
	var n int64
	for _, count := range k.counts {
		n += count
	}
	return n
}

// publish commits the keeper database and places it at final.unplaced.db if no file exists there.
func (k *keeper) publish(final string) (string, error) {
	if k.db == nil {
		return "", nil
	}
	err := k.tx.Commit()
	k.tx = nil
	if closeErr := k.db.Close(); err == nil {
		err = closeErr
	}
	k.db = nil
	if err != nil {
		return "", err
	}
	target := final + ".unplaced.db"
	for _, sidecar := range rescueSidecars {
		if fsx.Lexists(target + sidecar) {
			return k.file, nil
		}
	}
	switch err := os.Link(k.file, target); {
	case err == nil:
		os.Remove(k.file)
	case errors.Is(err, fs.ErrExist):
		return k.file, nil
	default:
		// Fall back to rename on filesystems without hard links.
		if err := os.Rename(k.file, target); err != nil {
			return k.file, nil
		}
	}
	k.file = target
	return target, nil
}

// discard rolls back, closes, and removes any temporary keeper files.
func (k *keeper) discard() {
	if k.tx != nil {
		k.tx.Rollback()
		k.tx = nil
	}
	if k.db != nil {
		k.db.Close()
		k.db = nil
	}
	if k.file != "" {
		for _, sidecar := range rescueSidecars {
			os.Remove(k.file + sidecar)
		}
		k.file = ""
	}
}
