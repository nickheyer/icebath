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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Limits of a rebuild from the raw pages: how long one .recover may run, how long the shell may take to answer its probe or its version,
// how long the read of the damaged copy may go on once the load of its output ended, how much of the end of each error output is held,
// and how many characters of it the report gives
const (
	shellTimeout = time.Hour
	probeTimeout = 30 * time.Second
	drainWait    = time.Minute
	stderrKept   = 64 << 10
	tailRunes    = 2000
)

// headerBytes is the size of the header on the first page of a SQLite file, which a rebuild clears in its private copy when the shell
// refuses the copy as not a database
const headerBytes = 100

// plausibleCeiling is the latest time, in Unix seconds, that a rebuilt cell can hold as a session start or a message time: the year 2096.
// plausibleFloor in verify.go is the earliest
const plausibleCeiling = 4e9

// sampleCap caps how many different values of each position in the rebuilt rows the layout inference weighs. A few hundred values tell
// the columns apart as well as every value does, and the rows repeat their values heavily
const sampleCap = 512

// lostFile is the name of the database that the shell rebuilds from the raw pages, in the work folder of the rescue
const lostFile = "lost_and_found.db"

// walResetGuide says what the WAL-reset bug does and which versions of SQLite are free of it
const walResetGuide = "the WAL-reset bug (https://sqlite.org/wal.html#walresetbug), by which a shell that opens a database can delete the " +
	"write-ahead log that another process still uses and split the database in two, losing writes that were saved. Versions 3.51.3 and " +
	"later are free of it, and so are 3.50.7 and 3.44.6 and the later releases of their lines"

// shellGuide says which sqlite3 shell a rebuild from the raw pages needs
const shellGuide = "Install a sqlite3 shell of version 3.51.3 or later that includes the sqlite_dbpage extension, as the builds from " +
	"sqlite.org do, put it on PATH, then rescue again with Partial on."

// shellRefusal is why no sqlite3 shell on PATH can rebuild rows from the raw pages: missing when there is none, no_dbpage when the shell
// can't run .recover, and wal_reset_vulnerable when its version has the WAL-reset bug
type shellRefusal struct {
	Reason  string `json:"reason"`
	Binary  string `json:"binary,omitempty"`
	Version string `json:"version,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// Error says why the shell can't be used and what to install
func (r *shellRefusal) Error() string {
	switch r.Reason {
	case "missing":
		return "no sqlite3 shell is on PATH, and only its .recover command reads rows from the raw pages. " + shellGuide
	case "no_dbpage":
		return "the sqlite3 shell at " + r.Binary + " can't run .recover, because it was built without the sqlite_dbpage extension. " +
			shellGuide
	}
	return "the sqlite3 shell at " + r.Binary + " is not safe to use on a copy of a session database: it " + r.Detail + ". " + shellGuide
}

// versionShape finds the version that sqlite3 --version prints first
var versionShape = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// findShell returns the sqlite3 shell on PATH that a rebuild from the raw pages can use and the version it reports, or why none can be
// used. Being on PATH is not enough: the shell must run .recover, which needs the sqlite_dbpage extension that some builds of the system
// leave out, and its version must be free of the WAL-reset bug by resetBug, the rule that holds the SQLite of this build, so the two never
// disagree. A shell whose version can't be read is not refused for its version. The probe of .recover reads a database it makes in a
// folder of its own under probes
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
		log.Warn().Str("shell", bin).Str("version", text).Msg("The sqlite3 shell has the WAL-reset bug, so a rescue does not use it")
		return "", "", &shellRefusal{Reason: "wal_reset_vulnerable", Binary: bin, Version: text,
			Detail: "reports version " + text + ", which has " + walResetGuide}
	}
	return bin, text, nil
}

// shellVersion returns the version that the shell at bin reports, and false when it can't run, fails, or prints no version
func shellVersion(ctx context.Context, bin string) ([3]int, bool) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := proc.Helper(ctx, nil, bin, "--version")
	printed := &tailBuffer{limit: stderrKept}
	cmd.Stdout = printed
	if err := cmd.Run(); err != nil {
		return [3]int{}, false
	}
	match := versionShape.FindSubmatch(printed.data)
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

// shellRecovers reports whether the shell at bin can run .recover: over a database of one row, made in a folder of its own under probes,
// it ends well and does not say that sqlite_dbpage is missing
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

// tailBuffer holds the last limit bytes written to it, so the output of a child, however long, is read as it comes without holding all of
// it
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

// tail returns the last tailRunes characters held, with every byte that is not UTF-8 replaced
func (b *tailBuffer) tail() string {
	return strs.Tail(strings.ToValidUTF8(string(b.data), string(utf8.RuneError)), tailRunes)
}

// shellAttempt is one run of a .recover command: the command, the exit codes of the read of the damaged copy and of the load of its
// output, the end of what each printed as errors, and whether the load made a database that holds a table
type shellAttempt struct {
	Command  string `json:"command"`
	Dump     int    `json:"dump_returncode"`
	Load     int    `json:"load_returncode"`
	DumpTail string `json:"dump_stderr_tail"`
	LoadTail string `json:"load_stderr_tail"`
	Usable   bool   `json:"usable"`
}

// shellRun is what the sqlite3 shell did for a rebuild: the shell and the version it reports, every .recover it ran, and whether the header
// of the private copy was cleared first
type shellRun struct {
	Binary   string         `json:"binary"`
	Version  string         `json:"version,omitempty"`
	Attempts []shellAttempt `json:"attempts"`
	Zeroed   bool           `json:"header_zeroed,omitempty"`
}

// recoverOnce runs one .recover command of the shell at bin over the snapshot, opened read-only, and streams what it prints into a second
// shell that loads it into a new database at out, so no part of the rebuild is held in memory. The error output of each shell is read as
// it comes and only its end is held, so a damaged copy that makes the read print more than a pipe holds never stalls it. A run that
// passes shellTimeout is stopped and fails, and the read is given drainWait to end once the load has ended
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
	// The shells hold their own ends of the pipe, so the load reads to the end of what the read prints, and a load that dies ends the read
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
		return attempt, fmt.Errorf("sqlite3 %s ran for more than %s and was stopped", command, shellTimeout)
	}
	attempt.Dump, attempt.Load = dump.ProcessState.ExitCode(), load.ProcessState.ExitCode()
	attempt.DumpTail, attempt.LoadTail = dumpErr.tail(), loadErr.tail()
	attempt.Usable = usableRebuild(ctx, out)
	return attempt, nil
}

// recoverAttempts runs .recover --ignore-freelist, which leaves out the rows of deleted pages, and then plain .recover, which older shells
// know, until one makes a usable database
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

// usableRebuild reports whether the database at path is there, is not empty and holds a table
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

// runRecover rebuilds the rows of the snapshot into a new database at out with the shell at bin. A shell refuses a file whose first page
// has a damaged header as not a database although the pages behind it are whole, so on that refusal the header of the snapshot is cleared
// and both commands run again: a cleared header makes .recover read the page size and the layout from the pages themselves. The snapshot
// is the private copy of the rescue, never the damaged file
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
		details[i] = fmt.Sprintf("%s ended with %d and its load with %d", a.Command, a.Dump, a.Load)
		if said := strings.TrimSpace(cmp.Or(a.DumpTail, a.LoadTail)); said != "" {
			details[i] += ", saying " + said
		}
	}
	return run, errors.New("sqlite3 .recover made no database that holds a table: " + strings.Join(details, "; "))
}

// zeroHeader clears the header on the first page of the copy at path, so .recover reads its pages past a header that sqlite3 can't parse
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

// lostAndFound rebuilds the rows of a snapshot whose table layout can't be read from its raw pages, with the .recover command of the
// sqlite3 shell, into a new database in work. .recover keeps each row it can tie to a table it read in that table, and puts every other
// row into a lost_and_found table as rootpgno, pgno, nfield, id and the cells c0 to cN, which mapLostAndFound places. It returns the new
// database, what the shell did, and the notes for the report, which mapLostAndFound fills. A missing or unsafe shell refuses with a
// *shellRefusal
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

// messageRoles are the roles of a stored message
var messageRoles = []string{"user", "assistant", "tool", "system"}

// sourceShape is the shape of a session source: a lower case word of up to 32 letters, digits, dashes and underscores
var sourceShape = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// tokenShape is the shape of a value that the store writes as a machine word: lower case, without spaces
var tokenShape = regexp.MustCompile(`^[a-z][a-z0-9_.:-]*$`)

// hashShape is the shape of the hash that keys a stored prompt
var hashShape = regexp.MustCompile(`^[0-9a-f]{64}$`)

// identityColumns are the columns that say whose row a rebuilt row of the three transcript tables is. They never take a substitute, so a
// row is never made up for a session, a role or a model the damage lost. In every other table the primary key plays that part
var identityColumns = map[string][]string{
	"sessions":            {"id", "source"},
	"messages":            {"session_id", "role"},
	"session_model_usage": {"session_id", "model"},
}

// sentinels are the cells of the three transcript tables that must look like what their column holds, so a wrong layout is turned down
// instead of shifting every cell: what tells a session, a message and a usage row apart from the rows of another layout
var sentinels = map[string]map[string]func(any) bool{
	"sessions":            {"id": knownID, "source": looksLikeSource, "started_at": plausibleTime},
	"messages":            {"session_id": nonEmptyText, "role": isRole, "timestamp": plausibleTime},
	"session_model_usage": {"session_id": nonEmptyText, "model": nonEmptyText},
}

// textShapes are the shapes that text cells of the transcript tables always have as the store writes them, so text of another shape
// rules the column out for its position. A text that fits proves nothing. Only rules every writer keeps are here, and an empty text fits
// wherever a writer may leave one
var textShapes = map[string]map[string]func(string) bool{
	"sessions": {
		"profile":            blankOr(profile.Shaped),
		"title_source":       blankOr(oneOf(sessions.TitleDerived, sessions.TitleLLM, sessions.TitleUser)),
		"handoff_state":      blankOr(oneOf("pending", "running", "completed", "failed")),
		"parent_session_id":  sessions.KnownID,
		"system_prompt_hash": blankOr(hashShape.MatchString),
		"tools_hash":         blankOr(hashShape.MatchString),
		"model_config":       blankOr(isJSON),
		"origin_json":        blankOr(isJSON),
		"cwd":                blankOr(isPath),
		"git_repo_root":      blankOr(isPath),
		"billing_base_url":   blankOr(isURL),
		"billing_mode":       blankOr(tokenShape.MatchString),
		"cost_status":        blankOr(tokenShape.MatchString),
		"cost_source":        blankOr(tokenShape.MatchString),
		"handoff_platform":   blankOr(tokenShape.MatchString),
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
		"billing_mode":     blankOr(tokenShape.MatchString),
		"cost_status":      blankOr(tokenShape.MatchString),
		"cost_source":      blankOr(tokenShape.MatchString),
	},
}

// freshValues make the value a column takes in place of an empty cell when the same value in every such row would join rows the store
// keeps apart: a message without its uid gets a new uid, as the store gives one to a message stored without it
var freshValues = map[string]map[string]func() any{
	"messages": {"message_uid": func() any { return strs.Random(16) }},
}

// knownID reports whether the cell holds a session id of a shape that a store mints
func knownID(v any) bool {
	text, ok := v.(string)
	return ok && sessions.KnownID(text)
}

// looksLikeSource reports whether the cell holds a session source
func looksLikeSource(v any) bool {
	text, ok := v.(string)
	return ok && sourceShape.MatchString(text)
}

// plausibleTime reports whether the cell holds a time from plausibleFloor to plausibleCeiling
func plausibleTime(v any) bool {
	switch n := v.(type) {
	case int64:
		return float64(n) >= plausibleFloor && float64(n) <= plausibleCeiling
	case float64:
		return n >= plausibleFloor && n <= plausibleCeiling
	}
	return false
}

// nonEmptyText reports whether the cell holds text that is not empty
func nonEmptyText(v any) bool {
	text, ok := v.(string)
	return ok && text != ""
}

// isRole reports whether the cell holds the role of a message
func isRole(v any) bool {
	text, ok := v.(string)
	return ok && slices.Contains(messageRoles, text)
}

// blankOr extends the rule to an empty text
func blankOr(rule func(string) bool) func(string) bool {
	return func(text string) bool { return text == "" || rule(text) }
}

// oneOf is the rule of a text from a closed set
func oneOf(set ...string) func(string) bool {
	return func(text string) bool { return slices.Contains(set, text) }
}

// isJSON reports whether the text starts as a JSON object or list
func isJSON(text string) bool {
	return strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[")
}

// isPath reports whether the text starts as a full path: from the root, from the home folder, from a drive letter or from a share
func isPath(text string) bool {
	return strings.HasPrefix(text, "/") || strings.HasPrefix(text, "~") || strings.HasPrefix(text, `\\`) || len(text) > 1 && text[1] == ':'
}

// isURL reports whether the text holds an address with a scheme
func isURL(text string) bool {
	return strings.Contains(text, "://")
}

// typeConflicts reports whether a rebuilt cell can't have come from a column of the declared type. It is stricter than SQLite on purpose:
// the store never writes text into a number column, so text where a counter is declared means the layout is wrong. An integer column
// gives a whole number, a text column text, and a real column a number, which SQLite writes as a whole number when it has no fraction.
// Every other column takes any value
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

// parseDefault returns the value of a column default as table_info gives it: a quoted text, a whole number, a number, or the text as it
// is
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

// cellKey returns one map key for a cell value, which tells the types apart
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

// placement is how the rebuilt rows of one table go into the new database: the columns of the new table in order with their declared
// types, the substitute for each column that refuses NULL, the columns that never take a substitute because they say whose row it is, the
// columns that a row of the table always has a value in, the row id column, and the copy rule of the table. A runtime table is one the
// rescue leaves out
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

// readPlacement reads the placement of the table from the new database, nil when the new database lacks the table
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
	// A primary key of one INTEGER column is the row id, which a record holds as NULL and the lost_and_found row gives in its id
	if len(keys) == 1 && strings.EqualFold(keys[0].declared, "INTEGER") {
		p.alias, keys = keys[0].name, nil
	}
	// A key without a default says whose row it is in a table beside the transcripts, and SQLite never stores NULL in a key or in a column
	// that refuses it, so a record of the table has a value in each of them
	var owned []string
	for _, c := range keys {
		p.required = append(p.required, c.name)
		if !c.fallback.Valid {
			owned = append(owned, c.name)
		}
	}
	p.fixed = identityColumns[table]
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

// column returns the new table's spelling of the column, matched without regard to case, and empty when the new table lacks it
func (p *placement) column(name string) string {
	return p.spelled[strings.ToLower(name)]
}

// substituted reports whether the column takes a substitute for an empty cell
func (p *placement) substituted(column string) bool {
	_, ok := p.subs[column]
	return ok
}

// substitute returns the value the column takes for an empty cell
func (p *placement) substitute(column string) any {
	if fresh := freshValues[p.table][strings.ToLower(column)]; fresh != nil {
		return fresh()
	}
	return p.subs[column]
}

// shapedLayout is one column order that a store of a table can hold
type shapedLayout struct {
	table  string
	layout []string
}

// layoutEvidence is what the layout inference of one table needs from its rebuilt rows, gathered in one pass: the widths of the rows, up
// to sampleCap different values of each position, and for sessions which positions of each row hold a value, for the rule that a handoff
// error never stands without a handoff state. Holding every row until the rows go in would hold the whole damaged store in memory
type layoutEvidence struct {
	widths map[int]bool
	values []map[string]any
	held   map[int][][]bool
}

// add takes the cells of one row into the evidence of the table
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

// lostRecord is one row of a lost_and_found table: the table and its columns, the whole row, its field count and whether that could be
// read, its row id, and its cells
type lostRecord struct {
	table   string
	columns []string
	values  []any
	nfield  int
	counted bool
	id      any
	cells   []any
}

// fieldCount reads the field count of a lost_and_found row, which is 0 when empty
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

// lostPlacement is what mapLostAndFound placed: the rows by table, the sessions it placed without a profile, and the epochs it retired
// and settled with the numbers it carried
type lostPlacement struct {
	Placed     map[string]int64
	Unprofiled []string
	Ledger     carriedLedger
}

// mapper places the records of the lost_and_found tables into the new database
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
	// The tables whose highest number SQLite keeps in sqlite_sequence, by name in lower case
	autoNumbered map[string]bool
	// What the placing did, for the report. sequences holds the highest number of each canonical table that the rows of sqlite_sequence
	// among the records give, and sequenceRows counts those rows
	mapped, excluded                    map[string]int64
	sequences                           map[string]int64
	guessedWidths                       map[string][]int
	byLayout, guessed, unmapped, missed int64
	conflicts, refused, derived         int64
	sequenceRows                        int64
	unprofiled                          []string
}

// newMapper reads the placement of every table that the schema history knows and the new database has, every column order that a row
// of at most widest cells of each table can have, and the tables that the new database numbers with AUTOINCREMENT
func newMapper(ctx context.Context, out *sql.DB, widest int, keep *keeper) (*mapper, error) {
	m := &mapper{ctx: ctx, out: out, keep: keep, at: time.Now().Unix(), places: map[string]*placement{}, shaped: map[int][]shapedLayout{},
		layouts: map[string]map[int][]string{}, mapped: map[string]int64{"sessions": 0, "messages": 0, "session_model_usage": 0},
		excluded: map[string]int64{}, guessedWidths: map[string][]int{}, autoNumbered: map[string]bool{}, sequences: map[string]int64{}}
	rules := copyRules(m.at)
	for _, table := range slices.Sorted(maps.Keys(schemaHistory)) {
		p, err := readPlacement(ctx, out, table)
		if err != nil {
			return nil, err
		}
		if p == nil {
			continue
		}
		p.rule = rules[table]
		m.places[table] = p
		if _, kind := identityColumns[table]; kind {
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

// sequenceOf reads a record of sqlite_sequence, the table in which SQLite keeps the highest number each AUTOINCREMENT table handed out:
// two cells, the name of such a table of the store and a whole number. A rebuild finds these rows among the lost_and_found records once
// the schema that names their table can't be read, and they belong to no table of the store, whose two-column tables never hold the name
// of one of its tables. It returns the table in lower case and the number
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

// fits reports whether a rebuilt cell can have come from the column of the table: an empty cell fits any column, a sentinel must hold,
// a column the new table lacks takes anything, and otherwise the type must not conflict and text must keep its shape
func (m *mapper) fits(table, column string, value any) bool {
	if value == nil {
		return true
	}
	lower := strings.ToLower(column)
	if rule := sentinels[table][lower]; rule != nil && !rule(value) {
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
	rule := textShapes[table][lower]
	return rule == nil || rule(text)
}

// recordFits reports whether the cells can be a row of the table written in the layout: each cell fits its column, the row id column is
// empty as a record holds it, and every column that a row of the table always has a value in has one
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

// kindOf returns the table a record belongs to, or empty with the tables it fits when it fits none or more than one. A message has an
// empty row id cell, then its session and a role; a usage row has a session id, then a model, and the width of the usage table; a session
// has a session id, a source where a sessions layout keeps it, and at least the width of the first sessions layout. These are found by
// their cells at any width, so a row whose width matches no layout still goes in by position. Any other record belongs to the one table
// whose layout of its width it fits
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

// inferLayouts finds, for each width of the rebuilt rows of the table, which column each position holds. A rebuilt row carries no column
// names, but every order a store of the table can hold is a chain over its schema history, so the inference walks that chain and drops
// every order whose names the cells contradict: a sentinel that does not look like its column, a cell whose type or shape its column never
// holds, or a handoff error without a handoff state. One store wrote every row of the table, so the orders that stay must fit every row
// at once. A position gets the name all orders that stay agree on, and none where they disagree, because its cells fit each of those
// columns and the cell is left to the column default. A width that no order fits gets no layout, and its rows go in by position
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

// eachRecord calls fn with every record of the lost_and_found tables, table by table in the order each holds them
func eachRecord(ctx context.Context, lf *sql.DB, tables []string, fn func(r lostRecord) error) error {
	for _, table := range tables {
		if err := tableRecords(ctx, lf, table, fn); err != nil {
			return err
		}
	}
	return nil
}

// tableRecords calls fn with every record of one lost_and_found table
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

// schemaKinds are the kinds of object that a row of sqlite_master names first
var schemaKinds = []string{"table", "index", "view", "trigger"}

// derived reports whether a record belongs to an index, to a search index or to the schema, whose entries the new database makes again
// from its rows and its own layout: an index entry has no row id, a row of a search index is a block of bytes under its row id, and a row
// of sqlite_master, which a rebuild finds among the lost_and_found records once the first page is damaged, names the kind of an object,
// its name and its table before its root page and its SQL. No table of the store starts with a text of those kinds and two names in five
// cells, since its five-column tables start with their row id, which a record holds as NULL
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

// unplacedWhy says why a record went to no table
func unplacedWhy(r lostRecord, fits []string) string {
	switch {
	case !r.counted:
		return "the field count of the record can't be read"
	case len(fits) > 1:
		return "the record fits the tables " + strings.Join(fits, ", ") + ", so where it belongs can't be told"
	}
	return "the record fits no table of the store"
}

// place puts one record of the table into the new database in the transaction. A row whose width has a layout goes in by the name of each
// column, skipping the positions the layout leaves unnamed and the columns the new table lacks; every other row goes in by position as a
// guess, which the rescue counts so its verdict can say so. An empty cell of a column that refuses NULL takes the substitute, and so does
// every such column that the row gives no cell, except the columns that say whose row it is. The row id column takes the id of the
// record. The test and the values of the copy rule of the table apply as they do to a copied row, and a placed row never replaces a row
// the new database holds, since a row the shell tied to its table is surer than one placed from its cells. A row the rescue leaves out by
// policy, or that the new database makes again, is counted and dropped, and a row the new database refuses or already has is kept beside it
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
	// The store declares columns that refuse NULL past the cells of a short row, such as the uid of a message, so a column the row did not
	// reach takes its substitute too and the row still goes in, for the checks of the rescue to judge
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
		return keep("no cell of the record could be given a column of " + table)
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
			return keep(cmp.Or(p.rule.Reason, "the new database refused the row"))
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
		return keep("the new database refused the row: " + err.Error())
	case err != nil:
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		m.conflicts++
		return keep("the new database has a row of " + table + " with the same key")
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

// run reads the records twice. The first pass takes the numbers of the rows of sqlite_sequence, sorts every other record to its table,
// keeps the records that fit no table, and gathers the evidence of each table, from which the layouts are inferred once for each table,
// since one store wrote all its rows. The second pass places the rows, each chunk of records in a transaction of its own
func (m *mapper) run(lf *sql.DB, tables []string, chunk int, progress sessions.Progress) error {
	evidence := map[string]*layoutEvidence{}
	err := eachRecord(m.ctx, lf, tables, func(r lostRecord) error {
		if derived(r) {
			m.derived++
			return nil
		}
		// The change feed starts over in the new database, so only the numbers of the tables a rescue copies are carried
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
			progress(fmt.Sprintf("  %s placed from the raw pages so far", strs.Count(int(m.total()), "row")), sessions.ToneSaid)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return commit()
}

// total returns how many rows the mapper placed
func (m *mapper) total() int64 {
	var n int64
	for _, count := range m.mapped {
		n += count
	}
	return n
}

// report writes what the mapper did into the notes of the rebuild, under the names the upstream report gives them. unmapped_rows counts the
// records that fit no table and the rows the new database refused, unrecognized_layout_rows the rows that went in by position,
// derived_rows the entries of indexes, search indexes and the schema, which the new database makes again, and sequence_rows the rows of
// sqlite_sequence, whose numbers the new database keeps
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

// mapLostAndFound places the records of the lost_and_found tables in the database at lost, which a rebuild from the raw pages made, into
// the new database at out, after the copy of the tables that the shell could name. Only the lost_and_found tables whose first columns are
// rootpgno, pgno and nfield are read. Every record goes to the one table it fits, by the layout inferred for its width or by position, in
// chunks of chunk records, and a record that fits no table, a row the new database refuses and a row whose key the new database already
// has are kept beside the new database by keep. An epoch that the placed rows bring is retired at the time of the rescue, and an epoch
// that owns a started input or a live execution among them is settled, the way copyCanonical settles the copied ones. The numbers that
// the rows of sqlite_sequence among the records give are kept as the floors of the new database, the way carrySequences keeps those of a
// readable file, so no number the damaged database handed out is handed out again. The counts go into notes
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

// standInQuery finds the profile that the kept rows give a session: a session that continues or descends from it, its local receipt,
// its chat topic or a delegation it sent, else the second argument. It is the rule finalize gives its stand-ins
const standInQuery = `SELECT COALESCE(
	(SELECT s.profile FROM sessions AS s WHERE (s.parent_session_id = ?1 OR s.conversation_id = ?1) AND s.profile <> ''
		ORDER BY s.started_at, s.id LIMIT 1),
	(SELECT r.profile FROM session_receipts AS r WHERE r.session_id = ?1 AND r.profile <> ''),
	(SELECT b.profile FROM telegram_topic_bindings AS b WHERE b.session_id = ?1 AND b.profile <> '' ORDER BY b.linked_at LIMIT 1),
	(SELECT d.profile FROM async_delegations AS d WHERE d.parent_session_id = ?1 AND d.profile <> '' ORDER BY d.dispatched_at LIMIT 1),
	?2)`

// standInUsage keeps the usage rows that a rebuild from the raw pages placed for a session it did not find. Each such session that no
// message names gets a stand-in the way finalize makes one for messages: the source recovered, a title of standInTitle that no session
// has, the profile that the kept rows give it, and the start of its earliest usage. A usage row is never deleted for the lack of its
// session, since the stand-in beats losing the only copy of it, and a session that messages name is left to finalize. Each session in
// unprofiled, which the rebuild placed without a readable profile, takes the profile a stand-in would take, and keeps its title there
// under the next free number when a session of that profile has it. It returns how many stand-ins it made and how many usage rows the new
// database holds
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
			// A title names one session of a profile, so a title that another session of the profile has takes the next free number there, as
			// a new title does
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
				return fmt.Errorf("the stand-in session for the usage of %s was not made", o.id)
			}
			made++
		}
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_model_usage`).Scan(&usage)
	})
	return made, usage, err
}

// keeper keeps the rows that a rescue read and could not place in the new database, or that finalize took out of it because the row they
// belong to was lost, in a database of their own beside it, so a rescue drops no row it could read. Each kept table holds the rows of one
// table of the damaged database, of the new database or of one lost_and_found table of a rebuild, as they were read, after three columns:
// why the row was not placed, the table it was meant for, and its row id. Rows of one table read with other columns, such as those of the
// damaged table and those of the new table, go to a kept table of their own, named after the table with a number. The file is made at the
// first kept row, under a name of its own in the folder of the new database
type keeper struct {
	dir, base string
	file      string
	db        *sql.DB
	tx        *sql.Tx
	// The insert into the kept table of each table and column list, and the names of the kept tables in lower case
	inserts map[string]string
	named   map[string]bool
	counts  map[string]int64
}

// newKeeper returns a keeper for the new database named base in the folder dir
func newKeeper(dir, base string) *keeper {
	return &keeper{dir: dir, base: base, inserts: map[string]string{}, named: map[string]bool{}, counts: map[string]int64{}}
}

// keptColumns are the columns that a kept row has before its own
var keptColumns = []string{"unplaced_reason", "unplaced_table", "unplaced_rowid"}

// keep writes one row of the table into its kept table, with the columns it was read with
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

// keepSkipped keeps every row of the skipped row id ranges of the copies that can be read from the database at source now: the rows the
// new database refused, and the rows of a range that a salvage left when it reached its query limit. A range that can't be read keeps
// what was read before the damage, and a range whose rows were never readable keeps nothing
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

// keepRange keeps the rows of one skipped range that can be read, until the read fails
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
	return ctx.Err()
}

// total returns how many rows the keeper kept
func (k *keeper) total() int64 {
	var n int64
	for _, count := range k.counts {
		n += count
	}
	return n
}

// publish finishes the kept rows and puts their file beside the new database at final, as final.unplaced.db, and returns where the file
// is, or empty when no row was kept. It never replaces a file: when that name or a journal file of it is there, the file keeps the name
// it was made under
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
		// A file system without hard links takes a rename, after the check above
		if err := os.Rename(k.file, target); err != nil {
			return k.file, nil
		}
	}
	k.file = target
	return target, nil
}

// discard drops the kept rows and their file, for a rescue that failed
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
