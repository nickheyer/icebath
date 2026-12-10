package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// The spill side of the retirement candidates. A delete records, in its own write and while the rows still exist, the saved tool results
// that the messages of the removed sessions point at. The collection in internal/tools reads the candidates back with the names that the
// messages of the store still point at, removes the files that no message names and forgets the candidates (upstream _store/media.py
// retire_spillover and messages.spillover_reference_rows)

const (
	// spillPointing is the condition that a message row may point at a saved tool result: its text or the text sent for it holds the
	// folder name of saved results or the marker of archived originals, given as spillMarks. tools.SpillNames then reads the names from
	// the text
	spillPointing = `(instr(content, ?) > 0 OR instr(api_content, ?) > 0 OR instr(content, ?) > 0 OR instr(api_content, ?) > 0)`
	// spillKeyPrefix begins the key of a spill candidate: the folder of saved results and a slash, then the name. A media candidate is
	// keyed by a digest in hex, which never holds a slash, so a candidate of one kind never takes the key of the other. An archived
	// original is keyed by its name, which begins with tools.PrunedMarker.
	spillKeyPrefix = tools.SpillDir + "/"
)

// spillMarks are the arguments of spillPointing: the folder name of saved results and the marker of archived originals of pruned
// results, each for the text and for the sent text
var spillMarks = []any{tools.SpillMarker, tools.SpillMarker, tools.PrunedMarker, tools.PrunedMarker}

// retireSpill records, inside the write of a delete and before the rows of the sessions go, every saved tool result that a message of
// one of them points at as a retirement candidate of kind spillover, keyed by its name, the first record of a name winning. A message of
// any visibility counts, so a copy that only the model reads and a hidden row record theirs too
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

// SpillReferences reads every message row of the store whose text or sent text names the folder, whatever its session, its profile or
// its visibility, in one pass with no cap on the rows. A file that the model's context, a hidden row or a session moved to another
// profile still points at is never taken for unreferenced.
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

// RetiredSpill reads every spill candidate. A value that does not read as a JSON string names no file and gives an empty name, which
// the collection forgets.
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

// ForgetSpill deletes the spill candidates with the keys in one write. The key of a media candidate, or a key that no candidate has,
// changes nothing.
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
