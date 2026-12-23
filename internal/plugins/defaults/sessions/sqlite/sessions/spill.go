package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Spillover retirement candidate tracking. Deletions record referenced saved tool results inside the delete transaction while rows
// still exist. Garbage collection in internal/tools reads the candidates and active references, removes unreferenced files, and deletes
// processed candidates (upstream _store/media.py retire_spillover and messages.spillover_reference_rows).

const (
	// spillPointing matches message rows if content or api_content contains the spillover directory marker or pruned archive marker;
	// tools.SpillNames extracts the referenced filenames from the text.
	spillPointing = `(instr(content, ?) > 0 OR instr(api_content, ?) > 0 OR instr(content, ?) > 0 OR instr(api_content, ?) > 0)`
	// spillKeyPrefix prefixes spillover candidate keys (`<SpillDir>/<name>`). Media candidates use hex SHA-256 digests with no slash,
	// preventing key collisions. Archived originals are keyed by their name starting with tools.PrunedMarker.
	spillKeyPrefix = tools.SpillDir + "/"
)

// spillMarks provides the four LIKE/instr arguments for spillPointing: the spillover marker and pruned marker for content and api_content.
var spillMarks = []any{tools.SpillMarker, tools.SpillMarker, tools.PrunedMarker, tools.PrunedMarker}

// retireSpill records saved tool result filenames referenced by messages of deleted sessions as spillover retirement candidates inside
// the delete transaction, preserving the earliest record on duplicate keys. Messages of all visibilities are included.
func retireSpill(ctx context.Context, tx *sql.Tx, ids []string) error {
	for _, chunk := range chunks(ids) {
		rows, err := tx.QueryContext(ctx, `SELECT content, api_content FROM messages WHERE session_id IN (`+marks(len(chunk))+`) AND `+
			spillPointing, append(strings2any(chunk), spillMarks...)...)
		if err != nil {
			return err
		}
		var names []string
		for rows.Next() {
			var content, sent sql.NullString
			if err := rows.Scan(&content, &sent); err != nil {
				rows.Close()
				return err
			}
			names = append(names, tools.SpillNames(content.String, sent.String)...)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, name := range names {
			value, err := json.Marshal(name)
			if err != nil {
				return err
			}
			key := spillKeyPrefix + name
			if strings.HasPrefix(name, tools.PrunedMarker) {
				key = name
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO retired_media (key, kind, value_json) VALUES (?, ?, ?)`, key,
				string(authority.CandidateSpillover), string(value)); err != nil {
				return err
			}
		}
	}
	return nil
}

// SpillReferences scans all message rows referencing the spillover directory across every session, profile, and visibility without a row
// limit so referenced files are never treated as orphaned.
func (s *store) SpillReferences(ctx context.Context) (map[string]bool, error) {
	referenced := map[string]bool{}
	var content, sent sql.NullString
	err := s.stream(ctx, `SELECT content, api_content FROM messages WHERE `+spillPointing, spillMarks,
		[]any{&content, &sent}, func() error {
			for _, name := range tools.SpillNames(content.String, sent.String) {
				referenced[name] = true
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	return referenced, nil
}

// RetiredSpill returns all recorded spillover retirement candidates. Invalid JSON string values yield an empty filename so cleanup can
// discard them.
func (s *store) RetiredSpill(ctx context.Context) (map[string]string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT key, value_json FROM retired_media WHERE kind = ?`, string(authority.CandidateSpillover))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	retired := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		var name string
		if json.Unmarshal([]byte(value), &name) != nil {
			name = ""
		}
		retired[key] = name
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return retired, nil
}

// ForgetSpill deletes spillover retirement candidates matching keys in one transaction, ignoring media candidates and missing keys.
func (s *store) ForgetSpill(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		for _, chunk := range chunks(keys) {
			if _, err := tx.ExecContext(ctx, `DELETE FROM retired_media WHERE kind = ? AND key IN (`+marks(len(chunk))+`)`,
				append([]any{string(authority.CandidateSpillover)}, strings2any(chunk)...)...); err != nil {
				return err
			}
		}
		return nil
	})
}
