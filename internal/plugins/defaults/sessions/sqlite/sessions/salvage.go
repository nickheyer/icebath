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

// canonical lists tables copied during database recovery in parent-first order;
// runtime_epochs are retired on copy and the change feed is omitted.
var canonical = []string{"system_prompts", "sessions", "messages", "session_model_usage", "session_notes", "session_delegations",
	"message_reactions", "conversation_generations",
	"runtime_epochs", "admissions", "retired_sessions", "retired_admissions", "retired_workers", "session_receipts", "session_receipt_segments",
	"history_controls", "api_bindings", "api_conversations", "mutation_receipts", "retired_media",
	"worker_executions", "worker_receipts",
	"compression_locks", "session_turn_leases", "async_delegations", "resumable_subagents",
	"gateway_routing", "gateway_hygiene_state", "delivery_obligations", "telegram_topic_modes", "telegram_topic_bindings",
	"state_meta"}

// salvageQueries caps range queries per table during partial salvage.
const salvageQueries = 10000

// copyRule configures per-table filtering, rejection reporting, column overrides, required columns, and conflict replacement.
type copyRule struct {
	Keep   string
	Lost   bool
	Reason string
	Values map[string]string
	Needs  []string
	// Replace overwrites matching keys in the destination instead of ignoring conflicts.
	Replace bool
	// Made lists state_meta keys omitted from copying because the destination regenerates them.
	Made []string
}

// copyRules returns per-table copy rules; at is the recovery timestamp used to retire open runtime_epochs.
func copyRules(at int64) map[string]copyRule {
	return map[string]copyRule{
		// Skip search backfill markers, file generation, and list revision so the destination rebuilds them.
		"state_meta": {Keep: `COALESCE(NOT (` + remadeKeys + ` OR key = '` + listRevisionKey + `'), 1)`, Replace: true,
			Needs: []string{"key", "value"}, Made: []string{"fts_*", "db_file_generation", listRevisionKey}},
		// Skip invalid JSON routing entries because idx_routing_session requires valid JSON.
		"gateway_routing": {Keep: `COALESCE(json_valid(entry_json, 6), 0)`, Lost: true,
			Reason: "routing entry is not valid JSON"},
		// Retire all open epochs from the damaged database.
		"runtime_epochs": {Values: map[string]string{"retired_at": `COALESCE("retired_at", ` + strconv.FormatInt(at, 10) + `)`}},
	}
}

// refusedCodes lists SQLite primary result codes (ERROR, TOOBIG, CONSTRAINT, MISMATCH) indicating a row-level insert failure.
var refusedCodes = []int{1, 18, 19, 20}

// refusedRow reports whether err is a row-level insert failure.
func refusedRow(err error) bool {
	c, ok := code(err)
	return ok && slices.Contains(refusedCodes, c&0xff)
}

// skipped records a rowid range omitted during salvage and its error.
type skipped struct {
	Low   int64  `json:"low"`
	High  int64  `json:"high"`
	Error string `json:"error"`
}

// appendSkipped records a skipped rowid range, merging adjacent ranges with the same error.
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

// skippedSpan returns the total rowid count covered by ranges, saturating at math.MaxUint64.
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

// rowidMiddle returns the midpoint between low and high without integer overflow.
func rowidMiddle(low, high int64) int64 {
	return low + int64((uint64(high)-uint64(low))/2)
}

// salvageEdge records an outward probe from a readable edge toward a damaged edge.
type salvageEdge struct {
	Edge   string `json:"edge"`
	Probes int    `json:"probes"`
	Capped bool   `json:"capped"`
	Bound  int64  `json:"bound"`
}

// salvageBounds records the readable or bounded rowid range for a table.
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

// rowidBounds determines the lowest and highest readable rowids without scanning the full table,
// falling back to MIN/MAX and outward galloping.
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

// gallopEdge probes outward from anchor using doubling offsets to bound where readable rows end.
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

// copiedRow holds a scanned source rowid, column values, and keep-filter result.
type copiedRow struct {
	id     int64
	values []any
	keep   bool
}

// tableCopy copies rows from source into destination in chunk transactions and updates report.
type tableCopy struct {
	ctx      context.Context
	in, out  *sql.DB
	table    string
	chunk    int
	rule     copyRule
	report   *copyReport
	progress sessions.Progress
	told     time.Time
	// Source queries returning (rowid, columns..., keep).
	ranged, exact string
	// Destination insert statement.
	insert  string
	columns int
	// fromHigh descends from the upper half first when the low edge is damaged so readable tail rows copy before hitting salvageQueries.
	fromHigh bool
}

// newTableCopy builds a tableCopy for the shared columns of table under rule.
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

// scanRow scans one source row into a copiedRow.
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

// stream copies rows between low and high in chunk transactions, returning the last written rowid,
// any source read error, and any fatal destination or context error.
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

// commit writes batch in a single transaction, recording excluded and rejected rows.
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
			skips = appendSkipped(skips, row.id, row.id, "destination database refused the row: "+err.Error())
		case err != nil:
			return err
		default:
			if n, _ := result.RowsAffected(); n > 0 {
				copied++
			} else {
				refused++
				skips = appendSkipped(skips, row.id, row.id, "destination database refused the row due to a table constraint")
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
		c.progress(fmt.Sprintf("  %s: %s rows copied", c.table, strs.Number(float64(c.report.CopiedRows))), sessions.ToneSaid)
	}
	return nil
}

// copyExact reads and commits a single row by exact rowid lookup to recover rows adjacent to damaged B-tree cells.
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

// copyRange copies rows between low and high, bisecting failed ranges down to exact lookups until salvageQueries is reached.
func (c *tableCopy) copyRange(low, high int64) error {
	if low > high {
		return nil
	}
	if c.report.RangeQueries >= salvageQueries {
		c.report.QueryLimit = true
		c.report.Skipped = appendSkipped(c.report.Skipped, low, high, "salvage reached limit of "+strs.Number(salvageQueries)+" range queries")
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

// copyReport summarizes the copy outcome, counts, skipped rowid ranges, and bounds for one table.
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

// Table recovery copy modes.
const (
	straightCopy     = "copy"
	rangeSalvage     = "rowid_range_salvage"
	lostAndFoundMode = "lost_and_found_salvage"
)

// carriedLedger records epochs retired or settled and sequence floors preserved during recovery.
type carriedLedger struct {
	Retired   []int64          `json:"retired_epochs"`
	Settled   []int64          `json:"settled_epochs"`
	Sequences map[string]int64 `json:"sequences"`
	Error     string           `json:"sequence_error,omitempty"`
}

// copyCanonical copies all canonical tables from source into a fresh database at output, using range salvage when partial is true.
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
	for _, ddl := range slices.Concat(tableFragments(), keyIndexes(s.indexedKeys()...), searchFragments()) {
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
	// Advance sessions_list_revision above the source value so list pollers observe the recovered database as updated.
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

// toldCopy emits a progress summary line for a copied table.
func toldCopy(table string, report *copyReport, progress sessions.Progress) {
	switch {
	case report.Status == "missing":
		progress("  "+table+" is missing from the damaged database.", sessions.ToneSaid)
	case report.Status == "failed":
		progress("  "+table+" copy failed: "+strs.Sentence(report.Error), sessions.ToneWarn)
	case report.Uncounted:
		progress(fmt.Sprintf("  %s: %s rows copied (source row count unavailable)", table, strs.Number(float64(report.CopiedRows))),
			sessions.ToneWarn)
	case report.Status == "partial":
		progress(fmt.Sprintf("  %s: %s of %s rows. %s", table, strs.Number(float64(report.CopiedRows)), strs.Number(float64(report.SourceRows)),
			strs.Full(report.Error)), sessions.ToneWarn)
	default:
		progress(fmt.Sprintf("  %s: %s of %s rows", table, strs.Number(float64(report.CopiedRows)), strs.Number(float64(report.SourceRows))),
			sessions.ToneSaid)
	}
}

// copyTable copies one table according to rule, using range salvage when partial is true.
func copyTable(ctx context.Context, in, out *sql.DB, table string, chunk int, partial bool, rule copyRule,
	progress sessions.Progress) (*copyReport, error) {
	report := &copyReport{Mode: straightCopy, Columns: []string{}, MadeKeys: rule.Made}
	if partial {
		report.Mode = rangeSalvage
	}
	rows, err := in.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		report.Status, report.Error = "failed", "failed to read columns from damaged table: "+err.Error()
		return report, ctx.Err()
	}
	have, err := collect(rows)
	if err != nil {
		report.Status, report.Error = "failed", "failed to read columns from damaged table: "+err.Error()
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
			report.Status, report.Error = "failed", fmt.Sprintf("damaged table is missing required column %s (has %s)", needed, strings.Join(have, ", "))
			return report, nil
		case !slices.Contains(want, needed):
			report.Status, report.Error = "failed", "destination table is missing required column "+needed
			return report, nil
		}
	}
	if len(report.Columns) == 0 {
		report.Status, report.Error = "failed", "damaged and destination tables share no columns"
		return report, nil
	}
	if err := in.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+sqlitex.Quote(table)).Scan(&report.SourceRows); err != nil {
		report.SourceRows, report.Uncounted = 0, true
	}
	c := newTableCopy(ctx, in, out, table, report.Columns, chunk, rule, report, progress)
	// Treat partial row loss as partial if any rows were copied, or failed otherwise.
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
			report.Status, report.Error = lost, strs.Count(int(report.Rejected), "row")+" rejected by destination database"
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
		report.Status, report.Error = "failed", "failed to determine rowid bounds for salvage: "+strings.Join(bounds.Errors, "; ")
		return report, nil
	}
	c.fromHigh = slices.Contains(bounds.Fallback, "low") && !slices.Contains(bounds.Fallback, "high")
	// Skip range copy when bounds indicate an empty table.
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
		report.Status, report.Error = lost, strs.Count(len(report.Skipped), "rowid range")+" skipped"
	case !report.Uncounted && report.CopiedRows+report.Excluded != report.SourceRows:
		report.Status = "partial"
		report.Error = fmt.Sprintf("copied %s and excluded %s of %s rows", strs.Number(float64(report.CopiedRows)), strs.Number(float64(report.Excluded)),
			strs.Number(float64(report.SourceRows)))
	default:
		report.Status = "complete"
	}
	return report, nil
}

// retireRescued records retired epochs and settles in-flight admissions and worker executions as unknown or terminal.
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

// carrySequences preserves sqlite_sequence floors from the source database so autoincrement IDs do not regress.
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

// floorSequences updates sqlite_sequence in out to at least each value in floors.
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
