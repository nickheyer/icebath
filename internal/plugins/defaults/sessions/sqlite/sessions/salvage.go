package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// canonical lists the tables that recovery copies, parents first: the transcripts and what each session keeps beside them, then the
// display, authority, worker, coordination and gateway tables, whose rows are durable facts (an unknown turn that blocks its session, a
// deleted id that is never used again, the receipt that answers a sent request again), then the store's own keys. A copied epoch is
// retired, so no process writes under it in the new database. The change feed is left out (runtimeTables in recover.go)
var canonical = []string{"system_prompts", "sessions", "messages", "session_model_usage", "session_notes", "session_delegations",
	"message_reactions", "conversation_generations",
	"runtime_epochs", "admissions", "retired_sessions", "retired_admissions", "retired_workers", "session_receipts", "session_receipt_segments",
	"history_controls", "api_bindings", "api_conversations", "mutation_receipts", "retired_media",
	"worker_executions", "worker_receipts",
	"compression_locks", "session_turn_leases", "async_delegations", "resumable_subagents",
	"gateway_routing", "gateway_hygiene_state", "delivery_obligations", "telegram_topic_modes", "telegram_topic_bindings",
	"state_meta"}

// salvageQueries caps the range queries that a partial salvage makes on one table.
const salvageQueries = 10000

// copyRule changes how a rescue copies the rows of one table. Keep is a SQL test on the source row, true for a row to copy. A row that
// Keep leaves out is counted as excluded when the new database makes its value again, and as refused with Reason when Lost is set,
// because the new database can't hold it. Values gives the SQL expression over the source row that a column takes in place of its stored
// value. Needs lists the columns without which the table can't be copied at all
type copyRule struct {
	Keep   string
	Lost   bool
	Reason string
	Values map[string]string
	Needs  []string
	// Replace copies a row over a row of the same key that the new database already holds, where every other table keeps the row there
	Replace bool
	// Made lists, for the report, the rows that the new database makes itself and that Keep leaves out
	Made []string
}

// copyRules returns the rule of each table that is not copied as it is. at is the time of the rescue in whole seconds, which every epoch
// the damaged database had not retired takes as its retirement. A whole number reads back as exactly the same value, so the rescue finds
// the epochs it retired by that time
func copyRules(at int64) map[string]copyRule {
	return map[string]copyRule{
		// The search indexes keep their progress markers and the file keeps its generation (remadeKeys in finalize.go), and the session
		// list keeps its counter, all of which the new database makes again. A row without a key is copied, because no rule names it
		"state_meta": {Keep: `COALESCE(NOT (` + remadeKeys + ` OR key = '` + listRevisionKey + `'), 1)`, Replace: true,
			Needs: []string{"key", "value"}, Made: []string{"fts_*", "db_file_generation", listRevisionKey}},
		// The new database indexes the session that each routing entry names, and SQLite refuses an entry that is not JSON there
		"gateway_routing": {Keep: `COALESCE(json_valid(entry_json, 6), 0)`, Lost: true,
			Reason: "the routing entry is not JSON, which the new database refuses"},
		// No process writes under an epoch of the damaged database again
		"runtime_epochs": {Values: map[string]string{"retired_at": `COALESCE("retired_at", ` + strconv.FormatInt(at, 10) + `)`}},
	}
}

// refusedCodes are the SQLite result codes for an insert that fails for its own row alone, while the new database stays writable: an
// error a function raised over the value (SQLITE_ERROR, such as text that an indexed JSON function can't read), a value too big
// (SQLITE_TOOBIG), a constraint (SQLITE_CONSTRAINT) and a value of the wrong type for its column (SQLITE_MISMATCH, such as text for a
// row id). Every other failure stops the rescue
var refusedCodes = []int{1, 18, 19, 20}

// refusedRow reports whether the new database refused one row for the row itself
func refusedRow(err error) bool {
	c, ok := code(err)
	return ok && slices.Contains(refusedCodes, c&0xff)
}

// skipped records a range of row ids that a partial salvage could not read, and the error that stopped it.
type skipped struct {
	Low   int64  `json:"low"`
	High  int64  `json:"high"`
	Error string `json:"error"`
}

// appendSkipped records the range of row ids as skipped for the reason. A range right after or right before the last range, with the
// same reason, joins it, so the report lists one entry for a run of rows and not one for each row, in either order of the salvage
func appendSkipped(ranges []skipped, low, high int64, reason string) []skipped {
	if n := len(ranges); n > 0 && ranges[n-1].Error == reason {
		last := &ranges[n-1]
		switch {
		case last.High != math.MaxInt64 && last.High+1 == low:
			last.High = high
			return ranges
		case high != math.MaxInt64 && high+1 == last.Low:
			last.Low = low
			return ranges
		}
	}
	return append(ranges, skipped{Low: low, High: high, Error: reason})
}

// skippedSpan returns how many row ids the ranges cover together, held at the largest count when the sum is larger
func skippedSpan(ranges []skipped) uint64 {
	var total uint64
	for _, r := range ranges {
		width := uint64(r.High) - uint64(r.Low)
		if width == math.MaxUint64 || total > math.MaxUint64-width-1 {
			return math.MaxUint64
		}
		total += width + 1
	}
	return total
}

// rowidMiddle returns the row id halfway from low to high, rounded down, with no overflow over the whole row id range
func rowidMiddle(low, high int64) int64 {
	return low + int64((uint64(high)-uint64(low))/2)
}

// salvageEdge is one search from the readable edge of a table out to its damaged edge: the edge, how many reads it took, whether a clean
// read proved that no row lies past Bound, and the bound it found, the end of the row id range when no read proved one
type salvageEdge struct {
	Edge   string `json:"edge"`
	Probes int    `json:"probes"`
	Capped bool   `json:"capped"`
	Bound  int64  `json:"bound"`
}

// salvageBounds is where a salvage finds the row ids of a table. Empty is a table that reads as having no rows, and Unavailable one where
// no edge could be read at all. Aggregate names the edges that MIN and MAX of the row id gave when an ordered read of the edge failed,
// and Fallback the edges that took the end of the row id range, each narrowed by its search in Probes
type salvageBounds struct {
	Low         int64         `json:"low"`
	High        int64         `json:"high"`
	Empty       bool          `json:"empty,omitempty"`
	Unavailable bool          `json:"unavailable,omitempty"`
	Errors      []string      `json:"errors"`
	Aggregate   []string      `json:"aggregate_edges,omitempty"`
	Fallback    []string      `json:"fallback_edges"`
	Probes      []salvageEdge `json:"edge_probes,omitempty"`
}

// rowidBounds finds the lowest and the highest readable row id of the table without reading the whole table. An ordered read of one row
// walks the table from its edge and fails on a damaged edge page, so an edge it can't read comes next from MIN and MAX of the row id,
// which SQLite may answer from an index. An edge still unknown takes the end of the row id range, and a search outward from the readable
// edge narrows it, so the salvage never spends its range queries on a range where no row can be
func rowidBounds(ctx context.Context, in *sql.DB, table string) salvageBounds {
	b := salvageBounds{Errors: []string{}, Fallback: []string{}}
	var edges [2]*int64
	names := [2]string{"low", "high"}
	for i, direction := range []string{"ASC", "DESC"} {
		var id int64
		err := in.QueryRowContext(ctx, `SELECT rowid FROM `+sqlitex.Quote(table)+` ORDER BY rowid `+direction+` LIMIT 1`).Scan(&id)
		switch {
		case err == nil:
			edges[i] = &id
		case !errors.Is(err, sql.ErrNoRows):
			b.Errors = append(b.Errors, names[i]+" rowid: "+err.Error())
		}
	}
	if edges[0] == nil && edges[1] == nil && len(b.Errors) == 0 {
		b.Empty = true
		return b
	}
	if edges[0] == nil || edges[1] == nil {
		var low, high sql.NullInt64
		if err := in.QueryRowContext(ctx, `SELECT MIN(rowid), MAX(rowid) FROM `+sqlitex.Quote(table)).Scan(&low, &high); err != nil {
			b.Errors = append(b.Errors, "aggregate rowid bounds: "+err.Error())
		} else {
			for i, value := range []sql.NullInt64{low, high} {
				if edges[i] == nil && value.Valid {
					id := value.Int64
					edges[i] = &id
					b.Aggregate = append(b.Aggregate, names[i])
				}
			}
		}
	}
	if edges[0] == nil && edges[1] == nil {
		b.Unavailable = true
		return b
	}
	if edges[0] == nil {
		low := int64(math.MinInt64)
		edges[0] = &low
		b.Fallback = append(b.Fallback, "low")
	}
	if edges[1] == nil {
		high := int64(math.MaxInt64)
		edges[1] = &high
		b.Fallback = append(b.Fallback, "high")
	}
	b.Low, b.High = *edges[0], *edges[1]
	if slices.Contains(b.Fallback, "high") {
		probe := gallopEdge(ctx, in, table, true, b.Low)
		b.Probes = append(b.Probes, probe)
		if probe.Capped {
			b.High = probe.Bound
		}
	}
	if slices.Contains(b.Fallback, "low") {
		probe := gallopEdge(ctx, in, table, false, b.High)
		b.Probes = append(b.Probes, probe)
		if probe.Capped {
			b.Low = probe.Bound
		}
	}
	return b
}

// gallopEdge searches outward from the readable anchor for a bound past which the table has no row: toward higher row ids when high is
// set, else toward lower ones. Each read asks for the first row past an offset that doubles every time. A clean answer of no row there
// caps the bound, a row found moves the search on from that row, and a read that fails only widens the offset, so the search takes about
// 64 reads at most. A search that reaches the end of the row id range keeps that end as its bound
func gallopEdge(ctx context.Context, in *sql.DB, table string, high bool, anchor int64) salvageEdge {
	query := `SELECT rowid FROM ` + sqlitex.Quote(table) + ` WHERE rowid > ? ORDER BY rowid ASC LIMIT 1`
	probe := salvageEdge{Edge: "high", Bound: math.MaxInt64}
	if !high {
		query = `SELECT rowid FROM ` + sqlitex.Quote(table) + ` WHERE rowid < ? ORDER BY rowid DESC LIMIT 1`
		probe = salvageEdge{Edge: "low", Bound: math.MinInt64}
	}
	position, span := anchor, uint64(1)
	for ctx.Err() == nil {
		if span > math.MaxInt64 || high && position >= math.MaxInt64-int64(span) || !high && position <= math.MinInt64+int64(span) {
			return probe
		}
		candidate := position + int64(span)
		if !high {
			candidate = position - int64(span)
		}
		probe.Probes++
		var found int64
		err := in.QueryRowContext(ctx, query, candidate).Scan(&found)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			probe.Bound, probe.Capped = candidate, true
			return probe
		case err == nil:
			position = found
		}
		span *= 2
	}
	return probe
}

// copiedRow is one source row read for a copy: its row id, its values in the order of the copied columns, and whether the table's rule
// keeps it
type copiedRow struct {
	id     int64
	values []any
	keep   bool
}

// tableCopy copies the rows of one table from the source into the new database, one transaction for each chunk, and records what it did
// in the table's report
type tableCopy struct {
	ctx      context.Context
	in, out  *sql.DB
	table    string
	chunk    int
	rule     copyRule
	report   *copyReport
	progress sessions.Progress
	told     time.Time
	// The statements over the source: a range of row ids in order, one row by its row id. Each reads the row id, then the columns, then
	// the rule's test
	ranged, exact string
	// The statement that writes one row into the new database
	insert  string
	columns int
	// fromHigh takes the upper half of a failed range first. A salvage whose low edge is damaged starts at the end of the row id range,
	// where every read lands on the damaged edge, so the rows next to the readable high edge are copied before the query limit runs out
	fromHigh bool
}

// newTableCopy prepares the copy of the shared columns of the table under its rule
func newTableCopy(ctx context.Context, in, out *sql.DB, table string, columns []string, chunk int, rule copyRule, report *copyReport,
	progress sessions.Progress) *tableCopy {
	read := make([]string, len(columns))
	written := make([]string, len(columns))
	for i, column := range columns {
		written[i] = sqlitex.Quote(column)
		read[i] = written[i]
		if expression, ok := rule.Values[column]; ok {
			read[i] = expression
		}
	}
	keep := "1"
	if rule.Keep != "" {
		keep = "(" + rule.Keep + ")"
	}
	from := ` FROM ` + sqlitex.Quote(table)
	conflict := "OR IGNORE"
	if rule.Replace {
		conflict = "OR REPLACE"
	}
	return &tableCopy{ctx: ctx, in: in, out: out, table: table, chunk: chunk, rule: rule, report: report, progress: progress, told: time.Now(),
		ranged:  `SELECT rowid, ` + strings.Join(read, ", ") + `, ` + keep + from + ` WHERE rowid BETWEEN ? AND ? ORDER BY rowid`,
		exact:   `SELECT rowid, ` + strings.Join(read, ", ") + `, ` + keep + from + ` WHERE rowid = ?`,
		insert:  `INSERT ` + conflict + ` INTO ` + sqlitex.Quote(table) + ` (` + strings.Join(written, ", ") + `) VALUES (` + marks(len(columns)) + `)`,
		columns: len(columns)}
}

// scanRow reads the current source row
func (c *tableCopy) scanRow(scan func(dest ...any) error) (copiedRow, error) {
	row := copiedRow{values: make([]any, c.columns)}
	var keep sql.NullBool
	targets := make([]any, 0, c.columns+2)
	targets = append(targets, &row.id)
	for i := range row.values {
		targets = append(targets, &row.values[i])
	}
	targets = append(targets, &keep)
	if err := scan(targets...); err != nil {
		return copiedRow{}, err
	}
	row.keep = keep.Valid && keep.Bool
	return row, nil
}

// stream copies the rows with row ids from low to high in order, chunk by chunk, each chunk in its own transaction. It returns the row id
// of the last row it read and wrote, nil when it read none, and the read error that stopped it, nil when it read every row. The rows read
// before a read error are written, because a failed step never takes back a row that SQLite already gave. The last error is a failure of
// the new database or of the context, which stops the rescue
func (c *tableCopy) stream(low, high int64) (*int64, error, error) {
	rows, err := c.in.QueryContext(c.ctx, c.ranged, low, high)
	if err != nil {
		if c.ctx.Err() != nil {
			return nil, nil, c.ctx.Err()
		}
		return nil, err, nil
	}
	defer rows.Close()
	var last *int64
	batch := make([]copiedRow, 0, c.chunk)
	for {
		batch = batch[:0]
		var readErr error
		for len(batch) < c.chunk && rows.Next() {
			row, err := c.scanRow(rows.Scan)
			if err != nil {
				readErr = err
				break
			}
			batch = append(batch, row)
		}
		ended := len(batch) < c.chunk
		if readErr == nil && ended {
			readErr = rows.Err()
		}
		if err := c.commit(batch); err != nil {
			return last, nil, err
		}
		if len(batch) > 0 {
			id := batch[len(batch)-1].id
			last = &id
		}
		if c.ctx.Err() != nil {
			return last, nil, c.ctx.Err()
		}
		if readErr != nil || ended {
			return last, readErr, nil
		}
	}
}

// commit writes the rows in one transaction. A row the rule leaves out is counted, a row the new database refuses for itself is recorded
// as a skipped row, and any other failure of the new database is returned
func (c *tableCopy) commit(batch []copiedRow) error {
	if len(batch) == 0 {
		return nil
	}
	tx, err := c.out.BeginTx(c.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	statement, err := tx.PrepareContext(c.ctx, c.insert)
	if err != nil {
		return err
	}
	defer statement.Close()
	var copied, excluded, refused int64
	var skips []skipped
	for _, row := range batch {
		if !row.keep {
			if c.rule.Lost {
				refused++
				skips = appendSkipped(skips, row.id, row.id, c.rule.Reason)
			} else {
				excluded++
			}
			continue
		}
		result, err := statement.ExecContext(c.ctx, row.values...)
		switch {
		case err != nil && refusedRow(err):
			refused++
			skips = appendSkipped(skips, row.id, row.id, "the new database refused the row: "+err.Error())
		case err != nil:
			return err
		default:
			if n, _ := result.RowsAffected(); n > 0 {
				copied++
			} else {
				refused++
				skips = appendSkipped(skips, row.id, row.id, "the new database refused the row, because it breaks a rule of its table")
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	c.report.CopiedRows += copied
	c.report.Excluded += excluded
	c.report.Rejected += refused
	for _, s := range skips {
		c.report.Skipped = appendSkipped(c.report.Skipped, s.Low, s.High, s.Error)
	}
	if time.Since(c.told) >= time.Second {
		c.told = time.Now()
		c.progress(fmt.Sprintf("  %s: %s rows so far", c.table, strs.Number(float64(c.report.CopiedRows))), sessions.ToneSaid)
	}
	return nil
}

// copyExact reads the one row with the row id and writes it. A scan of a range of one row has to step past that row to end, and that
// step fails when the next cell is damaged, so a read by the exact row id finds a row that such a scan loses. It reports false when the
// read fails, true when it wrote the row or found no row there. The error is a failure of the new database or of the context
func (c *tableCopy) copyExact(id int64) (bool, error) {
	c.report.RangeQueries++
	row, err := c.scanRow(c.in.QueryRowContext(c.ctx, c.exact, id).Scan)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return true, nil
	case err != nil && c.ctx.Err() != nil:
		return false, c.ctx.Err()
	case err != nil:
		return false, nil
	}
	before := c.report.CopiedRows
	if err := c.commit([]copiedRow{row}); err != nil {
		return false, err
	}
	if c.report.CopiedRows > before {
		c.report.ExactRecovered++
	}
	return true, nil
}

// copyRange copies the rows with row ids from low to high. On a read error it goes on after the last row it wrote, halves what is left
// until one row id is left, and reads that one by its exact row id. After salvageQueries range queries it records what is left as
// skipped. The error is a failure of the new database or of the context
func (c *tableCopy) copyRange(low, high int64) error {
	if low > high {
		return nil
	}
	if c.report.RangeQueries >= salvageQueries {
		c.report.QueryLimit = true
		c.report.Skipped = appendSkipped(c.report.Skipped, low, high, "the salvage reached its limit of "+strs.Number(salvageQueries)+" range queries")
		return nil
	}
	c.report.RangeQueries++
	last, readErr, err := c.stream(low, high)
	if err != nil || readErr == nil {
		return err
	}
	retry := low
	if last != nil {
		if *last >= high {
			return nil
		}
		retry = *last + 1
	}
	if retry == high {
		read, err := c.copyExact(retry)
		if err == nil && !read {
			c.report.Skipped = appendSkipped(c.report.Skipped, retry, high, readErr.Error())
		}
		return err
	}
	half := rowidMiddle(retry, high)
	if c.fromHigh {
		if err := c.copyRange(half+1, high); err != nil {
			return err
		}
		return c.copyRange(retry, half)
	}
	if err := c.copyRange(retry, half); err != nil {
		return err
	}
	return c.copyRange(half+1, high)
}

// copyReport is the copy result for one table: how it was copied, rows in the source, rows copied, rows the rescue left out because the
// new database makes them again, the columns copied, the status, any error, the skipped row id ranges, and how many rows the new database
// refused. A salvage also reports its range queries, the rows found by their exact row id, the row id bounds it found, how many row ids
// the skipped ranges cover and whether it stopped at its query limit.
type copyReport struct {
	Mode           string         `json:"mode"`
	SourceRows     int64          `json:"source_rows"`
	Uncounted      bool           `json:"source_rows_unknown,omitempty"`
	CopiedRows     int64          `json:"copied_rows"`
	Excluded       int64          `json:"excluded_rows"`
	Columns        []string       `json:"columns"`
	Status         string         `json:"status"`
	Error          string         `json:"error,omitempty"`
	Skipped        []skipped      `json:"skipped_rowid_ranges,omitempty"`
	Rejected       int64          `json:"destination_rejected_rows,omitempty"`
	RangeQueries   int            `json:"range_queries,omitempty"`
	ExactRecovered int64          `json:"exact_lookup_recovered,omitempty"`
	Bounds         *salvageBounds `json:"rowid_bounds,omitempty"`
	SkippedSpan    uint64         `json:"skipped_rowid_span,omitempty"`
	QueryLimit     bool           `json:"query_limit_reached,omitempty"`
	MadeKeys       []string       `json:"excluded_keys,omitempty"`
}

// Modes of a table copy: every row in one pass, row id ranges that go around what can't be read, or rows rebuilt from the raw pages of a
// table whose layout can't be read, which can't be counted against the damaged table
const (
	straightCopy     = "copy"
	rangeSalvage     = "rowid_range_salvage"
	lostAndFoundMode = "lost_and_found_salvage"
)

// carriedLedger is what a rescue keeps of the ledgers beside their rows: the epochs it retired, the epochs whose started inputs and live
// executions it settled the way a takeover settles them, and the highest number each numbered table had handed out, which the new
// database keeps so that no epoch, input, message or note number is handed out twice. Error says what of the damaged file could not be
// read for the numbers
type carriedLedger struct {
	Retired   []int64          `json:"retired_epochs"`
	Settled   []int64          `json:"settled_epochs"`
	Sequences map[string]int64 `json:"sequences"`
	Error     string           `json:"sequence_error,omitempty"`
}

// copyCanonical copies the rows in every canonical table from source into a new database at output with the current schema, and commits
// each chunk in its own transaction. A partial salvage copies around the row ranges that can't be read. A failure of the new database or
// of the context stops the copy with an error; what the source can't give is recorded in the table's report
func (s *store) copyCanonical(ctx context.Context, source, output string, chunk int, partial bool, progress sessions.Progress) (map[string]*copyReport,
	carriedLedger, error) {
	if err := secure(output, true); err != nil {
		return nil, carriedLedger{}, err
	}
	if err := registerFunctions(); err != nil {
		return nil, carriedLedger{}, err
	}
	target, err := sqlitex.URI(output, "_pragma=busy_timeout(5000)&_pragma=foreign_keys(0)")
	if err != nil {
		return nil, carriedLedger{}, err
	}
	out, err := sql.Open("sqlite", target)
	if err != nil {
		return nil, carriedLedger{}, err
	}
	defer out.Close()
	for _, ddl := range slices.Concat(tableFragments, keyIndexes(s.indexedKeys()...), searchFragments) {
		if _, err := out.ExecContext(ctx, ddl); err != nil {
			return nil, carriedLedger{}, err
		}
	}
	from, err := sqlitex.URI(source, "_pragma=busy_timeout(1000)&_pragma=writable_schema(1)")
	if err != nil {
		return nil, carriedLedger{}, err
	}
	in, err := sql.Open("sqlite", from)
	if err != nil {
		return nil, carriedLedger{}, err
	}
	defer in.Close()
	at := time.Now().Unix()
	rules := copyRules(at)
	// The session list counter only goes up, so a list that read the damaged database's counter reads the new database as changed. A
	// counter that can't be read counts as 0, and the new database's own count stands
	var listed int64
	in.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM state_meta WHERE key = ?`, listRevisionKey).Scan(&listed)
	reports := map[string]*copyReport{}
	for _, table := range canonical {
		report, err := copyTable(ctx, in, out, table, chunk, partial, rules[table], progress)
		if err != nil {
			return reports, carriedLedger{}, err
		}
		reports[table] = report
		toldCopy(table, report, progress)
	}
	if _, err := out.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = MAX(CAST(value AS INTEGER) + 1,
		CAST(excluded.value AS INTEGER))`, listRevisionKey, strconv.FormatInt(listed+1, 10)); err != nil {
		return reports, carriedLedger{}, err
	}
	state, err := retireRescued(ctx, out, at)
	if err != nil {
		return reports, carriedLedger{}, err
	}
	state.Sequences, state.Error, err = carrySequences(ctx, in, out)
	return reports, state, err
}

// toldCopy sends the line for a copied table to progress
func toldCopy(table string, report *copyReport, progress sessions.Progress) {
	switch {
	case report.Status == "missing":
		progress("  "+table+" is not in the damaged database.", sessions.ToneSaid)
	case report.Status == "failed":
		progress("  "+table+" could not be copied: "+strs.Sentence(report.Error), sessions.ToneWarn)
	case report.Uncounted:
		progress(fmt.Sprintf("  %s: %s rows, while the rows in the damaged table could not be counted", table, strs.Number(float64(report.CopiedRows))),
			sessions.ToneWarn)
	case report.Status == "partial":
		progress(fmt.Sprintf("  %s: %s of %s rows. %s", table, strs.Number(float64(report.CopiedRows)), strs.Number(float64(report.SourceRows)),
			strs.Full(report.Error)), sessions.ToneWarn)
	default:
		progress(fmt.Sprintf("  %s: %s of %s rows", table, strs.Number(float64(report.CopiedRows)), strs.Number(float64(report.SourceRows))),
			sessions.ToneSaid)
	}
}

// copyTable copies one table under its rule: in one pass, or with partial set by row id ranges around what can't be read. The status is
// missing for a table the source does not have, failed when nothing could be copied, partial when rows were lost, and complete when every
// row was copied or left out to be made again. The error is a failure of the new database or of the context
func copyTable(ctx context.Context, in, out *sql.DB, table string, chunk int, partial bool, rule copyRule,
	progress sessions.Progress) (*copyReport, error) {
	report := &copyReport{Mode: straightCopy, Columns: []string{}, MadeKeys: rule.Made}
	if partial {
		report.Mode = rangeSalvage
	}
	rows, err := in.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		report.Status, report.Error = "failed", "the columns of the damaged table could not be read: "+err.Error()
		return report, ctx.Err()
	}
	have, err := collect(rows)
	if err != nil {
		report.Status, report.Error = "failed", "the columns of the damaged table could not be read: "+err.Error()
		return report, ctx.Err()
	}
	if len(have) == 0 {
		report.Status = "missing"
		return report, nil
	}
	rows, err = out.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return report, err
	}
	want, err := collect(rows)
	if err != nil {
		return report, err
	}
	for _, column := range want {
		if slices.Contains(have, column) {
			report.Columns = append(report.Columns, column)
		}
	}
	for _, needed := range rule.Needs {
		switch {
		case !slices.Contains(have, needed):
			report.Status, report.Error = "failed", fmt.Sprintf("the damaged table lacks the column %s, and has %s", needed, strings.Join(have, ", "))
			return report, nil
		case !slices.Contains(want, needed):
			report.Status, report.Error = "failed", "the new table lacks the column "+needed
			return report, nil
		}
	}
	if len(report.Columns) == 0 {
		report.Status, report.Error = "failed", "the damaged table and the new table share no column"
		return report, nil
	}
	if err := in.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+sqlitex.Quote(table)).Scan(&report.SourceRows); err != nil {
		report.SourceRows, report.Uncounted = 0, true
	}
	c := newTableCopy(ctx, in, out, table, report.Columns, chunk, rule, report, progress)
	// Rows lost from a table that kept some are a partial copy, and a table that kept none failed
	lost := "failed"
	if !partial {
		_, readErr, err := c.stream(math.MinInt64, math.MaxInt64)
		if err != nil {
			return report, err
		}
		if report.CopiedRows > 0 {
			lost = "partial"
		}
		switch {
		case readErr != nil:
			report.Status, report.Error = lost, readErr.Error()
		case len(report.Skipped) > 0:
			report.Status, report.Error = lost, strs.Count(int(report.Rejected), "row")+" refused by the new database"
		case !report.Uncounted && report.CopiedRows+report.Excluded != report.SourceRows:
			report.Status = "partial"
			report.Error = fmt.Sprintf("copied %s of %s readable rows", strs.Number(float64(report.CopiedRows+report.Excluded)),
				strs.Number(float64(report.SourceRows)))
		default:
			report.Status = "complete"
		}
		return report, nil
	}
	bounds := rowidBounds(ctx, in, table)
	if err := ctx.Err(); err != nil {
		return report, err
	}
	report.Bounds = &bounds
	if bounds.Unavailable {
		report.Status, report.Error = "failed", "could not find a range of row ids to salvage: "+strings.Join(bounds.Errors, "; ")
		return report, nil
	}
	c.fromHigh = slices.Contains(bounds.Fallback, "low") && !slices.Contains(bounds.Fallback, "high")
	// A table that reads as empty has nothing to copy, and the count says whether rows were there all the same
	if !bounds.Empty {
		if err := c.copyRange(bounds.Low, bounds.High); err != nil {
			return report, err
		}
	}
	report.SkippedSpan = skippedSpan(report.Skipped)
	if report.CopiedRows > 0 {
		lost = "partial"
	}
	switch {
	case len(report.Skipped) > 0:
		report.Status, report.Error = lost, strs.Count(len(report.Skipped), "row id range")+" skipped"
	case !report.Uncounted && report.CopiedRows+report.Excluded != report.SourceRows:
		report.Status = "partial"
		report.Error = fmt.Sprintf("copied %s and left out %s of %s rows", strs.Number(float64(report.CopiedRows)), strs.Number(float64(report.Excluded)),
			strs.Number(float64(report.SourceRows)))
	default:
		report.Status = "complete"
	}
	return report, nil
}

// retireRescued settles the ledgers of the new database the way a takeover settles a process that ended: every epoch the damaged
// database had not retired is retired at the time of the rescue (copyRules), and every epoch that still owns a started input or a live
// execution is settled, so the input becomes unknown and the execution unknown or terminal. No process owns an epoch of the damaged
// database, so nothing it started can go on unseen, and a cut-off turn blocks its session until it is continued or discarded
func retireRescued(ctx context.Context, out *sql.DB, at int64) (carriedLedger, error) {
	state := carriedLedger{Retired: []int64{}, Settled: []int64{}}
	tx, err := out.BeginTx(ctx, nil)
	if err != nil {
		return state, err
	}
	defer tx.Rollback()
	epochs := func(query string, args ...any) ([]int64, error) {
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		found := []int64{}
		for rows.Next() {
			var epoch int64
			if err := rows.Scan(&epoch); err != nil {
				return nil, err
			}
			found = append(found, epoch)
		}
		return found, rows.Err()
	}
	if state.Retired, err = epochs(`SELECT epoch FROM runtime_epochs WHERE retired_at = ? ORDER BY epoch`, at); err != nil {
		return state, err
	}
	if state.Settled, err = epochs(`SELECT owner_epoch FROM admissions WHERE status = 'started' AND owner_epoch IS NOT NULL
		UNION SELECT owner_epoch FROM worker_executions WHERE status IN ('registered', 'running') ORDER BY 1`); err != nil {
		return state, err
	}
	for _, epoch := range state.Settled {
		if err := settleEpoch(ctx, tx, epoch); err != nil {
			return state, err
		}
	}
	return state, tx.Commit()
}

// carrySequences raises the number each numbered table of the new database hands out next to at least the number the damaged database
// had reached, which can be above every copied row when rows were deleted or lost. It returns the numbers it carried, and what of the
// damaged numbers could not be read, in which case the new database goes on from the highest copied row alone. The error is a failure of
// the new database
func carrySequences(ctx context.Context, in, out *sql.DB) (map[string]int64, string, error) {
	floors := map[string]int64{}
	problem := ""
	rows, err := in.QueryContext(ctx, `SELECT name, seq FROM sqlite_sequence`)
	if err != nil {
		return floors, err.Error(), ctx.Err()
	}
	for rows.Next() {
		var name string
		var seq sql.NullInt64
		if err := rows.Scan(&name, &seq); err != nil {
			problem = err.Error()
			break
		}
		if seq.Valid && slices.Contains(canonical, name) {
			floors[name] = max(floors[name], seq.Int64)
		}
	}
	if err := rows.Err(); err != nil && problem == "" {
		problem = err.Error()
	}
	rows.Close()
	if err := ctx.Err(); err != nil {
		return floors, problem, err
	}
	return floors, problem, floorSequences(ctx, out, floors)
}

// floorSequences raises, in one transaction, the number each table of floors hands out next in the new database to at least the number
// floors gives it. The error is a failure of the new database
func floorSequences(ctx context.Context, out *sql.DB, floors map[string]int64) error {
	tx, err := out.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for name, seq := range floors {
		if _, err := tx.ExecContext(ctx, `UPDATE sqlite_sequence SET seq = ? WHERE name = ? AND seq < ?`, seq, name, seq); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_sequence (name, seq) SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence
			WHERE name = ?)`, name, seq, name); err != nil {
			return err
		}
	}
	return tx.Commit()
}
