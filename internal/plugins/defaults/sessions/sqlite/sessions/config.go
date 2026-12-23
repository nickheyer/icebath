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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// keyIndexName returns the partial index name for a model settings key.
func keyIndexName(key string) string {
	return "idx_sessions_key_" + key
}

// keyedLive returns the SQL predicate matching live sessions (not ended by compression) that set key.
// RecentKeyed repeats this exact predicate so SQLite uses the partial index.
func keyedLive(key string) string {
	return `json_extract(CASE WHEN json_valid(model_config) THEN model_config ELSE '{}' END, '$.` + key + `') IS NOT NULL ` +
		`AND COALESCE(end_reason, '') <> 'compression'`
}

// keyIndex returns the CREATE INDEX statement for live sessions setting key.
func keyIndex(key string) string {
	return `CREATE INDEX IF NOT EXISTS ` + keyIndexName(key) + ` ON sessions(started_at DESC) WHERE ` + keyedLive(key) + `;`
}

// keyIndexes returns CREATE INDEX statements for each deduplicated key in keys.
func keyIndexes(keys ...string) []string {
	named := keyedIndexes(keys...)
	statements := make([]string, len(named))
	for i, key := range named {
		statements[i] = keyIndex(key)
	}
	return statements
}

// keyedIndexes returns goalKey followed by each valid, case-insensitively unique key in keys.
func keyedIndexes(keys ...string) []string {
	named := []string{goalKey}
	for _, key := range keys {
		if plainKey(key) && !slices.ContainsFunc(named, func(held string) bool { return strings.EqualFold(held, key) }) {
			named = append(named, key)
		}
	}
	return named
}

// indexedKeys returns the model settings keys registered for indexing via sessions.Keying.
func (s *store) indexedKeys() []string {
	if s.registry == nil {
		return nil
	}
	return s.registry.KeyedConfig()
}

// settingsKey validates that key contains only letters, digits, and underscores.
func settingsKey(key string) error {
	if plainKey(key) {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "key", fmt.Sprintf("%q is not a valid model settings key for finding sessions. Use only "+
		"letters, digits and underscores.", key))
}

// settingsOf decodes cell into a non-nil map of raw JSON values, returning an empty map for NULL, blank, or non-object JSON.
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

// heldValue returns raw unless it is empty or JSON null, treating null as unset to match json_extract.
func heldValue(raw json.RawMessage) json.RawMessage {
	if trimmed := strings.TrimSpace(string(raw)); trimmed == "" || trimmed == "null" {
		return nil
	}
	return raw
}

// setSetting marshals value under key in merged, or removes key when value is nil or an empty json.RawMessage.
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
		return fault.Refuse(fault.ReasonInvalidParams, key, "The value for model settings key "+key+" cannot be encoded as JSON, so no "+
			"changes were saved.")
	}
	merged[key] = data
	return nil
}

func (s *store) ReplaceConfig(ctx context.Context, id string, config map[string]any, model string) error {
	// Flush the session's queued usage deltas first so a pending write cannot restore the replaced model as the first accounted route.
	s.flushUsageOf(ctx, id, sessions.UsageFlushWait)
	var text any
	if len(config) > 0 {
		data, err := json.Marshal(config)
		if err != nil {
			return fault.Refuse(fault.ReasonInvalidParams, "model_config", "The model settings cannot be encoded as JSON, so no changes were saved.")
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
	// Apply keys sequentially so a continuation published between writes receives subsequent keys.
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
		// Resolving the tip inside the write transaction prevents any concurrent continuation from landing before the update.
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
	// Flush the session's queued usage deltas before reading committed state.
	s.flushUsageOf(ctx, id, sessions.UsageFlushWait)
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

// recentKeyed builds the RecentKeyed query matching the key's partial index predicate and sort order.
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

// keyedIDs runs query and returns the matching session IDs in order.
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
	// Flush the session's queued usage deltas first so a pending write cannot restore the prior route as the first accounted route.
	s.flushUsageOf(ctx, id, sessions.UsageFlushWait)
	sets, args := []string{"model = NULLIF(?, '')"}, []any{route.Model}
	// Overwrite or clear billing_base_url when switching providers so a prior address is never reused.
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
			// Remove any runtime lock so it does not override the switch on resume.
			delete(merged, sessions.ModelLockKey)
			if route.Provider == "" {
				return nil
			}
			// Storing the chosen route with its model prevents pairing a later fallback model with this provider.
			return setSetting(merged, sessions.ChosenRouteKey, route)
		})
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

func (s *store) SetLock(ctx context.Context, id string, lock sessions.RuntimeLock) error {
	// Flush the session's queued usage deltas before replacing the session model.
	if lock.Model != "" {
		s.flushUsageOf(ctx, id, sessions.UsageFlushWait)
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
	// Empty tool definitions clear the pin.
	var pin []byte
	if len(tools) > 0 {
		if !json.Valid(tools) {
			return fault.Refuse(fault.ReasonInvalidParams, "tools", "The tool definitions to pin are not valid JSON, so nothing was pinned.")
		}
		pin = tools
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		// Deduplicate tool definitions by hash across sessions.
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
			// Clear prior git metadata when switching directories or replacing.
			sets, args = append(sets, "git_branch = NULLIF(?, '')", "git_repo_root = NULLIF(?, '')"), append(args, branch, root)
		} else {
			// Preserve prior git metadata for the same directory unless a non-empty value replaces it.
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
		// Ignore stale probes if their directory or generation was superseded by SetDirectory.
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
