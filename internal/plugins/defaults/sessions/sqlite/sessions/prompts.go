package sessions

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Metric key prefixes incremented when refreshing a session prompt or profile prompts.
const (
	refreshKeys    = "prompt_refresh."
	refreshSession = refreshKeys + "epoch:"
	refreshProfile = refreshKeys + "profile:"
)

func (s *store) SystemPrompt(ctx context.Context, id string) (string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	return systemPrompt(ctx, db, id)
}

func systemPrompt(ctx context.Context, q querier, id string) (string, error) {
	var prompt sql.NullString
	err := q.QueryRowContext(ctx, `SELECT p.prompt FROM sessions s LEFT JOIN system_prompts p ON p.hash = s.system_prompt_hash WHERE s.id = ?`, id).Scan(&prompt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", sessions.ErrNotFound
	}
	return prompt.String, err
}

// offeredTools returns tool names offered with the session's stored prompt, or nil if unset.
func offeredTools(ctx context.Context, q querier, id string) ([]string, error) {
	var pinned sql.NullString
	err := q.QueryRowContext(ctx, `SELECT tool_names FROM sessions WHERE id = ?`, id).Scan(&pinned)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sessions.ErrNotFound
	}
	if err != nil || !pinned.Valid || pinned.String == "" {
		return nil, err
	}
	var names []string
	if json.Unmarshal([]byte(pinned.String), &names) != nil {
		return nil, nil
	}
	return names, nil
}

func (s *store) SetSystemPrompt(ctx context.Context, id, prompt string, tools []string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, true); err != nil {
			return err
		}
		return storePrompt(ctx, tx, id, prompt, tools)
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

// storePrompt deduplicates the prompt by hash with its offered tools, or clears it when empty.
func storePrompt(ctx context.Context, q querier, id, prompt string, tools []string) error {
	var hash, pin any
	if prompt != "" {
		sum := sha256.Sum256([]byte(prompt))
		hash = hex.EncodeToString(sum[:])
		if _, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO system_prompts (hash, prompt) VALUES (?, ?)`, hash, prompt); err != nil {
			return err
		}
	}
	if tools != nil {
		data, err := json.Marshal(tools)
		if err != nil {
			return err
		}
		pin = string(data)
	}
	result, err := q.ExecContext(ctx, `UPDATE sessions SET system_prompt_hash = ?, tool_names = COALESCE(?, tool_names) WHERE id = ?`, hash, pin, id)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return sessions.ErrNotFound
	}
	_, err = q.ExecContext(ctx, unusedPrompts)
	return err
}

// storeToolPin deduplicates the session's JSON tool pin in system_prompts by hash and links it via tools_hash.
// A nil pin clears it, orphan rows are deleted, and an unknown session ID returns sessions.ErrNotFound.
func storeToolPin(ctx context.Context, q querier, id string, pin []byte) error {
	var hash any
	if pin != nil {
		sum := sha256.Sum256(pin)
		hash = hex.EncodeToString(sum[:])
		if _, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO system_prompts (hash, prompt) VALUES (?, ?)`, hash, string(pin)); err != nil {
			return err
		}
	}
	result, err := q.ExecContext(ctx, `UPDATE sessions SET tools_hash = ? WHERE id = ?`, hash, id)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return sessions.ErrNotFound
	}
	_, err = q.ExecContext(ctx, unusedPrompts)
	return err
}

// unusedPrompts deletes prompt and tool-pin rows no longer referenced by any session.
const unusedPrompts = `DELETE FROM system_prompts WHERE hash NOT IN (SELECT system_prompt_hash FROM sessions WHERE system_prompt_hash IS NOT NULL)
	AND hash NOT IN (SELECT tools_hash FROM sessions WHERE tools_hash IS NOT NULL)`

func (s *store) PromptEpoch(ctx context.Context, id string) (int64, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	var epoch sql.NullInt64
	err = db.QueryRowContext(ctx, `SELECT MAX(CAST(value AS INTEGER)) FROM state_meta WHERE key IN (?, ? || COALESCE((SELECT profile FROM sessions
		WHERE id = ?), ''))`, refreshSession+id, refreshProfile, id).Scan(&epoch)
	return epoch.Int64, err
}

func (s *store) RefreshPrompts(ctx context.Context, id string) (int64, int64, error) {
	return s.askRebuild(ctx, refreshSession+id, " AND id = ?", []any{id})
}

func (s *store) RefreshProfile(ctx context.Context, profile string) (int64, int64, error) {
	return s.askRebuild(ctx, refreshProfile+profile, " AND profile = ?", []any{profile})
}

// askRebuild advances the refresh counter at key and returns the count of matching sessions with stored prompts.
func (s *store) askRebuild(ctx context.Context, key, condition string, args []any) (int64, int64, error) {
	var held, epoch int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		var current sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(CAST(value AS INTEGER)) FROM state_meta WHERE substr(key, 1, ?) = ?`, len(refreshKeys),
			refreshKeys).Scan(&current); err != nil {
			return err
		}
		epoch = current.Int64 + 1
		if err := setMeta(ctx, tx, key, strconv.FormatInt(epoch, 10)); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE system_prompt_hash IS NOT NULL`+condition, args...).Scan(&held)
	})
	return held, epoch, err
}

func (s *store) RepairPrompts(ctx context.Context, request *sessionsv1.RepairPromptsRequest, expected func(tools []string) []string) (*sessionsv1.RepairPromptsResponse, error) {
	out, err := s.findPrompts(ctx, request, expected)
	if err != nil || out.GetEmpty() || !request.GetApply() || len(out.GetFindings()) == 0 {
		return out, err
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		out.Cleared, out.Held = nil, nil
		for _, finding := range out.GetFindings() {
			// A session another live process runs keeps its prompt and is listed held with the refusal that says who runs it.
			if err := s.check(ctx, tx, finding.GetId(), false); err != nil {
				if elsewhere, ok := errors.AsType[*sessions.Elsewhere](err); ok {
					out.Held = append(out.Held, &sessionsv1.PromptFinding{Id: finding.GetId(), PromptChars: finding.GetPromptChars(),
						Reason: elsewhere.Error()})
					continue
				}
				return err
			}
			if err := storePrompt(ctx, tx, finding.GetId(), "", nil); err != nil {
				return err
			}
			out.Cleared = append(out.Cleared, finding.GetId())
		}
		return nil
	})
	if err == nil {
		s.changed(out.GetCleared()...)
	}
	return out, err
}

// findPrompts lists stored prompts missing guidance for their configured tools, scoped by session, profile, or all sessions.
func (s *store) findPrompts(ctx context.Context, request *sessionsv1.RepairPromptsRequest, expected func(tools []string) []string) (*sessionsv1.RepairPromptsResponse, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	out := &sessionsv1.RepairPromptsResponse{SessionId: request.GetSessionId()}
	if id := request.GetSessionId(); id != "" {
		var prompt, pin string
		err := db.QueryRowContext(ctx, `SELECT COALESCE(p.prompt, ''), COALESCE(s.tool_names, '') FROM sessions s LEFT JOIN system_prompts p
			ON p.hash = s.system_prompt_hash WHERE s.id = ?`, id).Scan(&prompt, &pin)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sessions.ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if prompt == "" {
			out.Empty = true
			return out, nil
		}
		// An explicitly targeted session is always cleared, reporting the check finding even when nothing is missing.
		reason, _ := guided(prompt, pin, expected)
		out.Findings = append(out.Findings, &sessionsv1.PromptFinding{Id: id, Reason: cmp.Or(reason, "No missing tool guidance was found"),
			PromptChars: int64(utf8.RuneCountInString(prompt))})
	} else {
		of, args := "", []any{}
		if profile := request.GetProfile(); profile != "" {
			of, args = " WHERE s.profile = ?", []any{profile}
		}
		rows, err := db.QueryContext(ctx, `SELECT s.id, p.prompt, COALESCE(s.tool_names, '') FROM sessions s JOIN system_prompts p ON p.hash = s.system_prompt_hash`+
			of+` ORDER BY s.started_at`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, prompt, pin string
			if err := rows.Scan(&id, &prompt, &pin); err != nil {
				rows.Close()
				return nil, err
			}
			if strings.TrimSpace(prompt) == "" {
				continue
			}
			reason, readable := guided(prompt, pin, expected)
			finding := &sessionsv1.PromptFinding{Id: id, PromptChars: int64(utf8.RuneCountInString(prompt)), Reason: reason}
			switch {
			case !readable:
				out.Unverifiable = append(out.Unverifiable, finding)
			case reason != "":
				out.Findings = append(out.Findings, finding)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// guided checks prompt for the guidance expected for the tools in the JSON tool list pin. It returns what is wrong with the prompt, empty
// when nothing is missing, and false when the tool list is missing or unreadable, so the prompt cannot be checked.
func guided(prompt, pin string, expected func(tools []string) []string) (string, bool) {
	var tools []string
	if pin == "" || json.Unmarshal([]byte(pin), &tools) != nil {
		return "Saved tool list is missing or unreadable", false
	}
	var missing []string
	for _, text := range expected(tools) {
		if text = strings.TrimSpace(text); text != "" && !strings.Contains(prompt, text) {
			missing = append(missing, strs.Line(text))
		}
	}
	if len(missing) == 0 {
		return "", true
	}
	return "Missing guidance for configured tools: " + strings.Join(missing, ", "), true
}
