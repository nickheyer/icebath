package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Subagent records for every profile live in resumable_subagents: a parent resumes a child after it stops or its process exits, worktree
// cleanup preserves pinned rows, and the auto-resume scheduler stores bookkeeping in record_json. Each method performs one ledger write or
// read for one profile. Compare-and-swap writes verify the stored row and check parent status inside the same transaction, while deleted
// profiles skip writes. Pinned and due probes use read-only connections that never create the database file.

// subagents manages resumable subagent records across profiles.
type subagents struct{ s *store }

const (
	// subagentColumns selects resumable_subagents columns in the order scanSubagent expects.
	subagentColumns = `subagent_id, profile, state, pinned, COALESCE(stop_cause, ''), COALESCE(owner, ''), record_json, created_at, updated_at,
	expires_at`
	// subagentOwed matches records where the parent expects a completion report (auto_promised true and auto_gave_up unset).
	subagentOwed = `json_extract(record_json, '$.auto_promised') AND json_extract(record_json, '$.auto_gave_up') IS NULL`
	// subagentCancelDebt clears auto_promised when recording a cancellation.
	subagentCancelDebt = `'$.auto_promised', json('false')`
	// keepWaitingUnits filters async_delegations pruning for one profile: a unit stays while a due resumable or expired record still
	// points to unit_id, because child give-up failures route through that row.
	keepWaitingUnits = ` AND delegation_id NOT IN (SELECT json_extract(waiting.record_json, '$.unit_id') FROM resumable_subagents waiting
	WHERE waiting.profile = ? AND waiting.state IN ('resumable', 'expired') AND json_extract(waiting.record_json, '$.auto_promised')
	AND json_extract(waiting.record_json, '$.auto_gave_up') IS NULL AND json_extract(waiting.record_json, '$.unit_id') IS NOT NULL)`
	// subagentTimes accepts valid stored epoch seconds (0 to 4.2e9), rejecting strings or corrupted out-of-range numbers.
	subagentTimes = `BETWEEN 0.0 AND 4200000000.0`
	// subagentActive evaluates child.last_activity_at when within subagentTimes, or NULL.
	subagentActive = `CASE WHEN child.last_activity_at ` + subagentTimes + ` THEN child.last_activity_at END`
	// subagentNewest evaluates the latest trusted message timestamp for child, or NULL.
	subagentNewest = `(SELECT MAX(m.timestamp) FROM messages m WHERE m.session_id = child.id AND m.timestamp ` + subagentTimes + `)`
	// subagentStarted evaluates child.started_at when within subagentTimes, or NULL.
	subagentStarted = `CASE WHEN child.started_at ` + subagentTimes + ` THEN child.started_at END`
	// subagentChainStep finds the next continuation in a compression chain for a compressed parent, preferring re-compressed children,
	// then open children, then most recently active, latest started, and highest id. Parameters: parent id, profile, compression end
	// reason, continuation relation, compression end reason.
	subagentChainStep = `SELECT child.id FROM sessions parent JOIN sessions child ON child.parent_session_id = parent.id
	WHERE parent.id = ? AND parent.profile = ? AND parent.end_reason = ? AND child.relation = ? AND child.profile = parent.profile
	ORDER BY CASE WHEN child.end_reason = ? THEN 0 WHEN child.ended_at IS NULL THEN 1 ELSE 2 END,
	MAX(COALESCE(` + subagentActive + `, ` + subagentNewest + `, ` + subagentStarted + `), COALESCE(` + subagentNewest + `, ` + subagentActive + `, ` +
		subagentStarted + `)) DESC, child.started_at DESC, child.id DESC LIMIT 1`
)

const (
	// subagentPinnedWait is the busy timeout for read-only pinned subagent queries.
	subagentPinnedWait = 2 * time.Second
	// subagentOwedWait is the busy timeout for read-only due-subagent probes.
	subagentOwedWait = 5 * time.Second
)

// errSubagentRouteMoved rolls back a give-up when the target unit row changed after being read.
var errSubagentRouteMoved = errors.New("unit row changed before give-up could be recorded")

// Subagent returns the record for id in profile, or nil if missing.
func (f subagents) Subagent(ctx context.Context, profile, id string) (*authority.Subagent, error) {
	if err := subagentTexts("profile", profile, "subagent_id", id); err != nil {
		return nil, err
	}
	var row *authority.Subagent
	err := f.s.subagentRead(ctx, profile, func(ctx context.Context, q querier) error {
		var err error
		row, err = subagentRow(ctx, q, profile, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return row, nil
}

// InflightSubagents returns all running or claimed records in profile, oldest updated first, for boot recovery.
func (f subagents) InflightSubagents(ctx context.Context, profile string) ([]*authority.Subagent, error) {
	return f.list(ctx, profile, `profile = ? AND state IN ('running', 'claimed') ORDER BY updated_at, subagent_id`, profile)
}

// ContinuableSubagents returns ids of resumable records linked to unit, oldest created first.
func (f subagents) ContinuableSubagents(ctx context.Context, profile, unit string) ([]string, error) {
	if err := subagentTexts("profile", profile, "unit_id", unit); err != nil {
		return nil, err
	}
	var ids []string
	err := f.s.subagentRead(ctx, profile, func(ctx context.Context, q querier) error {
		ids = nil
		rows, err := q.QueryContext(ctx, `SELECT subagent_id FROM resumable_subagents WHERE profile = ? AND state = 'resumable'
			AND COALESCE(json_extract(record_json, '$.unit_id'), json_extract(record_json, '$.delegation_id')) = ? ORDER BY created_at, subagent_id`,
			profile, unit)
		if err != nil {
			return err
		}
		ids, err = collect(rows)
		return err
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// PinnedSubagents returns up to limit unexpired pinned records in resumable, superseded, running, or claimed state, newest updated first.
// Uses a read-only connection that never creates a missing database and returns nil on probe errors.
func (f subagents) PinnedSubagents(ctx context.Context, profile string, limit int, at time.Time) ([]*authority.Subagent, error) {
	if err := authority.Identity("profile", profile); err != nil {
		return nil, err
	}
	if limit < 1 || !f.s.registry.HasProfile(profile) {
		return nil, nil
	}
	var pinned []*authority.Subagent
	found, err := f.s.subagentProbe(ctx, subagentPinnedWait, func(db *sql.DB) error {
		var err error
		pinned, err = subagentRows(ctx, db, `profile = ? AND pinned = 1 AND state IN ('resumable', 'superseded', 'running', 'claimed')
			AND (expires_at IS NULL OR expires_at > ?) ORDER BY updated_at DESC, subagent_id DESC LIMIT ?`, profile, subagentClock(at), limit)
		return err
	})
	switch {
	case err != nil && ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		log.Debug().Err(err).Str("profile", profile).Msg("Failed to read pinned subagent records, returning empty slice")
		return nil, nil
	case !found:
		return nil, nil
	}
	return pinned, nil
}

// AutoResumeCandidates returns resumable and due expired records, oldest updated first, optionally filtered to due records.
func (f subagents) AutoResumeCandidates(ctx context.Context, profile string, owedOnly bool) ([]*authority.Subagent, error) {
	where := `profile = ? AND (state = 'resumable' OR (state = 'expired' AND ` + subagentOwed + `))`
	if owedOnly {
		where += ` AND ` + subagentOwed
	}
	return f.list(ctx, profile, where+` ORDER BY updated_at, subagent_id`, profile)
}

// HasOwedSubagents reports whether profile has any due resumable or expired record. Uses a read-only connection that never creates a
// missing database and returns true on probe failure so the write pass decides.
func (f subagents) HasOwedSubagents(ctx context.Context, profile string) (bool, error) {
	if err := authority.Identity("profile", profile); err != nil {
		return false, err
	}
	if !f.s.registry.HasProfile(profile) {
		return false, nil
	}
	owed := false
	found, err := f.s.subagentProbe(ctx, subagentOwedWait, func(db *sql.DB) error {
		var one int
		err := db.QueryRowContext(ctx, `SELECT 1 FROM resumable_subagents WHERE profile = ? AND state IN ('resumable', 'expired') AND `+
			subagentOwed+` LIMIT 1`, profile).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			owed = false
			return nil
		}
		owed = err == nil
		return err
	})
	switch {
	case err != nil && ctx.Err() != nil:
		return false, ctx.Err()
	case err != nil:
		log.Debug().Err(err).Str("profile", profile).Msg("Failed to probe pending subagent records, deferring to write pass")
		return true, nil
	}
	return found && owed, nil
}

// WaitingSubagents returns unexpired due resumable records, oldest updated first.
func (f subagents) WaitingSubagents(ctx context.Context, profile string, at time.Time) ([]*authority.Subagent, error) {
	return f.list(ctx, profile, `profile = ? AND state = 'resumable' AND `+subagentOwed+` AND (expires_at IS NULL OR expires_at > ?)
		ORDER BY updated_at, subagent_id`, profile, subagentClock(at))
}

// ParentSuperseded returns authority.ParentSupersededNote for the live tip of parent's compression chain, or "" if the parent is open.
func (f subagents) ParentSuperseded(ctx context.Context, profile, parent string) (string, error) {
	if err := authority.Identity("profile", profile); err != nil {
		return "", err
	}
	var note string
	err := f.s.subagentRead(ctx, profile, func(ctx context.Context, q querier) error {
		var err error
		note, err = subagentSuperseded(ctx, q, profile, parent)
		return err
	})
	if err != nil {
		return "", err
	}
	return note, nil
}

// DelegationRoute returns the async_delegations row for id in profile, or nil if missing.
func (f subagents) DelegationRoute(ctx context.Context, profile, id string) (*authority.DelegationRoute, error) {
	if err := subagentTexts("profile", profile, "delegation_id", id); err != nil {
		return nil, err
	}
	var route *authority.DelegationRoute
	err := f.s.subagentRead(ctx, profile, func(ctx context.Context, q querier) error {
		route = nil
		r := authority.DelegationRoute{ID: id}
		var task, result sql.NullString
		var dispatched, updated float64
		err := q.QueryRowContext(ctx, `SELECT origin_session, origin_ui_session_id, COALESCE(parent_session_id, ''), origin_session_id, task_json,
			result_json, dispatched_at, updated_at FROM async_delegations WHERE delegation_id = ? AND profile = ?`, id, profile).
			Scan(&r.SessionKey, &r.UISession, &r.Parent, &r.OriginSession, &task, &result, &dispatched, &updated)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		if r.Task, err = subagentStored("task_json", task); err != nil {
			return err
		}
		if r.Result, err = subagentStored("result_json", result); err != nil {
			return err
		}
		r.Dispatched, r.Updated = fromSeconds(dispatched), fromSeconds(updated)
		route = &r
		return nil
	})
	if err != nil {
		return nil, err
	}
	return route, nil
}

// PutSubagent writes the full row if the stored row matches expected (nil requires an empty slot), preserving created_at on update and
// applying limits if non-nil. Returns false if the row changed or the profile was removed, rejecting cross-profile id collisions.
func (f subagents) PutSubagent(ctx context.Context, profile, id string, write authority.SubagentWrite, expected *authority.Subagent,
	limits *authority.SubagentLimits, at time.Time) (bool, error) {
	if err := subagentChecks(profile, id, write); err != nil {
		return false, err
	}
	stamp := subagentClock(at)
	wrote := false
	ran, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		wrote = false
		row, err := subagentRow(ctx, tx, profile, id)
		if err != nil || !row.Equal(expected) {
			return err
		}
		if err := upsertSubagent(ctx, tx, profile, id, write, stamp); err != nil {
			return err
		}
		if limits != nil {
			if err := applySubagentLimits(ctx, tx, profile, *limits, stamp); err != nil {
				return err
			}
		}
		wrote = true
		return nil
	})
	if err != nil || !ran {
		return false, err
	}
	return wrote, nil
}

// StartAutoResumedRun writes the running record for a scheduled auto-resume after re-checking parent status. An unstarted automatic claim
// owned by owner succeeds if expected matches. If superseded, it marks the row superseded, refunds the attempt, and returns the
// cancellation. Stopped or superseded rows refund the attempt and return their note, and other states return record moved.
func (f subagents) StartAutoResumedRun(ctx context.Context, profile, id string, write authority.SubagentWrite, expected *authority.Subagent,
	owner string, at time.Time) (authority.AutoStart, error) {
	if err := subagentChecks(profile, id, write); err != nil {
		return authority.AutoStart{}, err
	}
	if err := authority.Identity("owner", owner); err != nil {
		return authority.AutoStart{}, err
	}
	stamp := subagentClock(at)
	var answer authority.AutoStart
	ran, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		answer = authority.AutoStart{}
		row, err := subagentRow(ctx, tx, profile, id)
		if err != nil {
			return err
		}
		var reason string
		switch {
		case row != nil && row.UnstartedAutoClaim() && row.Owner == owner:
			if reason, err = subagentSuperseded(ctx, tx, profile, row.Claim()); err != nil {
				return err
			}
			if reason == "" {
				if !row.Equal(expected) {
					return nil
				}
				if err := upsertSubagent(ctx, tx, profile, id, write, stamp); err != nil {
					return err
				}
				answer.Written = true
				return nil
			}
			note := authority.SubagentNote{Note: reason, State: authority.SubagentSuperseded, UnstartedClaim: true}
			if _, err := noteSubagentRow(ctx, tx, profile, id, note, stamp); err != nil {
				return err
			}
		case row != nil && row.State.Cancels():
			reason = row.Note()
			if reason == "" {
				reason = authority.ParentStopped
			}
		default:
			var state authority.SubagentState
			if row != nil {
				state = row.State
			}
			answer.Cancelled = authority.AutoResumeCancel(authority.RecordMoved(state))
			return nil
		}
		if err := refundSubagent(ctx, tx, profile, id); err != nil {
			return err
		}
		answer.Cancelled = authority.AutoResumeCancel(reason)
		return nil
	})
	if err != nil || !ran {
		return authority.AutoStart{}, err
	}
	return answer, nil
}

// CheckpointSubagent updates cwd, repo_baselines (defaulting nil to {}), and updated_at on a running row.
func (f subagents) CheckpointSubagent(ctx context.Context, profile, id, cwd string, baselines *jsonx.Object, at time.Time) (bool, error) {
	if err := subagentTexts("profile", profile, "subagent_id", id); err != nil {
		return false, err
	}
	kept, err := subagentJSON("repo_baselines", subagentObject(baselines), false)
	if err != nil {
		return false, err
	}
	stamp := subagentClock(at)
	changed := false
	ran, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		var err error
		changed, err = subagentChanged(tx.ExecContext(ctx, `UPDATE resumable_subagents SET record_json = json_set(record_json, '$.cwd', ?,
			'$.repo_baselines', json(?)), updated_at = ? WHERE subagent_id = ? AND profile = ? AND state = 'running'`, cwd, kept, stamp, id, profile))
		return err
	})
	if err != nil || !ran {
		return false, err
	}
	return changed, nil
}

// MarkShutdown sets stop_cause to authority.StopShutdown on all running rows owned by owner across active profiles without changing
// updated_at, returning the number of marked rows.
func (f subagents) MarkShutdown(ctx context.Context, owner string) (int, error) {
	if err := authority.Identity("owner", owner); err != nil {
		return 0, err
	}
	marked := 0
	err := f.s.writeWithin(ctx, authority.LedgerPatience, func(tx *sql.Tx) error {
		marked = 0
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT profile FROM resumable_subagents WHERE state = 'running' AND owner = ? ORDER BY profile`,
			owner)
		if err != nil {
			return err
		}
		profiles, err := collect(rows)
		if err != nil {
			return err
		}
		for _, profile := range profiles {
			if !f.s.registry.HasProfile(profile) {
				log.Debug().Str("profile", profile).Msg("Skipping shutdown mark for missing profile")
				continue
			}
			result, err := tx.ExecContext(ctx, `UPDATE resumable_subagents SET stop_cause = ? WHERE state = 'running' AND owner = ? AND profile = ?`,
				authority.StopShutdown, owner, profile)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			marked += int(n)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return marked, nil
}

// ApplySubagentLimits applies limits to profile and returns the resulting row for id, or nil if id is empty or missing.
func (f subagents) ApplySubagentLimits(ctx context.Context, profile string, limits authority.SubagentLimits, id string,
	at time.Time) (*authority.Subagent, error) {
	if err := authority.Identity("profile", profile); err != nil {
		return nil, err
	}
	if id != "" {
		if err := authority.Identity("subagent_id", id); err != nil {
			return nil, err
		}
	}
	stamp := subagentClock(at)
	var row *authority.Subagent
	ran, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		row = nil
		if err := applySubagentLimits(ctx, tx, profile, limits, stamp); err != nil || id == "" {
			return err
		}
		var err error
		row, err = subagentRow(ctx, tx, profile, id)
		return err
	})
	if err != nil || !ran {
		return nil, err
	}
	return row, nil
}

// ClaimSubagent transitions a row from expected state to claimed by owner, updating updated_at and clearing auto_promised.
func (f subagents) ClaimSubagent(ctx context.Context, profile, id string, from authority.SubagentState, owner string,
	at time.Time) (bool, error) {
	if err := subagentTexts("profile", profile, "subagent_id", id, "owner", owner); err != nil {
		return false, err
	}
	if err := from.Check("expected_state"); err != nil {
		return false, err
	}
	stamp := subagentClock(at)
	claimed := false
	ran, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		var err error
		claimed, err = subagentChanged(tx.ExecContext(ctx, `UPDATE resumable_subagents SET state = 'claimed', owner = ?, updated_at = ?,
			record_json = json_set(record_json, `+subagentCancelDebt+`) WHERE subagent_id = ? AND profile = ? AND state = ?`, owner, stamp, id,
			profile, string(from)))
		return err
	})
	if err != nil || !ran {
		return false, err
	}
	return claimed, nil
}

// HandBackSubagent returns a claimed row to state and removes auto_claim and auto_cancel without changing updated_at. If auto_cancel was
// recorded during the claim, it clears auto_promised and applies the cancelled state and note when returning to resumable.
func (f subagents) HandBackSubagent(ctx context.Context, profile, id string, state authority.SubagentState, promised *bool,
	owner string) error {
	if err := subagentTexts("profile", profile, "subagent_id", id); err != nil {
		return err
	}
	if err := state.Check("state"); err != nil {
		return err
	}
	if owner != "" {
		if err := authority.Identity("owner", owner); err != nil {
			return err
		}
	}
	_, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		mine, where := "", []any{id, profile}
		if owner != "" {
			mine, where = " AND owner = ?", append(where, owner)
		}
		var cancelled, cancelNote any
		err := tx.QueryRowContext(ctx, `SELECT json_extract(record_json, '$.auto_cancel.state'), json_extract(record_json, '$.auto_cancel.note')
			FROM resumable_subagents WHERE subagent_id = ? AND profile = ? AND state = 'claimed'`+mine, where...).Scan(&cancelled, &cancelNote)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		target, record, params, unpin, hand := string(state), "record_json", []any{}, "", promised
		// Parent cancelled this child during a manual claim, so suppress auto-resume and reporting.
		if jsonx.Truthy(cancelled) {
			hand = new(bool)
			if state == authority.SubagentResumable {
				target, record, params = jsonx.Text(cancelled), `json_set(record_json, '$.auto_note', ?)`, []any{cancelNote}
				if target == string(authority.SubagentStopped) {
					unpin = ", pinned = 0"
				}
			}
		}
		if hand != nil {
			record, params = `json_set(`+record+`, '$.auto_promised', json(?))`, append(params, strconv.FormatBool(*hand))
		}
		args := append(append(params, target), where...)
		_, err = tx.ExecContext(ctx, `UPDATE resumable_subagents SET record_json = json_remove(`+record+`, '$.auto_claim', '$.auto_cancel'),
			state = ?`+unpin+` WHERE subagent_id = ? AND profile = ? AND state = 'claimed'`+mine, args...)
		return err
	})
	return err
}

// NoteSubagent stores note.Note in auto_note, removes auto_claim, updates updated_at, and optionally transitions state.
func (f subagents) NoteSubagent(ctx context.Context, profile, id string, note authority.SubagentNote, at time.Time) (bool, error) {
	if err := subagentTexts("profile", profile, "subagent_id", id); err != nil {
		return false, err
	}
	if note.State != "" {
		if err := note.State.Check("state"); err != nil {
			return false, err
		}
	}
	for _, from := range note.From {
		if err := from.Check("from_states"); err != nil {
			return false, err
		}
	}
	stamp := subagentClock(at)
	changed := false
	ran, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		var err error
		changed, err = noteSubagentRow(ctx, tx, profile, id, note, stamp)
		return err
	})
	if err != nil || !ran {
		return false, err
	}
	return changed, nil
}

// CancelExpiredSubagent stores note in auto_note, clears auto_promised, and updates updated_at on a due expired row.
func (f subagents) CancelExpiredSubagent(ctx context.Context, profile, id, note string, at time.Time) (bool, error) {
	if err := subagentTexts("profile", profile, "subagent_id", id); err != nil {
		return false, err
	}
	stamp := subagentClock(at)
	changed := false
	ran, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		var err error
		changed, err = cancelSubagentDebt(ctx, tx, profile, id, note, stamp)
		return err
	})
	if err != nil || !ran {
		return false, err
	}
	return changed, nil
}

// CancelManualClaim records a pending cancellation on a manually claimed row (no auto_claim) for hand-back to apply. Requires state
// stopped or superseded.
func (f subagents) CancelManualClaim(ctx context.Context, profile, id string, state authority.SubagentState, note string,
	at time.Time) (bool, error) {
	if err := subagentTexts("profile", profile, "subagent_id", id); err != nil {
		return false, err
	}
	if !state.Cancels() {
		return false, fault.Refuse(fault.ReasonInvalidParams, "state", "state must be stopped or superseded")
	}
	stamp := subagentClock(at)
	changed := false
	ran, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		var err error
		changed, err = cancelSubagentClaim(ctx, tx, profile, id, state, note, stamp)
		return err
	})
	if err != nil || !ran {
		return false, err
	}
	return changed, nil
}

// ClaimAutoResume atomically checks parent status and claims an eligible resumable record for owner, incrementing auto_attempts and
// setting auto_claim. Marks the row superseded instead if the parent ended or disappeared.
func (f subagents) ClaimAutoResume(ctx context.Context, profile, id string, attempts int, parent, owner string,
	at time.Time) (authority.AutoResumeClaim, error) {
	if err := subagentTexts("profile", profile, "subagent_id", id, "owner", owner); err != nil {
		return authority.AutoResumeClaim{}, err
	}
	stamp := subagentClock(at)
	var answer authority.AutoResumeClaim
	ran, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		answer = authority.AutoResumeClaim{}
		row, err := subagentRow(ctx, tx, profile, id)
		if err != nil || row == nil || row.State != authority.SubagentResumable || jsonx.Truthy(row.Document.Value(authority.AutoOffKey)) ||
			!jsonx.Truthy(row.Document.Value(authority.AutoPromisedKey)) {
			return err
		}
		spent, err := row.Attempts()
		if err != nil || spent != attempts || attempts >= authority.AutoResumeMax {
			return err
		}
		reason, err := subagentSuperseded(ctx, tx, profile, parent)
		if err != nil {
			return err
		}
		if reason != "" {
			note := authority.SubagentNote{Note: reason, State: authority.SubagentSuperseded,
				From: []authority.SubagentState{authority.SubagentResumable}}
			if _, err := noteSubagentRow(ctx, tx, profile, id, note, stamp); err != nil {
				return err
			}
			answer.Superseded = reason
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE resumable_subagents SET state = 'claimed', owner = ?, updated_at = ?, record_json = json_set(record_json,
			'$.auto_attempts', ?, '$.auto_last_at', ?, '$.auto_claim', ?) WHERE subagent_id = ? AND profile = ? AND state = 'resumable'`,
			owner, stamp, attempts+1, stamp, parent, id, profile); err != nil {
			return err
		}
		answer.Record, err = subagentRow(ctx, tx, profile, id)
		return err
	})
	if err != nil || !ran {
		return authority.AutoResumeClaim{}, err
	}
	return answer, nil
}

// ConfirmAutoStart verifies before dispatch that an unstarted auto-claim still exists and its parent is open, marking it superseded if
// the parent ended.
func (f subagents) ConfirmAutoStart(ctx context.Context, profile, id string) (string, error) {
	if err := subagentTexts("profile", profile, "subagent_id", id); err != nil {
		return "", err
	}
	answer := authority.AutoResumeCancelled
	ran, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		answer = authority.AutoResumeCancelled
		row, err := subagentRow(ctx, tx, profile, id)
		if err != nil || !row.UnstartedAutoClaim() {
			return err
		}
		reason, err := subagentSuperseded(ctx, tx, profile, row.Claim())
		if err != nil {
			return err
		}
		if reason != "" {
			note := authority.SubagentNote{Note: reason, State: authority.SubagentSuperseded, UnstartedClaim: true}
			if _, err := noteSubagentRow(ctx, tx, profile, id, note, now()); err != nil {
				return err
			}
			answer = authority.AutoResumeCancel(reason)
			return nil
		}
		answer = ""
		return nil
	})
	switch {
	case err != nil:
		return "", err
	case !ran:
		return authority.AutoResumeCancelled, nil
	}
	return answer, nil
}

// SettleAutoRefusal settles a pre-run auto-resume refusal without changing updated_at, clearing auto_claim and returning rows claimed by
// owner to resumable.
func (f subagents) SettleAutoRefusal(ctx context.Context, profile, id string, kind authority.AutoRefusal, attempts int, note,
	owner string) error {
	if err := subagentTexts("profile", profile, "subagent_id", id, "owner", owner); err != nil {
		return err
	}
	if err := kind.Check("kind"); err != nil {
		return err
	}
	var record string
	var params []any
	switch kind {
	case authority.AutoRefusalCancelled:
		// Parent already updated this row, so restore only the attempt count.
		record, params = `json_set(record_json, '$.auto_attempts', ?)`, []any{attempts}
	case authority.AutoRefusalTransient:
		record, params = `json_set(record_json, '$.auto_attempts', ?, '$.auto_note', ?)`, []any{attempts, note}
	default:
		record, params = `json_set(record_json, '$.auto_off', ?, '$.auto_note', ?)`, []any{note, note}
	}
	_, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		args := append(append([]any{}, params...), owner, id, profile)
		_, err := tx.ExecContext(ctx, `UPDATE resumable_subagents SET record_json = json_remove(`+record+`, '$.auto_claim'),
			state = CASE WHEN state = 'claimed' AND owner = ? THEN 'resumable' ELSE state END WHERE subagent_id = ? AND profile = ?`, args...)
		return err
	})
	return err
}

// GiveUpAutoResume marks a due resumable or expired record as given up and atomically inserts a pending failed completion row in
// async_delegations if the unit route still matches.
func (f subagents) GiveUpAutoResume(ctx context.Context, profile, id, reason string, completion *authority.GaveUpCompletion,
	at time.Time) (authority.GiveUp, error) {
	if err := subagentTexts("profile", profile, "subagent_id", id); err != nil {
		return "", err
	}
	var failed *subagentCompletion
	if completion != nil {
		var err error
		if failed, err = prepareSubagentCompletion(completion); err != nil {
			return "", err
		}
	}
	stamp := subagentClock(at)
	outcome := authority.GiveUpNotOwed
	ran, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		outcome = authority.GiveUpNotOwed
		// Debt was already cleared after the caller read this record.
		marked, err := subagentChanged(tx.ExecContext(ctx, `UPDATE resumable_subagents SET record_json = json_set(record_json, '$.auto_gave_up', ?,
			'$.auto_off', ?, '$.auto_note', ?), updated_at = ? WHERE subagent_id = ? AND profile = ? AND state IN ('resumable', 'expired') AND `+
			subagentOwed, reason, reason, reason, stamp, id, profile))
		if err != nil || !marked {
			return err
		}
		outcome = authority.GiveUpNoRoute
		if failed == nil {
			return nil
		}
		// Waiting child unit rows remain during prune because only nested or joined children miss a route.
		var updated float64
		err = tx.QueryRowContext(ctx, `SELECT updated_at FROM async_delegations WHERE delegation_id = ? AND profile = ?`, completion.Unit, profile).
			Scan(&updated)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		case !fromSeconds(updated).Equal(completion.UnitUpdated):
			return errSubagentRouteMoved
		}
		if err := failed.insert(ctx, tx, profile, stamp); err != nil {
			return err
		}
		outcome = authority.GiveUpRecorded
		return nil
	})
	switch {
	case errors.Is(err, errSubagentRouteMoved):
		return authority.GiveUpRouteMoved, nil
	case err != nil:
		return "", err
	case !ran:
		return authority.GiveUpNotOwed, nil
	}
	return outcome, nil
}

// SupersedeSubagents marks claimed, resumable (only due if promisedOnly), and due expired records matching scope as superseded or
// cancelled. Returns the number of changed rows.
func (f subagents) SupersedeSubagents(ctx context.Context, profile, note string, scope authority.SupersedeScope,
	promisedOnly bool) (int, error) {
	if err := authority.Identity("profile", profile); err != nil {
		return 0, err
	}
	var selectors []string
	args := []any{profile}
	picks := [][2]string{{"origin_session", scope.SessionKey}, {"origin_ui_session_id", scope.UISession}, {"parent_session_id", scope.Parent}}
	for _, pick := range picks {
		if pick[1] != "" {
			selectors, args = append(selectors, pick[0]+" = ?"), append(args, pick[1])
		}
	}
	if len(selectors) == 0 {
		return 0, nil
	}
	owedOnly := ""
	if promisedOnly {
		owedOnly = ` AND ` + subagentOwed
	}
	changed := 0
	ran, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		changed = 0
		stamp := now()
		rows, err := tx.QueryContext(ctx, `SELECT delegation_id FROM async_delegations WHERE profile = ? AND (`+strings.Join(selectors, " OR ")+`)`,
			args...)
		if err != nil {
			return err
		}
		ids, err := collect(rows)
		if err != nil {
			return err
		}
		units := map[string]bool{}
		for _, id := range ids {
			units[id] = true
		}
		candidates, err := tx.QueryContext(ctx, `SELECT subagent_id, json_extract(record_json, '$.unit_id') FROM resumable_subagents WHERE profile = ?
			AND (state = 'claimed' OR (state = 'resumable'`+owedOnly+`) OR (state = 'expired' AND `+subagentOwed+`)) ORDER BY subagent_id`, profile)
		if err != nil {
			return err
		}
		var chosen []string
		for candidates.Next() {
			var id string
			var unit any
			if err := candidates.Scan(&id, &unit); err != nil {
				candidates.Close()
				return err
			}
			if text, ok := unit.(string); ok && units[text] {
				chosen = append(chosen, id)
			}
		}
		candidates.Close()
		if err := candidates.Err(); err != nil {
			return err
		}
		superseded := authority.SubagentNote{Note: note, State: authority.SubagentSuperseded,
			From: []authority.SubagentState{authority.SubagentResumable}, UnstartedClaim: true}
		for _, id := range chosen {
			done, err := noteSubagentRow(ctx, tx, profile, id, superseded, stamp)
			if err == nil && !done {
				done, err = cancelSubagentDebt(ctx, tx, profile, id, note, stamp)
			}
			if err == nil && !done {
				done, err = cancelSubagentClaim(ctx, tx, profile, id, authority.SubagentSuperseded, note, stamp)
			}
			if err != nil {
				return err
			}
			if done {
				changed++
			}
		}
		return nil
	})
	if err != nil || !ran {
		return 0, err
	}
	return changed, nil
}

// DismissSubagent stops a waiting child if the row matches expected, recording a pending stop on a manual claim or stopping and
// unpinning otherwise.
func (f subagents) DismissSubagent(ctx context.Context, profile string, expected *authority.Subagent, note string,
	at time.Time) (authority.Dismissal, error) {
	if expected == nil {
		return "", fault.Refuse(fault.ReasonInvalidParams, "subagent_id", "dismissal requires an expected record")
	}
	if err := subagentTexts("profile", profile, "subagent_id", expected.ID); err != nil {
		return "", err
	}
	stamp := subagentClock(at)
	var answer authority.Dismissal
	ran, err := f.s.subagentWrite(ctx, profile, func(tx *sql.Tx) error {
		answer = ""
		row, err := subagentRow(ctx, tx, profile, expected.ID)
		if err != nil || row == nil || !row.Equal(expected) {
			return err
		}
		if row.State == authority.SubagentClaimed && !row.UnstartedAutoClaim() {
			// Manual continue is running, so hand-back applies the stopped state if that continue is refused.
			done, err := cancelSubagentClaim(ctx, tx, profile, row.ID, authority.SubagentStopped, note, stamp)
			if done {
				answer = authority.DismissRecorded
			}
			return err
		}
		stopped := authority.SubagentNote{Note: note, State: authority.SubagentStopped, Unpin: true,
			From: []authority.SubagentState{authority.SubagentResumable, authority.SubagentSuperseded}, UnstartedClaim: true}
		done, err := noteSubagentRow(ctx, tx, profile, row.ID, stopped, stamp)
		if err == nil && !done {
			done, err = cancelSubagentDebt(ctx, tx, profile, row.ID, note, stamp)
		}
		if done {
			answer = authority.Dismissed
		}
		return err
	})
	if err != nil || !ran {
		return "", err
	}
	return answer, nil
}

// list returns rows matching where for profile, or nil if profile does not exist.
func (f subagents) list(ctx context.Context, profile, where string, args ...any) ([]*authority.Subagent, error) {
	if err := authority.Identity("profile", profile); err != nil {
		return nil, err
	}
	var rows []*authority.Subagent
	err := f.s.subagentRead(ctx, profile, func(ctx context.Context, q querier) error {
		var err error
		rows, err = subagentRows(ctx, q, where, args...)
		return err
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// recoverSubagents applies boot recovery updates for inflight records still owned by their dead owner (or unowned when recovery.Owner is
// empty).
func (s *store) recoverSubagents(ctx context.Context, tx *sql.Tx, profile string, recoveries []authority.SubagentRecovery,
	limits *authority.SubagentLimits, at float64) error {
	for _, recovery := range recoveries {
		if err := subagentChecks(profile, recovery.ID, recovery.Write); err != nil {
			return err
		}
		if recovery.Owner == "" {
			continue
		}
		if err := authority.Identity("owner", recovery.Owner); err != nil {
			return err
		}
	}
	for _, recovery := range recoveries {
		var state string
		var owner sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT state, owner FROM resumable_subagents WHERE subagent_id = ? AND profile = ?`, recovery.ID, profile).
			Scan(&state, &owner)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			continue
		case err != nil:
			return err
		case !authority.SubagentState(state).Inflight() || owner.String != recovery.Owner:
			continue
		}
		if err := upsertSubagent(ctx, tx, profile, recovery.ID, recovery.Write, at); err != nil {
			return err
		}
		if limits != nil {
			if err := applySubagentLimits(ctx, tx, profile, *limits, at); err != nil {
				return err
			}
		}
	}
	return nil
}

// clearSubagents deletes all subagent records for a removed profile.
func clearSubagents(ctx context.Context, tx *sql.Tx, profile string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM resumable_subagents WHERE profile = ?`, profile)
	return err
}

// moveSubagents updates profile on subagent records for a renamed profile.
func moveSubagents(ctx context.Context, tx *sql.Tx, old, renamed string) error {
	_, err := tx.ExecContext(ctx, `UPDATE resumable_subagents SET profile = ? WHERE profile = ?`, renamed, old)
	return err
}

// subagentWrite runs fn in a ledger write transaction while profile exists, returning whether fn ran in the committed attempt.
func (s *store) subagentWrite(ctx context.Context, profile string, fn func(tx *sql.Tx) error) (bool, error) {
	present := s.registry.HasProfile(profile)
	if present {
		err := s.writeWithin(ctx, authority.LedgerPatience, func(tx *sql.Tx) error {
			if present = s.registry.HasProfile(profile); !present {
				return nil
			}
			return fn(tx)
		})
		if err != nil {
			return false, err
		}
	}
	if !present {
		log.Debug().Str("profile", profile).Msg("Skipped resumable subagent write because profile no longer exists")
	}
	return present, nil
}

// subagentRead runs fn on a store reader within ledger patience, returning immediately if profile is missing.
func (s *store) subagentRead(ctx context.Context, profile string, fn func(ctx context.Context, q querier) error) error {
	if !s.registry.HasProfile(profile) {
		return nil
	}
	return s.readWithin(ctx, authority.LedgerPatience, func(q querier) error {
		return fn(ctx, q)
	})
}

// subagentProbe opens a read-only connection that never creates a missing database file and tracks it as an open descriptor.
func (s *store) subagentProbe(ctx context.Context, wait time.Duration, read func(db *sql.DB) error) (bool, error) {
	path, err := s.file()
	if err != nil {
		return true, err
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return true, err
	}
	query := url.Values{"mode": {"ro"}, "_pragma": {fmt.Sprintf("busy_timeout(%d)", wait.Milliseconds()), "query_only(1)"}}
	address, err := sqlitex.URI(path, query.Encode())
	if err != nil {
		return true, err
	}
	defer trackRepair(path)()
	db, err := sql.Open("sqlite", address)
	if err != nil {
		return true, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := read(db); err != nil {
		noteDamage(path, err)
		return true, err
	}
	return true, nil
}

// scanSubagent scans a row selected with subagentColumns and decodes record_json as a JSON object.
func scanSubagent(scan func(dest ...any) error) (*authority.Subagent, error) {
	var r authority.Subagent
	var state, record string
	var pinned int64
	var created, updated float64
	var expires sql.NullFloat64
	if err := scan(&r.ID, &r.Profile, &state, &pinned, &r.StopCause, &r.Owner, &record, &created, &updated, &expires); err != nil {
		return nil, err
	}
	if record == "" {
		record = "{}"
	}
	value, err := jsonx.DecodeLoose([]byte(record))
	document, object := value.(*jsonx.Object)
	if err != nil || !object {
		return nil, fault.Refuse(fault.ReasonStorageUnavailable, "record_json", "stored subagent run record is not a JSON object")
	}
	r.State, r.Pinned, r.Document = authority.SubagentState(state), pinned != 0, document
	r.Created, r.Updated = fromSeconds(created), fromSeconds(updated)
	if expires.Valid {
		r.Expires = fromSeconds(expires.Float64)
	}
	return &r, nil
}

// subagentRow returns the record for id in profile, or nil if missing.
func subagentRow(ctx context.Context, q querier, profile, id string) (*authority.Subagent, error) {
	row, err := scanSubagent(q.QueryRowContext(ctx, `SELECT `+subagentColumns+` FROM resumable_subagents WHERE subagent_id = ? AND profile = ?`,
		id, profile).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return row, err
}

// subagentRows returns all rows matching where.
func subagentRows(ctx context.Context, q querier, where string, args ...any) ([]*authority.Subagent, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+subagentColumns+` FROM resumable_subagents WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*authority.Subagent
	for rows.Next() {
		row, err := scanSubagent(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// upsertSubagent inserts or updates a subagent row for profile, preserving created_at on update and rejecting cross-profile id collisions.
func upsertSubagent(ctx context.Context, tx *sql.Tx, profile, id string, write authority.SubagentWrite, at float64) error {
	record, err := subagentJSON("document", write.Record(), true)
	if err != nil {
		return err
	}
	var expires any
	if !write.Expires.IsZero() {
		expires = seconds(write.Expires)
	}
	written, err := tx.ExecContext(ctx, `INSERT INTO resumable_subagents (subagent_id, profile, state, pinned, stop_cause, owner, record_json,
		created_at, updated_at, expires_at) VALUES (?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?) ON CONFLICT(subagent_id) DO UPDATE SET
		state = excluded.state, pinned = excluded.pinned, stop_cause = excluded.stop_cause, owner = excluded.owner, record_json = excluded.record_json,
		updated_at = excluded.updated_at, expires_at = excluded.expires_at WHERE resumable_subagents.profile = excluded.profile`,
		id, profile, string(write.State), boolInt(write.Pinned), write.StopCause, write.Owner, record, at, at, expires)
	if err != nil {
		return err
	}
	n, err := written.RowsAffected()
	switch {
	case err != nil:
		return err
	case n == 0:
		return fault.Refuse(fault.ReasonAdmissionConflict, "subagent_id", "another profile owns this subagent id")
	}
	return nil
}

// applySubagentLimits expires finished rows past expires_at, deletes unowed expired rows past the retention horizon, and unpins oldest
// rows beyond the cap.
func applySubagentLimits(ctx context.Context, tx *sql.Tx, profile string, limits authority.SubagentLimits, at float64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE resumable_subagents SET pinned = 0, state = 'expired' WHERE profile = ? AND expires_at IS NOT NULL
		AND expires_at <= ? AND state IN ('resumable', 'completed', 'stopped', 'superseded')`, profile, at); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM resumable_subagents WHERE profile = ? AND state = 'expired' AND updated_at < ?
		AND NOT COALESCE((`+subagentOwed+`), 0)`, profile, at-limits.Horizon().Seconds()); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE resumable_subagents SET pinned = 0 WHERE profile = ? AND pinned = 1 AND subagent_id NOT IN (
		SELECT subagent_id FROM resumable_subagents WHERE profile = ? AND pinned = 1 ORDER BY updated_at DESC, subagent_id DESC LIMIT ?)`,
		profile, profile, limits.Cap())
	return err
}

// noteSubagentRow updates auto_note, removes auto_claim, stamps updated_at, and optionally updates state and pinned.
func noteSubagentRow(ctx context.Context, tx *sql.Tx, profile, id string, note authority.SubagentNote, at float64) (bool, error) {
	record := `json_set(record_json, '$.auto_note', ?)`
	if note.State.Cancels() {
		record = `json_set(record_json, '$.auto_note', ?, ` + subagentCancelDebt + `)`
	}
	sets, args := `record_json = json_remove(`+record+`, '$.auto_claim'), updated_at = ?`, []any{note.Note, at}
	if note.State != "" {
		sets += `, state = ?`
		if note.Unpin {
			sets += `, pinned = 0`
		}
		args = append(args, string(note.State))
	}
	admits := "0"
	if len(note.From) > 0 {
		admits = `state IN (` + marks(len(note.From)) + `)`
	}
	if note.UnstartedClaim {
		admits += ` OR (state = 'claimed' AND json_extract(record_json, '$.auto_claim') IS NOT NULL)`
	}
	args = append(args, id, profile)
	for _, from := range note.From {
		args = append(args, string(from))
	}
	return subagentChanged(tx.ExecContext(ctx, `UPDATE resumable_subagents SET `+sets+` WHERE subagent_id = ? AND profile = ? AND (`+admits+`)`,
		args...))
}

// cancelSubagentDebt clears auto_promised and sets auto_note on a due expired row.
func cancelSubagentDebt(ctx context.Context, tx *sql.Tx, profile, id, note string, at float64) (bool, error) {
	return subagentChanged(tx.ExecContext(ctx, `UPDATE resumable_subagents SET record_json = json_set(record_json, '$.auto_note', ?, `+
		subagentCancelDebt+`), updated_at = ? WHERE subagent_id = ? AND profile = ? AND state = 'expired' AND `+subagentOwed, note, at, id, profile))
}

// cancelSubagentClaim stores auto_cancel on a manually claimed row for HandBackSubagent to apply.
func cancelSubagentClaim(ctx context.Context, tx *sql.Tx, profile, id string, state authority.SubagentState, note string,
	at float64) (bool, error) {
	return subagentChanged(tx.ExecContext(ctx, `UPDATE resumable_subagents SET record_json = json_set(record_json, '$.auto_cancel',
		json_object('state', ?, 'note', ?)), updated_at = ? WHERE subagent_id = ? AND profile = ? AND state = 'claimed'
		AND json_extract(record_json, '$.auto_claim') IS NULL`, string(state), note, at, id, profile))
}

// refundSubagent decrements auto_attempts by 1, floored at 0.
func refundSubagent(ctx context.Context, tx *sql.Tx, profile, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE resumable_subagents SET record_json = json_set(record_json, '$.auto_attempts',
		MAX(COALESCE(json_extract(record_json, '$.auto_attempts'), 1) - 1, 0)) WHERE subagent_id = ? AND profile = ?`, id, profile)
	return err
}

// subagentSuperseded walks up to sessions.ChainLimit continuations from parent and returns why the parent no longer wants child resumption.
func subagentSuperseded(ctx context.Context, q querier, profile, parent string) (string, error) {
	if parent == "" {
		return authority.ParentSupersededNote("", false), nil
	}
	tip, seen := parent, map[string]bool{parent: true}
	for range sessions.ChainLimit {
		var child sql.NullString
		err := q.QueryRowContext(ctx, subagentChainStep, tip, profile, sessions.EndCompression, sessions.RelationContinuation,
			sessions.EndCompression).Scan(&child)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return "", err
		}
		if child.String == "" || seen[child.String] {
			break
		}
		seen[child.String], tip = true, child.String
	}
	var ended sql.NullFloat64
	var reason sql.NullString
	err := q.QueryRowContext(ctx, `SELECT ended_at, end_reason FROM sessions WHERE id = ? AND profile = ?`, tip, profile).Scan(&ended, &reason)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return authority.ParentSupersededNote("", false), nil
	case err != nil:
		return "", err
	case !ended.Valid:
		return authority.ParentSupersededNote("", true), nil
	}
	return authority.ParentSupersededNote(reason.String, true), nil
}

// subagentCompletion stores validated fields for inserting a failed completion row into async_delegations.
type subagentCompletion struct {
	id, owner                             string
	sessionKey, uiSession, parent, origin any
	dispatched, completed                 any
	event, result, task                   string
}

// prepareSubagentCompletion validates and encodes fields from c for async_delegations.
func prepareSubagentCompletion(c *authority.GaveUpCompletion) (*subagentCompletion, error) {
	if err := subagentTexts("unit_id", c.Unit, "delegation_id", c.ID(), "owner", c.Owner); err != nil {
		return nil, err
	}
	p := &subagentCompletion{id: c.ID(), owner: c.Owner}
	for _, value := range []struct {
		key   string
		into  *any
		empty any
	}{
		{"session_key", &p.sessionKey, ""}, {"origin_ui_session_id", &p.uiSession, ""}, {"origin_session_id", &p.origin, ""},
		{"dispatched_at", &p.dispatched, nil}, {"completed_at", &p.completed, nil},
	} {
		v := c.Event.Value(value.key)
		if !jsonx.Truthy(v) {
			*value.into = value.empty
			continue
		}
		bound, err := subagentBound(value.key, v)
		if err != nil {
			return nil, err
		}
		*value.into = bound
	}
	var err error
	if p.parent, err = subagentBound("parent_session_id", c.Event.Value("parent_session_id")); err != nil {
		return nil, err
	}
	if p.event, err = subagentJSON("event", c.Event, false); err != nil {
		return nil, err
	}
	if p.result, err = subagentJSON("result", c.Result, false); err != nil {
		return nil, err
	}
	if p.task, err = subagentJSON("task", c.Task(), false); err != nil {
		return nil, err
	}
	return p, nil
}

// insert adds the failed completion row as pending with 0 delivery attempts, rejecting cross-profile delegation_id collisions.
func (p *subagentCompletion) insert(ctx context.Context, tx *sql.Tx, profile string, at float64) error {
	var held string
	switch err := tx.QueryRowContext(ctx, `SELECT profile FROM async_delegations WHERE delegation_id = ?`, p.id).Scan(&held); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case held != profile:
		return fault.Refuse(fault.ReasonAdmissionConflict, "delegation_id", "another profile owns this delegation id")
	}
	dispatched, completed := p.dispatched, p.completed
	if dispatched == nil {
		dispatched = at
	}
	if completed == nil {
		completed = at
	}
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO async_delegations (delegation_id, profile, origin_session, origin_ui_session_id,
		parent_session_id, state, dispatched_at, completed_at, updated_at, event_json, result_json, delivery_state, delivery_attempts, owner,
		task_json, origin_session_id) VALUES (?, ?, ?, ?, ?, 'failed', ?, ?, ?, ?, ?, 'pending', 0, ?, ?, ?)`,
		p.id, profile, p.sessionKey, p.uiSession, p.parent, dispatched, completed, at, p.event, p.result, p.owner, p.task, p.origin)
	return err
}

// subagentBound converts a JSON event value into an SQLite parameter, rejecting oversized integers, arrays, and objects.
func subagentBound(field string, v any) (any, error) {
	switch jsonx.KindOf(v) {
	case jsonx.KindNone:
		return nil, nil
	case jsonx.KindStr:
		if text, err := jsonx.PyStr(v); err == nil {
			return text, nil
		}
	case jsonx.KindBool, jsonx.KindInt:
		if n, err := jsonx.PyInt(v); err == nil && n.IsInt64() {
			return n.Int64(), nil
		}
	case jsonx.KindFloat:
		if x, err := jsonx.PyFloat(v); err == nil {
			return x, nil
		}
	}
	return nil, fault.Refuse(fault.ReasonInvalidParams, field, "value must be a string, number, boolean, or null")
}

// subagentTexts validates each field/value pair with authority.Identity.
func subagentTexts(pairs ...string) error {
	for i := 0; i+1 < len(pairs); i += 2 {
		if err := authority.Identity(pairs[i], pairs[i+1]); err != nil {
			return err
		}
	}
	return nil
}

// subagentChecks validates profile, id, state, and optional owner.
func subagentChecks(profile, id string, write authority.SubagentWrite) error {
	if err := subagentTexts("profile", profile, "subagent_id", id); err != nil {
		return err
	}
	if err := write.State.Check("state"); err != nil {
		return err
	}
	if write.Owner != "" {
		return authority.Identity("owner", write.Owner)
	}
	return nil
}

// subagentChanged reports whether the SQL result affected exactly one row.
func subagentChanged(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// subagentClock returns at as epoch seconds, or the current time if zero.
func subagentClock(at time.Time) float64 {
	if at.IsZero() {
		return now()
	}
	return seconds(at)
}

// subagentJSON encodes v as JSON, falling back to ASCII escaping if lone surrogates produce invalid UTF-8.
func subagentJSON(field string, v any, unicode bool) (string, error) {
	text, err := jsonx.Dumps(v, jsonx.Style{Unicode: unicode})
	if err == nil && !utf8.Valid(text) {
		text, err = jsonx.Dumps(v, jsonx.Style{})
	}
	if err != nil {
		return "", fault.Refuse(fault.ReasonInvalidParams, field, "value cannot be encoded as JSON")
	}
	return string(text), nil
}

// subagentObject returns o, or an empty object if nil.
func subagentObject(o *jsonx.Object) *jsonx.Object {
	if o == nil {
		return jsonx.NewObject()
	}
	return o
}

// subagentStored decodes a nullable JSON column from the delegation ledger, or nil if empty.
func subagentStored(field string, text sql.NullString) (any, error) {
	if !text.Valid || text.String == "" {
		return nil, nil
	}
	value, err := jsonx.DecodeLoose([]byte(text.String))
	if err != nil {
		return nil, fault.Refuse(fault.ReasonStorageUnavailable, field, "stored delegation ledger value is not valid JSON")
	}
	return value, nil
}
