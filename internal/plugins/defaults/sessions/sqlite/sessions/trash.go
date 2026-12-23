package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// trashPrefix prefixes renamed FTS shadow tables awaiting incremental chunked deletion and final DROP TABLE.
const trashPrefix = "fts_trash_"

// trashLike returns the LIKE pattern (ESCAPE '\') matching all trash tables.
var trashLike = sync.OnceValue(func() string { return escapeLike(trashPrefix) + "%" })

// teardownMarker returns the state_meta key tracking the highest integer primary key deleted so far from table.
func teardownMarker(table string) string {
	return "fts_teardown_" + table + "_progress"
}

// trashIndex detaches an FTS virtual table from sqlite_master and renames its shadow tables with trashPrefix so chunked teardown can delete
// them gradually without holding a long write lock. Non-virtual tables are dropped directly.
func trashIndex(ctx context.Context, q querier, table string) error {
	var virtual int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ? AND sql LIKE 'CREATE VIRTUAL TABLE%'`,
		table).Scan(&virtual); err != nil {
		return err
	}
	if virtual == 0 {
		_, err := q.ExecContext(ctx, "DROP TABLE IF EXISTS "+sqlitex.Quote(table))
		return err
	}
	names := make([]any, len(shadowSuffixes))
	for i, suffix := range shadowSuffixes {
		names[i] = table + "_" + suffix
	}
	rows, err := q.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name IN (`+marks(len(names))+`) ORDER BY name`, names...)
	if err != nil {
		return err
	}
	shadows, err := collect(rows)
	if err != nil {
		return err
	}
	if err := unlist(ctx, q, table); err != nil {
		return err
	}
	// Timestamp prefix separates concurrent trash tables created before earlier ones finish clearing.
	stamp := strconv.FormatInt(time.Now().UnixNano(), 36)
	for _, shadow := range shadows {
		if _, err := q.ExecContext(ctx, "ALTER TABLE "+sqlitex.Quote(shadow)+" RENAME TO "+sqlitex.Quote(trashPrefix+stamp+"_"+shadow)); err != nil {
			return err
		}
	}
	if len(shadows) > 0 {
		log.Info().Str("index", table).Int("tables", len(shadows)).Msg("Detached session search index; clearing shadow tables incrementally")
	}
	return nil
}

// unlist removes the virtual table entry from sqlite_master under writable_schema=ON and bumps schema_version so all connections reload.
func unlist(ctx context.Context, q querier, table string) error {
	if _, err := q.ExecContext(ctx, "PRAGMA writable_schema=ON"); err != nil {
		return err
	}
	err := func() error {
		if _, err := q.ExecContext(ctx, `DELETE FROM sqlite_master WHERE type = 'table' AND name = ? AND sql LIKE 'CREATE VIRTUAL TABLE%'`,
			table); err != nil {
			return err
		}
		var version int64
		if err := q.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&version); err != nil {
			return err
		}
		_, err := q.ExecContext(ctx, fmt.Sprintf("PRAGMA schema_version=%d", (version+1)&0x7FFFFFFF))
		return err
	}()
	if _, reset := q.ExecContext(ctx, "PRAGMA writable_schema=RESET"); err == nil {
		err = reset
	}
	return err
}

// trashChanged detaches any search index with virtual table SQL differing from want before schema reconciliation runs.
func trashChanged(ctx context.Context, q querier, want *sqlitex.Schema) error {
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		declared, ok := want.Objects[i.table]
		if !ok {
			continue
		}
		var statement string
		err := q.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ? AND sql LIKE 'CREATE VIRTUAL TABLE%'`,
			i.table).Scan(&statement)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if sqlitex.Normalize(statement) == sqlitex.Normalize(declared.SQL) {
			continue
		}
		if err := i.drop(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// trashTables returns trash table names in ascending order so oldest trash is cleared first.
func trashTables(ctx context.Context, q querier) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE ? ESCAPE '\' ORDER BY name`, trashLike())
	if err != nil {
		return nil, err
	}
	return collect(rows)
}

// trashed reports whether any trash tables remain.
func trashed(ctx context.Context, q querier) (bool, error) {
	var found int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name LIKE ? ESCAPE '\'`, trashLike()).Scan(&found)
	return found > 0, err
}

// hasTrash checks via a reader connection whether any trash tables remain.
func (s *store) hasTrash(ctx context.Context) (bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	return trashed(ctx, db)
}

// trashKey returns the primary key columns (or rowid) of table and whether the key is a single INTEGER column suitable for marker paging.
func trashKey(ctx context.Context, q querier, table string) ([]string, bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT name, type FROM pragma_table_info(?) WHERE pk > 0 ORDER BY pk`, table)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var keys, types []string
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return nil, false, err
		}
		keys, types = append(keys, name), append(types, kind)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(keys) == 0 {
		return []string{"rowid"}, false, nil
	}
	return keys, len(keys) == 1 && strings.EqualFold(strings.TrimSpace(types[0]), "INTEGER"), nil
}

// trashMark returns the highest key cleared so far for table, or 0 if unset.
func trashMark(ctx context.Context, q querier, table string) (int64, error) {
	raw, _, err := meta(ctx, q, teardownMarker(table))
	if err != nil {
		return 0, err
	}
	mark, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return mark, nil
}

// clearTrash deletes up to rows rows from the first trash table (or drops it once empty), returning whether trash remains and the deleted count.
func (s *store) clearTrash(ctx context.Context, rows int) (bool, int64, error) {
	var more bool
	var deleted int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		more, deleted = false, 0
		tables, err := trashTables(ctx, tx)
		if err != nil || len(tables) == 0 {
			return err
		}
		more = true
		table := tables[0]
		keys, integer, err := trashKey(ctx, tx, table)
		if err != nil {
			return err
		}
		quoted := sqlitex.Quote(table)
		if !integer {
			columns := make([]string, len(keys))
			for i, key := range keys {
				columns[i] = sqlitex.Quote(key)
			}
			key := strings.Join(columns, ", ")
			result, err := tx.ExecContext(ctx, `DELETE FROM `+quoted+` WHERE (`+key+`) IN (SELECT `+key+` FROM `+quoted+` LIMIT ?)`, max(rows, 1))
			if err != nil {
				return err
			}
			if deleted, err = result.RowsAffected(); err != nil || deleted > 0 {
				return err
			}
			return dropTrash(ctx, tx, table, false)
		}
		key := sqlitex.Quote(keys[0])
		from, err := trashMark(ctx, tx, table)
		if err != nil {
			return err
		}
		// Window ends at the rows-th key or the max remaining key if fewer rows remain.
		var upper sql.NullInt64
		err = tx.QueryRowContext(ctx, `SELECT `+key+` FROM `+quoted+` WHERE `+key+` > ? ORDER BY `+key+` LIMIT 1 OFFSET ?`, from,
			max(rows, 1)-1).Scan(&upper)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, `SELECT MAX(`+key+`) FROM `+quoted+` WHERE `+key+` > ?`, from).Scan(&upper)
		}
		if err != nil {
			return err
		}
		if !upper.Valid {
			return dropTrash(ctx, tx, table, true)
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM `+quoted+` WHERE `+key+` > ? AND `+key+` <= ?`, from, upper.Int64)
		if err != nil {
			return err
		}
		if deleted, err = result.RowsAffected(); err != nil || deleted == 0 {
			return err
		}
		return setMeta(ctx, tx, teardownMarker(table), strconv.FormatInt(upper.Int64, 10))
	})
	return more, deleted, err
}

// dropTrash drops an empty trash table and deletes its progress marker if marked.
func dropTrash(ctx context.Context, q querier, table string, marked bool) error {
	if _, err := q.ExecContext(ctx, "DROP TABLE IF EXISTS "+sqlitex.Quote(table)); err != nil {
		return err
	}
	if marked {
		if _, err := q.ExecContext(ctx, `DELETE FROM state_meta WHERE key = ?`, teardownMarker(table)); err != nil {
			return err
		}
	}
	log.Info().Str("table", table).Msg("Dropped empty search index trash table")
	return nil
}

// trashRows counts remaining rows to delete in table.
func (s *store) trashRows(ctx context.Context, table string) (int64, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	keys, integer, err := trashKey(ctx, db, table)
	if err != nil {
		return 0, err
	}
	var count int64
	if !integer {
		err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+sqlitex.Quote(table)).Scan(&count)
		return count, err
	}
	from, err := trashMark(ctx, db, table)
	if err != nil {
		return 0, err
	}
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+sqlitex.Quote(table)+` WHERE `+sqlitex.Quote(keys[0])+` > ?`, from).Scan(&count)
	return count, err
}

// trashProgress reports chunked deletion progress for one trash table.
type trashProgress struct {
	table          string
	place, tables  int
	total, cleared int64
}

// tearDown clears all trash tables using paced write chunks, optionally invoking tell after each chunk.
func (s *store) tearDown(ctx context.Context, background bool, tell func(trashProgress, bool)) error {
	p, err := s.pacing(ctx, background)
	if err != nil {
		return err
	}
	defer p.close()
	var at trashProgress
	return p.run(ctx, func(rows int) (bool, error) {
		if tell != nil {
			db, done, err := s.read(ctx)
			if err != nil {
				return false, err
			}
			tables, err := trashTables(ctx, db)
			done()
			if err != nil || len(tables) == 0 {
				return false, err
			}
			if tables[0] != at.table {
				// Count remaining rows before advancing progress so a failed count leaves progress on the prior table.
				total, err := s.trashRows(ctx, tables[0])
				if err != nil {
					return false, err
				}
				count := max(at.tables, len(tables))
				at = trashProgress{table: tables[0], place: max(1, count-len(tables)+1), tables: count, total: total}
				p.restart()
				return true, nil
			}
		}
		more, deleted, err := s.clearTrash(ctx, rows)
		if err != nil {
			return false, err
		}
		at.cleared += deleted
		return more, nil
	}, func(slow bool) {
		if tell != nil && at.table != "" {
			tell(at, slow)
		}
	})
}
