package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// trashPrefix starts the name of every data table that a search index taken out of the file left behind. The store clears such tables in
// chunks, in the background and in the foreground rebuild, and drops each one once it is empty
const trashPrefix = "fts_trash_"

// trashLike is the LIKE pattern, with ESCAPE '\', that matches the name of every trash table
var trashLike = escapeLike(trashPrefix) + "%"

// teardownMarker returns the state_meta key that keeps the highest key cleared so far from the trash table, for a table whose key is one
// integer column. The clearing reads and moves it in the transaction of each chunk, so two processes never clear the same rows
func teardownMarker(table string) string {
	return "fts_teardown_" + table + "_progress"
}

// trashIndex takes the virtual table of a search index out of the file in place of a drop, in the caller's transaction: its row leaves the
// schema catalog and its data tables stay as plain tables under trash names. A drop frees every page of the index while it holds the write
// lock, which takes minutes on a large store; this costs the same for a large index as for an empty one, and the store clears the trash
// later in chunks. A table that is not a virtual table is dropped, and a table that is not there is left alone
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
	// The stamp keeps apart the trash of two indexes taken out before the first one was cleared
	stamp := strconv.FormatInt(time.Now().UnixNano(), 36)
	for _, shadow := range shadows {
		if _, err := q.ExecContext(ctx, "ALTER TABLE "+sqlitex.Quote(shadow)+" RENAME TO "+sqlitex.Quote(trashPrefix+stamp+"_"+shadow)); err != nil {
			return err
		}
	}
	if len(shadows) > 0 {
		log.Info().Str("index", table).Int("tables", len(shadows)).Msg("Took the session search index out of the file. Its data tables are " +
			"cleared in steps that leave room for other writes")
	}
	return nil
}

// unlist deletes the row of the virtual table from the schema catalog with writes to the catalog allowed, moves the schema cookie so every
// other connection reads the schema again instead of writing into tables that left it, and reloads the schema of this connection, after
// which the data tables of the table read as plain tables. Writes to the catalog are off again whatever happened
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

// trashChanged takes out each search index whose virtual table in the file differs from the one the schema declares, as drop does, in the
// caller's transaction before the reconcile runs, so the reconcile never drops a large index while it holds the write lock. searchable
// then makes the index again, empty, and starts the backfill that fills it from the stored messages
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

// trashTables lists the trash tables in name order, so the oldest trash is cleared first
func trashTables(ctx context.Context, q querier) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE ? ESCAPE '\' ORDER BY name`, trashLike)
	if err != nil {
		return nil, err
	}
	return collect(rows)
}

// trashed reports whether a trash table waits to be cleared
func trashed(ctx context.Context, q querier) (bool, error) {
	var found int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name LIKE ? ESCAPE '\'`, trashLike).Scan(&found)
	return found > 0, err
}

// hasTrash reports, from the store's readers, whether a trash table waits to be cleared
func (s *store) hasTrash(ctx context.Context) (bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	return trashed(ctx, db)
}

// trashKey returns the key columns of the trash table, rowid for a table without a declared key, and whether the key is one column of
// type INTEGER, which clearing by a marker of the highest key cleared needs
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

// trashMark returns the highest key cleared so far from the trash table, zero when nothing was
func trashMark(ctx context.Context, q querier, table string) (int64, error) {
	raw, _, err := meta(ctx, q, teardownMarker(table))
	if err != nil {
		return 0, err
	}
	mark, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return mark, nil
}

// clearTrash clears one chunk of the first trash table in one write: the next rows rows of it, or the table itself once it is empty. A
// table whose key is one integer column is cleared past the marker of the highest key cleared, which the chunk reads and moves in its own
// transaction, so each chunk reads only the rows it deletes; any other table loses the first rows rows it lists, which suits the small
// tables with a composite key. It returns whether trash is left to look at, and how many rows it deleted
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
		// The window ends at the last row of the next rows rows, or at the highest key left when fewer are left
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

// dropTrash drops the trash table once its rows are cleared, which frees the few pages it has left, with its marker when it keeps one
func dropTrash(ctx context.Context, q querier, table string, marked bool) error {
	if _, err := q.ExecContext(ctx, "DROP TABLE IF EXISTS "+sqlitex.Quote(table)); err != nil {
		return err
	}
	if marked {
		if _, err := q.ExecContext(ctx, `DELETE FROM state_meta WHERE key = ?`, teardownMarker(table)); err != nil {
			return err
		}
	}
	log.Info().Str("table", table).Msg("Cleared a data table that a replaced session search index left behind")
	return nil
}

// trashRows counts the rows the trash table has left to clear: past its marker for a table that keeps one, all of them otherwise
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

// trashProgress is how far the clearing of the trash got: the table it clears, the place of that table among the tables of the run and
// their number, the rows the table had left when the clearing reached it, and the rows cleared from it since
type trashProgress struct {
	table          string
	place, tables  int
	total, cleared int64
}

// tearDown clears every trash table to the end, at the pace of the pacer: slow in the background, and in the foreground slow only while
// another holder of the file is there. With tell set, the first look at each table only counts its rows and starts the chunk size over,
// since a row of one data table costs far more than a row of another, and tell hears after each chunk how far the clearing got and
// whether the next chunk goes at the slow pace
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
				// The count runs before the table is taken up, so a failed count leaves the progress on the table before it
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
