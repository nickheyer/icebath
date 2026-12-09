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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// The subagent records of every profile are the rows of resumable_subagents: a parent continues a child from its row after the child
// stopped or the process that ran it ended, the worktree sweep keeps the worktrees of the pinned rows, and the scheduler of the automatic
// resume keeps its bookkeeping in the run record. Each verb is one ledger write or one read of one profile. A write that the caller
// computed from a row it read applies only while the stored row still equals that row, compared inside the write, and whether the parent
// still wants its child is read inside the same write. A profile that no longer exists gets nothing written. The pinned read and the owed
// probe read through a connection of their own that can't write and never creates the database file

// subagents is the facet that keeps the resumable subagent records of every profile
type subagents struct{ s *store }

const (
	// subagentColumns selects a row of resumable_subagents in the order scanSubagent reads
	subagentColumns = `subagent_id, profile, state, pinned, COALESCE(stop_cause, ''), COALESCE(owner, ''), record_json, created_at, updated_at,
	expires_at`
	// subagentOwed holds for a record whose parent is owed exactly one report: its stop promised an automatic resume, and no give-up was
	// recorded since
	subagentOwed = `json_extract(record_json, '$.auto_promised') AND json_extract(record_json, '$.auto_gave_up') IS NULL`
	// subagentCancelDebt is the json_set pair that clears the debt of a record in the write that records the cancel: auto_promised false
	subagentCancelDebt = `'$.auto_promised', json('false')`
	// keepWaitingUnits ends the condition of a prune of async_delegations, with one argument, the profile: a unit row stays while an owed
	// resumable or expired record of the profile reports on it at unit_id. A unit whose child waits is often delivered already, the first
	// kind a prune deletes, and the give-up failure of the child is routed through that row
	keepWaitingUnits = ` AND delegation_id NOT IN (SELECT json_extract(waiting.record_json, '$.unit_id') FROM resumable_subagents waiting
	WHERE waiting.profile = ? AND waiting.state IN ('resumable', 'expired') AND json_extract(waiting.record_json, '$.auto_promised')
	AND json_extract(waiting.record_json, '$.auto_gave_up') IS NULL AND json_extract(waiting.record_json, '$.unit_id') IS NOT NULL)`
	// subagentTimes holds for a stored time that a recency can trust: seconds from 0 to 4.2e9. A text, and a number past the window such
	// as one salvaged from a damaged page, is no time a session was active at
	subagentTimes = `BETWEEN 0.0 AND 4200000000.0`
	// subagentActive is the last activity of the continuation child when it is a time the recency trusts, and NULL otherwise
	subagentActive = `CASE WHEN child.last_activity_at ` + subagentTimes + ` THEN child.last_activity_at END`
	// subagentNewest is the newest message time of the continuation child that the recency trusts, and NULL when it has none
	subagentNewest = `(SELECT MAX(m.timestamp) FROM messages m WHERE m.session_id = child.id AND m.timestamp ` + subagentTimes + `)`
	// subagentStarted is the start of the continuation child when it is a time the recency trusts, and NULL otherwise
	subagentStarted = `CASE WHEN child.started_at ` + subagentTimes + ` THEN child.started_at END`
	// subagentChainStep reads the continuation that the compression chain goes on to from a session of the profile that ended for
	// compression: one that was compressed again first, then one that did not end, then the most recently active, then the latest
	// started, then the greatest id. A session is as recent as the newer of its last activity and its newest message, and as its start
	// when it has neither, each counted only while it is a time the recency trusts; a session with no such time is the least recent. Its
	// arguments are the session, the profile, the compression end reason, the continuation relation and the compression end reason again
	subagentChainStep = `SELECT child.id FROM sessions parent JOIN sessions child ON child.parent_session_id = parent.id
	WHERE parent.id = ? AND parent.profile = ? AND parent.end_reason = ? AND child.relation = ? AND child.profile = parent.profile
	ORDER BY CASE WHEN child.end_reason = ? THEN 0 WHEN child.ended_at IS NULL THEN 1 ELSE 2 END,
	MAX(COALESCE(` + subagentActive + `, ` + subagentNewest + `, ` + subagentStarted + `), COALESCE(` + subagentNewest + `, ` + subagentActive + `, ` +
		subagentStarted + `)) DESC, child.started_at DESC, child.id DESC LIMIT 1`
)

const (
	// subagentPinnedWait is the longest the pinned read waits for a connection that holds the database
	subagentPinnedWait = 2 * time.Second
	// subagentOwedWait is the longest the owed probe waits for a connection that holds the database
	subagentOwedWait = 5 * time.Second
)

// errSubagentRouteMoved rolls a give-up back when the unit row it reports on changed since the caller read it
var errSubagentRouteMoved = errors.New("The unit row of the give-up changed since the caller read it.")

// Subagent returns the record with the id, or nil when the profile has none.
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

// InflightSubagents returns every running or claimed record, oldest updated first, for the boot recovery to judge each owner.
func (f subagents) InflightSubagents(ctx context.Context, profile string) ([]*authority.Subagent, error) {
	return f.list(ctx, profile, `profile = ? AND state IN ('running', 'claimed') ORDER BY updated_at, subagent_id`, profile)
}

// ContinuableSubagents returns the ids of the resumable records that the background unit reports, the records whose Unit is unit,
// oldest created first.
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

// PinnedSubagents returns the records the worktree sweep keeps: pinned records in resumable, superseded, running or claimed that have not
// expired by at, newest updated first, at most limit of them. It reads through a connection of its own that can't write, so a database
// file that does not exist answers no records and is not created, and a database it cannot read answers no records.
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
		log.Debug().Err(err).Str("profile", profile).Msg("The pinned subagent records could not be read, so the worktree sweep was told of none")
		return nil, nil
	case !found:
		return nil, nil
	}
	return pinned, nil
}

// AutoResumeCandidates returns the records the scheduler acts on, oldest updated first: the resumable ones and the owed expired ones, or
// with owedOnly only the owed ones of those.
func (f subagents) AutoResumeCandidates(ctx context.Context, profile string, owedOnly bool) ([]*authority.Subagent, error) {
	where := `profile = ? AND (state = 'resumable' OR (state = 'expired' AND ` + subagentOwed + `))`
	if owedOnly {
		where += ` AND ` + subagentOwed
	}
	return f.list(ctx, profile, where+` ORDER BY updated_at, subagent_id`, profile)
}

// HasOwedSubagents reports whether a resumable or expired record is owed its report. It reads through a connection of its own that can't
// write, so a database file that does not exist answers false and is not created, and a database it cannot read answers true, which
// leaves the decision to the writing pass that follows.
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
		log.Debug().Err(err).Str("profile", profile).Msg("The owed subagent records could not be read, so the writing pass decides")
		return true, nil
	}
	return found && owed, nil
}

// WaitingSubagents returns the owed resumable records that have not expired by at, oldest updated first: the children that wait on a
// promised automatic resume.
func (f subagents) WaitingSubagents(ctx context.Context, profile string, at time.Time) ([]*authority.Subagent, error) {
	return f.list(ctx, profile, `profile = ? AND state = 'resumable' AND `+subagentOwed+` AND (expires_at IS NULL OR expires_at > ?)
		ORDER BY updated_at, subagent_id`, profile, subagentClock(at))
}

// ParentSuperseded returns authority.ParentSupersededNote for the live tip of the compression chain of the parent session inside the
// profile, and an empty string while the parent still wants its child.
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

// DelegationRoute returns the ledger row of the background unit with the id, or nil when the profile has none.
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

// PutSubagent writes the whole row while the stored row equals expected, and a nil expected means no row yet. An update keeps the created
// time. With limits, the limits of the profile apply after the write in the same transaction. It returns false and writes nothing when the
// row moved or the profile no longer exists. An id that a record of another profile holds is refused as admission_conflict.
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

// StartAutoResumedRun writes the run record of a run that the scheduler started, in one transaction that first gives the parent its last
// word. A row that owner holds through an unstarted automatic claim whose parent still wants it takes the compare-and-swap of PutSubagent
// against expected. When the parent of that claim moved on, the row is noted superseded, its attempt goes back and the answer carries the
// cancel. A stopped or superseded row has its attempt given back and answers its note. Any other row, a claim of another owner and no row
// answer that the record moved, with nothing written. A profile that no longer exists answers neither field.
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

// CheckpointSubagent stores cwd and baselines at cwd and repo_baselines in the document of a running row and stamps the updated time, a
// nil baselines as an empty object. It reports whether a row changed, and leaves a row in any other state alone.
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

// MarkShutdown writes authority.StopShutdown as the stop cause of every running row that owner holds, in every profile that still exists,
// in one write. Nothing else moves, the updated time included. It returns how many rows it marked.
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
				log.Debug().Str("profile", profile).Msg("The running subagent records of a profile that no longer exists were not marked " +
					"for the shutdown")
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

// ApplySubagentLimits applies the limits of the profile in one write and returns the row with the id as it is after that, or nil when id
// is empty, the row is gone or the profile no longer exists.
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

// ClaimSubagent is the own continue of the parent: while the row is in from it becomes claimed by owner, its updated time is stamped and
// its debt is cleared. It reports whether this call moved the row.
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

// HandBackSubagent returns a claimed row to state and removes auto_claim and auto_cancel, only a row that owner holds when owner is not
// empty. A cancel recorded during the claim wins: no debt stays, and a hand-back to resumable takes the state and the note of the cancel
// instead, unpinned when that state is stopped. Otherwise promised, when it is not nil, is stored as auto_promised. The updated time does
// not move.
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
		// The parent cancelled the child while its own continue held the row, so no automatic resume and no report follow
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

// NoteSubagent stores note.Note at auto_note, removes auto_claim and stamps the updated time on a row that note admits, and moves it to
// note.State when that is set. It reports whether a row changed.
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

// CancelExpiredSubagent stores note at auto_note on an owed expired row, clears its debt and stamps the updated time. It reports whether
// a row changed.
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

// CancelManualClaim records a cancel on a row that the own continue of the parent holds, claimed without auto_claim, for the hand-back of
// that claim to apply, and stamps the updated time. state is stopped or superseded, and any other state is refused as invalid_params. It
// reports whether a row changed.
func (f subagents) CancelManualClaim(ctx context.Context, profile, id string, state authority.SubagentState, note string,
	at time.Time) (bool, error) {
	if err := subagentTexts("profile", profile, "subagent_id", id); err != nil {
		return false, err
	}
	if !state.Cancels() {
		return false, fault.Refuse(fault.ReasonInvalidParams, "state", "a cancel moves a record to stopped or superseded")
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

// ClaimAutoResume is the automatic claim in one transaction. A row that is still resumable, not turned off, promised, with exactly attempts
// spent and attempts below authority.AutoResumeMax is checked against its parent: when the parent moved on, the row is noted superseded
// and the answer carries the note, and otherwise the row becomes claimed by owner, spends the attempt before its run and names the parent
// at auto_claim, and the answer carries the claimed row. Any other row answers neither and writes nothing.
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

// ConfirmAutoStart runs right before a dispatch, in one transaction. It returns an empty string while an automatic continue holds the row
// with no run started and the parent still wants it. When the parent moved on, it notes the row superseded as an unstarted claim and
// returns the cancel with the note. Any other row, no row and a profile that no longer exists return authority.AutoResumeCancelled.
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

// SettleAutoRefusal settles a continue that was refused before anything ran, on the row in whatever state it is: cancelled and transient
// store attempts at auto_attempts, transient also note at auto_note, and permanent stores note at both auto_off and auto_note. auto_claim
// is removed, and a row that owner holds as claimed returns to resumable while a row of another owner keeps its state. The updated time
// does not move.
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
		// A decision of the parent already wrote the row, so only the attempt goes back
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

// GiveUpAutoResume records that a promised record will not be resumed, in one transaction, so a crash on either side of the commit leaves
// the report to replay and never doubles it. An owed resumable or expired row takes reason at auto_gave_up, auto_off and auto_note and its
// updated time is stamped, and a row that is not owed answers authority.GiveUpNotOwed. Without completion, or when its unit row is gone,
// the answer is authority.GiveUpNoRoute. A unit row with another updated time than completion.UnitUpdated rolls everything back and
// answers authority.GiveUpRouteMoved. Otherwise the failed completion is inserted as its own pending ledger row unless a row of the profile
// has its id, and the answer is authority.GiveUpRecorded. An id that a ledger row of another profile holds rolls everything back and is
// refused as admission_conflict for field delegation_id.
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
		// A cancel since the caller read the record cleared the debt, so there is nothing to report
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
		// A prune keeps the unit row of a waiting child, so only a nested or joined child has none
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

// SupersedeSubagents runs when a person stopped, reset or closed a conversation, in one transaction. Among the rows whose unit_id names a
// unit of the profile that scope selects, every claimed row, every resumable row (only the owed ones with promisedOnly) and every owed
// expired row is noted superseded with note, an unstarted automatic claim included, or has its expired debt cancelled, or has the cancel
// recorded for the own continue of the parent that holds it. It returns how many rows changed, and a scope with no field set returns zero
// without a write.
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

// DismissSubagent is the stop of the parent on a waiting child it owns, while the row still equals expected. A row that the own continue
// of the parent holds records the cancel as stopped and answers authority.DismissRecorded. Otherwise a resumable or superseded row, or one
// held by an unstarted automatic claim, is noted stopped with note and unpinned, or an owed expired row has its debt cancelled, and the
// answer is authority.Dismissed. It answers an empty Dismissal when nothing changed or the row moved. A nil expected is refused as
// invalid_params.
func (f subagents) DismissSubagent(ctx context.Context, profile string, expected *authority.Subagent, note string,
	at time.Time) (authority.Dismissal, error) {
	if expected == nil {
		return "", fault.Refuse(fault.ReasonInvalidParams, "subagent_id", "a dismissal names the record it expects")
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
			// The own continue of the parent goes on, and the hand-back ends the row stopped when that continue is refused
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

// list returns the rows of the profile that the condition selects, and none for a profile that no longer exists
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

// recoverSubagents is the subagent half of the boot recovery of the delegation ledger, on the transaction of that recovery: each recovery
// whose row of the profile is still running or claimed and still stamped with the owner of the recovery, the process that is gone, is
// written as its Write gives it, and the limits apply after each when they are not nil. An empty owner names a row that no process holds,
// whose owner is gone as surely as a dead one, so its recovery takes a running or claimed row with no owner. A row that moved on is left as
// it is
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

// clearSubagents deletes every subagent record of the profile, inside the write that clears a removed profile
func clearSubagents(ctx context.Context, tx *sql.Tx, profile string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM resumable_subagents WHERE profile = ?`, profile)
	return err
}

// moveSubagents moves every subagent record of the profile to its new name, inside the write that moves a renamed profile
func moveSubagents(ctx context.Context, tx *sql.Tx, old, renamed string) error {
	_, err := tx.ExecContext(ctx, `UPDATE resumable_subagents SET profile = ? WHERE profile = ?`, renamed, old)
	return err
}

// subagentWrite runs fn in one ledger write while the profile exists, asked before the write and again inside each try of it, and runs
// nothing when the profile no longer exists. It reports whether fn ran in the try that committed: a verb answers what a write that changed
// nothing answers when it did not, also after an earlier try that ran fn rolled back and the profile went before the next. fn may run
// again when the write retries, so it sets every answer it gives from the start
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
		log.Debug().Str("profile", profile).Msg("A resumable subagent record was skipped, because its profile no longer exists")
	}
	return present, nil
}

// subagentRead runs fn on one reader of the store within the ledger patience, which the wait for a free reader and the wait for another
// process's lock share, and runs nothing when the profile no longer exists, so the verb answers no row. A disk I/O error runs fn again
// and every failure comes back as the store's error for it, structural damage latched, as readWithin gives it, so fn sets every answer
// it gives from the start
func (s *store) subagentRead(ctx context.Context, profile string, fn func(ctx context.Context, q querier) error) error {
	if !s.registry.HasProfile(profile) {
		return nil
	}
	return s.readWithin(ctx, authority.LedgerPatience, func(q querier) error {
		return fn(ctx, q)
	})
}

// subagentProbe runs read on a connection of its own to the database file that the settings name, which can't write, never creates the
// file and waits at most wait for a connection that holds the database. It reports false without a read when the file is not there. The
// connection counts as one of this process's open connections to the file from before it opens until after it closes, so no raw read of
// the file's bytes closes a descriptor under it and drops its locks. A read that meets structural damage latches the file as damaged, as
// the health probe does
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

// scanSubagent reads one row that subagentColumns selected. A stored run record that is not a JSON object is refused as
// storage_unavailable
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
		return nil, fault.Refuse(fault.ReasonStorageUnavailable, "record_json", "the stored run record of a subagent is not a JSON object")
	}
	r.State, r.Pinned, r.Document = authority.SubagentState(state), pinned != 0, document
	r.Created, r.Updated = fromSeconds(created), fromSeconds(updated)
	if expires.Valid {
		r.Expires = fromSeconds(expires.Float64)
	}
	return &r, nil
}

// subagentRow returns the record of the profile with the id, and nil when the profile has none
func subagentRow(ctx context.Context, q querier, profile, id string) (*authority.Subagent, error) {
	row, err := scanSubagent(q.QueryRowContext(ctx, `SELECT `+subagentColumns+` FROM resumable_subagents WHERE subagent_id = ? AND profile = ?`,
		id, profile).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return row, err
}

// subagentRows returns the records that the condition after WHERE selects, in the order it gives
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

// upsertSubagent writes the whole row: it inserts it with both times at, or updates every column of the row of the profile but its
// created time. An id that a record of another profile holds is refused as admission_conflict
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
		return fault.Refuse(fault.ReasonAdmissionConflict, "subagent_id", "a subagent record of another profile has this id")
	}
	return nil
}

// applySubagentLimits applies the limits of the profile inside the write: a finished row whose expiry is at or before at becomes expired
// and unpinned, an expired row that is not owed and was last updated more than the horizon of the limits before at is deleted, and every
// pinned row past the newest cap of the limits by updated time loses its pin while the row stays continuable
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

// noteSubagentRow records why the scheduler does not run the row, or no longer runs it, inside the write: note.Note at auto_note,
// auto_claim removed and the updated time stamped, on a row whose state is in note.From or, with note.UnstartedClaim, a row that an
// automatic continue holds before its run starts. note.State moves the row when it is set, unpinned with note.Unpin, and a move to stopped
// or superseded also clears the debt. It reports whether the row changed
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

// cancelSubagentDebt records a cancel that landed after the TTL moved an owed row to expired and before a tick reported it: note at
// auto_note, the debt cleared and the updated time stamped. It reports whether the row changed
func cancelSubagentDebt(ctx context.Context, tx *sql.Tx, profile, id, note string, at float64) (bool, error) {
	return subagentChanged(tx.ExecContext(ctx, `UPDATE resumable_subagents SET record_json = json_set(record_json, '$.auto_note', ?, `+
		subagentCancelDebt+`), updated_at = ? WHERE subagent_id = ? AND profile = ? AND state = 'expired' AND `+subagentOwed, note, at, id, profile))
}

// cancelSubagentClaim records a cancel that landed while the own continue of the parent holds the row, claimed without auto_claim, before
// that continue ran: the state and the note ride on the row at auto_cancel for the hand-back, and the updated time is stamped. It reports
// whether the row changed
func cancelSubagentClaim(ctx context.Context, tx *sql.Tx, profile, id string, state authority.SubagentState, note string,
	at float64) (bool, error) {
	return subagentChanged(tx.ExecContext(ctx, `UPDATE resumable_subagents SET record_json = json_set(record_json, '$.auto_cancel',
		json_object('state', ?, 'note', ?)), updated_at = ? WHERE subagent_id = ? AND profile = ? AND state = 'claimed'
		AND json_extract(record_json, '$.auto_claim') IS NULL`, string(state), note, at, id, profile))
}

// refundSubagent gives an automatic attempt back: auto_attempts minus one, an unset count read as one, never below zero
func refundSubagent(ctx context.Context, tx *sql.Tx, profile, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE resumable_subagents SET record_json = json_set(record_json, '$.auto_attempts',
		MAX(COALESCE(json_extract(record_json, '$.auto_attempts'), 1) - 1, 0)) WHERE subagent_id = ? AND profile = ?`, id, profile)
	return err
}

// subagentSuperseded returns why the parent no longer wants its child resumed, read from the live tip of the compression chain of the
// parent inside the profile on q. Inside a write nothing the parent does lands between this answer and the write that acts on it. The
// walk follows at most sessions.ChainLimit steps, stops at a continuation with an empty or NULL id and never returns to a session it
// passed. An empty parent, and a tip that is not a session of the profile, no longer exist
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

// subagentCompletion is the failed completion of a give-up, ready for its ledger row: each value of the event bound the way the Python
// driver binds it, and a nil time standing for the time of the give-up
type subagentCompletion struct {
	id, owner                             string
	sessionKey, uiSession, parent, origin any
	dispatched, completed                 any
	event, result, task                   string
}

// prepareSubagentCompletion checks the completion and reads its row values before the write: the unit, the id and the owner with
// authority.Identity, the route and the times from the event, text that is empty when the event has none and a parent that is NULL when
// the event has none, and the event, the result and the task as JSON with every character past ASCII escaped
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

// insert adds the completion to the ledger of the profile as its own row, failed and waiting for delivery with no attempt spent, and never
// in place of a row that has its id. A row of the profile with the id stays as it is, the completion already recorded, while an id that a
// row of another profile holds is refused as admission_conflict for field delegation_id: one store keeps the ledgers of every profile, so
// the completion of this profile could land in no row of its own and its parent would never get the report
func (p *subagentCompletion) insert(ctx context.Context, tx *sql.Tx, profile string, at float64) error {
	var held string
	switch err := tx.QueryRowContext(ctx, `SELECT profile FROM async_delegations WHERE delegation_id = ?`, p.id).Scan(&held); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case held != profile:
		return fault.Refuse(fault.ReasonAdmissionConflict, "delegation_id", "another profile holds this delegation id")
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

// subagentBound returns a value of an event the way the Python driver binds it: text and numbers as they are, a bool as 1 or 0, and None
// as NULL. An int past 64 bits, a list and an object are refused as invalid_params for field, as that driver refuses to bind them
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
	return nil, fault.Refuse(fault.ReasonInvalidParams, field, "the value is not text or a number the store can keep")
}

// subagentTexts checks each field and value pair with authority.Identity, in order
func subagentTexts(pairs ...string) error {
	for i := 0; i+1 < len(pairs); i += 2 {
		if err := authority.Identity(pairs[i], pairs[i+1]); err != nil {
			return err
		}
	}
	return nil
}

// subagentChecks checks a whole row write before its transaction: the profile and the subagent id with authority.Identity, the state in
// its vocabulary, and the owner with authority.Identity unless it is empty, which writes a row that no process holds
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

// subagentChanged reports whether the statement changed exactly one row
func subagentChanged(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// subagentClock returns at in seconds since the epoch, and the clock of the store for the zero time
func subagentClock(at time.Time) float64 {
	if at.IsZero() {
		return now()
	}
	return seconds(at)
}

// subagentJSON returns v as JSON text the way Python's json.dumps writes it, with text past ASCII kept as it is when unicode is set. A
// text with a lone surrogate is written with every character past ASCII escaped, so the store keeps valid UTF-8. A value that does not
// convert is refused as invalid_params for field
func subagentJSON(field string, v any, unicode bool) (string, error) {
	text, err := jsonx.Dumps(v, jsonx.Style{Unicode: unicode})
	if err == nil && !utf8.Valid(text) {
		text, err = jsonx.Dumps(v, jsonx.Style{})
	}
	if err != nil {
		return "", fault.Refuse(fault.ReasonInvalidParams, field, "the value does not convert to JSON")
	}
	return string(text), nil
}

// subagentObject returns o, or an empty object when o is nil
func subagentObject(o *jsonx.Object) *jsonx.Object {
	if o == nil {
		return jsonx.NewObject()
	}
	return o
}

// subagentStored returns a stored JSON value of a ledger row read back, and nil when the row has none. A value that does not parse is
// refused as storage_unavailable for field
func subagentStored(field string, text sql.NullString) (any, error) {
	if !text.Valid || text.String == "" {
		return nil, nil
	}
	value, err := jsonx.DecodeLoose([]byte(text.String))
	if err != nil {
		return nil, fault.Refuse(fault.ReasonStorageUnavailable, field, "a stored value of the delegation ledger is not JSON")
	}
	return value, nil
}
