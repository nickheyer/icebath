package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// keyIndexName returns the name of the index that keyIndex makes for the model settings key
func keyIndexName(key string) string {
	return "idx_sessions_key_" + key
}

// keyedLive returns the condition that a session holds a value under the model settings key and did not end for compression, with its
// columns named without an alias. The index of the key keeps the sessions it matches, and RecentKeyed repeats it word for word, so SQLite
// reads the newest sessions holding the key along that index. The key is one that plainKey accepts
func keyedLive(key string) string {
	return `json_extract(CASE WHEN json_valid(model_config) THEN model_config ELSE '{}' END, '$.` + key + `') IS NOT NULL ` +
		`AND COALESCE(end_reason, '') <> 'compression'`
}

// keyIndex returns the statement that makes the index of the sessions holding the model settings key, newest started first. A session that
// ended for compression is left out, because its continuation holds the conversation and the key
func keyIndex(key string) string {
	return `CREATE INDEX IF NOT EXISTS ` + keyIndexName(key) + ` ON sessions(started_at DESC) WHERE ` + keyedLive(key) + `;`
}

// keyIndexes returns the statements of keyIndex for each key of keyedIndexes. The store runs them after the table fragments wherever it
// makes or declares its schema, with the keys of indexedKeys
func keyIndexes(keys ...string) []string {
	named := keyedIndexes(keys...)
	statements := make([]string, len(named))
	for i, key := range named {
		statements[i] = keyIndex(key)
	}
	return statements
}

// keyedIndexes returns the model settings keys that keyIndexes makes an index for: goalKey first and then each given key that plainKey
// accepts, each once. A key that differs from one before it in letter case alone is left out, because SQLite reads index names without
// regard to case, so its index name would name the index of the key before it, whose condition reads another JSON key
func keyedIndexes(keys ...string) []string {
	named := []string{goalKey}
	for _, key := range keys {
		if plainKey(key) && !slices.ContainsFunc(named, func(held string) bool { return strings.EqualFold(held, key) }) {
			named = append(named, key)
		}
	}
	return named
}

// indexedKeys returns the model settings keys that the registrants of the store's registry name through sessions.Keying, which keyIndexes
// makes an index for beside the goal's. A store made without a registry names none
func (s *store) indexedKeys() []string {
	if s.registry == nil {
		return nil
	}
	return s.registry.KeyedConfig()
}

// settingsKey refuses a model settings key that a listing can't put in a JSON path: an empty key, or a key with a character other than a
// letter, a digit or an underscore
func settingsKey(key string) error {
	if plainKey(key) {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "key", fmt.Sprintf("%q is not a valid model settings key for finding sessions. Use only "+
		"letters, digits and underscores.", key))
}

// settingsOf returns the model settings that the stored cell holds, by key, each value in its written form. NULL, blank text, text that is
// not JSON and JSON that is not an object, a JSON null among them, hold no settings and read as an empty map, never as nil
func settingsOf(cell sql.NullString) map[string]json.RawMessage {
	settings := map[string]json.RawMessage{}
	if !cell.Valid || strings.TrimSpace(cell.String) == "" {
		return settings
	}
	if err := json.Unmarshal([]byte(cell.String), &settings); err != nil || settings == nil {
		return map[string]json.RawMessage{}
	}
	return settings
}

// heldValue returns the JSON that a key of the model settings holds, nil for a key that is not set and for a JSON null, which json_extract
// reads as no value, so a key holding null counts as not set everywhere
func heldValue(raw json.RawMessage) json.RawMessage {
	if trimmed := strings.TrimSpace(string(raw)); trimmed == "" || trimmed == "null" {
		return nil
	}
	return raw
}

// setSetting stores value under key in the model settings as its JSON, and drops the key for a nil value, an empty json.RawMessage among
// them. A value that can't be written as JSON is refused with invalid_params
func setSetting(merged map[string]json.RawMessage, key string, value any) error {
	if raw, ok := value.(json.RawMessage); ok && len(raw) == 0 {
		value = nil
	}
	if value == nil {
		delete(merged, key)
		return nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return fault.Refuse(fault.ReasonInvalidParams, key, "The value for the model settings key "+key+" can't be written as JSON, so nothing was "+
			"kept.")
	}
	merged[key] = data
	return nil
}

func (s *store) ReplaceConfig(ctx context.Context, id string, config map[string]any, model string) error {
	// A usage delta queued before the replacement lands first, so it can't bring back the model the replacement replaced as the session's
	// first accounted route. A drain that runs out of time lets the replacement go on
	s.FlushUsage(ctx, sessions.UsageFlushWait)
	var text any
	if len(config) > 0 {
		data, err := json.Marshal(config)
		if err != nil {
			return fault.Refuse(fault.ReasonInvalidParams, "model_config", "The model settings can't be written as JSON, so nothing was kept.")
		}
		text = string(data)
	}
	return s.change(ctx, id, `UPDATE sessions SET model_config = ?, model = COALESCE(NULLIF(?, ''), model) WHERE id = ?`, text, model, id)
}

func (s *store) PatchAtTip(ctx context.Context, id string, patch map[string]any) (string, error) {
	tip := id
	if id == "" || len(patch) == 0 {
		return tip, nil
	}
	// Each key finds the tip in its own write, in the order of the keys, so a continuation published between two keys takes the later ones
	for _, key := range slices.Sorted(maps.Keys(patch)) {
		value := patch[key]
		written, err := s.UpdateAtTip(ctx, id, key, func(json.RawMessage) (any, error) { return value, nil })
		if err != nil {
			return "", err
		}
		if written != "" {
			tip = written
		}
	}
	return tip, nil
}

func (s *store) UpdateAtTip(ctx context.Context, id, key string, edit func(current json.RawMessage) (any, error)) (string, error) {
	if id == "" {
		return "", nil
	}
	var tip string
	err := s.write(ctx, func(tx *sql.Tx) error {
		tip = ""
		// The tip is found inside the write, so no continuation is published between finding it and writing to it
		at, err := tipOn(ctx, tx, id)
		if err != nil {
			return err
		}
		var exists int
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, at).Scan(&exists); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		if err := s.check(ctx, tx, at, false); err != nil {
			return err
		}
		if err := reconfigure(ctx, tx, at, func(merged map[string]json.RawMessage) error {
			value, err := edit(heldValue(merged[key]))
			if err != nil {
				return err
			}
			return setSetting(merged, key, value)
		}); err != nil {
			return err
		}
		tip = at
		return nil
	})
	if err != nil {
		return "", err
	}
	if tip != "" {
		s.changed(tip)
	}
	return tip, nil
}

func (s *store) ConfigValue(ctx context.Context, id, key string) (json.RawMessage, error) {
	// An exact read: the usage deltas queued before it land first, and a drain that runs out of time reads what is committed
	s.FlushUsage(ctx, sessions.UsageFlushWait)
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	var cell sql.NullString
	err = db.QueryRowContext(ctx, `SELECT model_config FROM sessions WHERE id = ?`, id).Scan(&cell)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return heldValue(settingsOf(cell)[key]), nil
}

func (s *store) Keyed(ctx context.Context, profile, key string) ([]string, error) {
	if err := settingsKey(key); err != nil {
		return nil, err
	}
	query, args := `SELECT s.id FROM sessions s WHERE `+configKey("s", key)+` IS NOT NULL`, []any{}
	if profile != "" {
		query, args = query+` AND s.profile = ?`, append(args, profile)
	}
	return s.keyedIDs(ctx, query+` ORDER BY s.started_at DESC`, args...)
}

// recentKeyed returns the query of RecentKeyed for the key, for one profile when profiled is set. Its condition is the one of the key's
// index word for word, and it orders as the index does, so the read walks the index and stops at the limit
func recentKeyed(key string, profiled bool) string {
	query := `SELECT id FROM sessions WHERE ` + keyedLive(key)
	if profiled {
		query += ` AND profile = ?`
	}
	return query + ` ORDER BY started_at DESC LIMIT ?`
}

func (s *store) RecentKeyed(ctx context.Context, profile, key string, limit int) ([]string, error) {
	if err := settingsKey(key); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, nil
	}
	if profile != "" {
		return s.keyedIDs(ctx, recentKeyed(key, true), profile, limit)
	}
	return s.keyedIDs(ctx, recentKeyed(key, false), limit)
}

// keyedIDs returns the session ids of every row that a listing of Keyed or RecentKeyed reads, in the order it reads them
func (s *store) keyedIDs(ctx context.Context, query string, args ...any) ([]string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return collect(rows)
}

func (s *store) SetModel(ctx context.Context, id string, route sessions.Route) error {
	// A usage delta queued before the switch lands first, so it can't bring back the route before the switch as the session's first
	// accounted route. A drain that runs out of time lets the switch go on
	s.FlushUsage(ctx, sessions.UsageFlushWait)
	sets, args := []string{"model = NULLIF(?, '')"}, []any{route.Model}
	// A route with a provider replaces the address whatever it was, so the address of the provider before never takes the new model
	if route.Provider != "" {
		sets, args = append(sets, "billing_provider = ?", "billing_base_url = NULLIF(?, '')"), append(args, route.Provider, route.BaseURL)
	}
	args = append(args, id)
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...); err != nil {
			return err
		}
		return reconfigure(ctx, tx, id, func(merged map[string]json.RawMessage) error {
			// The lock's route would win over the switch at the next resume
			delete(merged, sessions.ModelLockKey)
			if route.Provider == "" {
				return nil
			}
			// The chosen route names its model, so a fallback that writes another model later never pairs that model with this provider
			return setSetting(merged, sessions.ChosenRouteKey, route)
		})
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

func (s *store) SetLock(ctx context.Context, id string, lock sessions.RuntimeLock) error {
	// A lock with a model replaces the session model, so the usage deltas queued before it land first, as before a switch
	if lock.Model != "" {
		s.FlushUsage(ctx, sessions.UsageFlushWait)
	}
	lock.Updated = now()
	if lock.Options == nil {
		lock.Options = map[string]any{}
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		if lock.Model != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET model = ? WHERE id = ?`, lock.Model, id); err != nil {
				return err
			}
		}
		return reconfigure(ctx, tx, id, func(merged map[string]json.RawMessage) error {
			return setSetting(merged, sessions.ModelLockKey, lock)
		})
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

func (s *store) PinTools(ctx context.Context, id string, tools json.RawMessage) error {
	// Empty definitions drop the pin as nil does
	var pin []byte
	if len(tools) > 0 {
		if !json.Valid(tools) {
			return fault.Refuse(fault.ReasonInvalidParams, "tools", "The tool definitions to pin are not JSON, so nothing was pinned.")
		}
		pin = tools
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		// The definitions are kept once by their hash however many sessions pin them, the way the prompts are
		return storeToolPin(ctx, tx, id, pin)
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

func (s *store) PinnedTools(ctx context.Context, id string) (json.RawMessage, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	var pinned sql.NullString
	err = db.QueryRowContext(ctx, `SELECT p.prompt FROM sessions s LEFT JOIN system_prompts p ON p.hash = s.tools_hash WHERE s.id = ?`, id).Scan(&pinned)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sessions.ErrNotFound
	}
	if err != nil || !pinned.Valid {
		return nil, err
	}
	return json.RawMessage(pinned.String), nil
}

func (s *store) SetDirectory(ctx context.Context, id, dir, branch, root string, replace bool) (int64, error) {
	if id == "" || dir == "" {
		return 0, nil
	}
	branch, root = strings.TrimSpace(branch), strings.TrimSpace(root)
	var generation int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		generation = 0
		var current sql.NullString
		switch err := tx.QueryRowContext(ctx, `SELECT cwd FROM sessions WHERE id = ?`, id).Scan(&current); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		sets, args := []string{"cwd = ?", "git_metadata_generation = git_metadata_generation + 1"}, []any{dir}
		if !current.Valid || current.String != dir || replace {
			// The git facts of another directory, or of the directory before a move, never stay: what the probe did not give reads as unknown
			sets, args = append(sets, "git_branch = NULLIF(?, '')", "git_repo_root = NULLIF(?, '')"), append(args, branch, root)
		} else {
			// The same directory keeps what a probe found before unless a new fact replaces it, so a failed probe never clears a fact
			if branch != "" {
				sets, args = append(sets, "git_branch = ?"), append(args, branch)
			}
			if root != "" {
				sets, args = append(sets, "git_repo_root = ?"), append(args, root)
			}
		}
		return tx.QueryRowContext(ctx, `UPDATE sessions SET `+strings.Join(sets, ", ")+` WHERE id = ? RETURNING git_metadata_generation`,
			append(args, id)...).Scan(&generation)
	})
	if err != nil {
		return 0, err
	}
	if generation > 0 {
		s.changed(id)
	}
	return generation, nil
}

func (s *store) PublishGit(ctx context.Context, id, dir string, generation int64, branch, root string) (bool, error) {
	branch, root = strings.TrimSpace(branch), strings.TrimSpace(root)
	if id == "" || dir == "" || generation < 1 || branch == "" && root == "" {
		return false, nil
	}
	var sets []string
	var args []any
	if branch != "" {
		sets, args = append(sets, "git_branch = ?"), append(args, branch)
	}
	if root != "" {
		sets, args = append(sets, "git_repo_root = ?"), append(args, root)
	}
	args = append(args, id, dir, generation)
	written := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		written = false
		// A probe of a directory or a claim that a later SetDirectory replaced has nothing to write, whoever runs the session now
		var current bool
		switch err := tx.QueryRowContext(ctx, `SELECT COALESCE(cwd = ? AND git_metadata_generation = ?, 0) FROM sessions WHERE id = ?`, dir, generation,
			id).Scan(&current); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		if !current {
			return nil
		}
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE sessions SET `+strings.Join(sets, ", ")+` WHERE id = ? AND cwd = ? AND git_metadata_generation = ?`,
			args...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		written = n == 1
		return err
	})
	if err != nil {
		return false, err
	}
	if written {
		s.changed(id)
	}
	return written, nil
}
