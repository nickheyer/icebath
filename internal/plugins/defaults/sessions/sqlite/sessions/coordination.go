package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Key of this process among the processes of the settings folder, empty when it has none
func (s *store) self() string {
	return s.registry.Key()
}

// Whether the process of the key still runs
func (s *store) alive(key string) bool {
	if key == "" {
		return false
	}
	if key == s.self() {
		return true
	}
	return running.Live(s.config.Dir(), key)
}

// Keys of every live process of the settings folder, this one's among them
func (s *store) living() []string {
	keys := running.Keys(s.config.Dir())
	if self := s.self(); self != "" && !slices.Contains(keys, self) {
		keys = append(keys, self)
	}
	return keys
}

// keyPID parses the leading PID from a running process key ("<pid>-..."), returning 0 when absent.
func keyPID(key string) int {
	head, _, ok := strings.Cut(key, "-")
	if !ok {
		return 0
	}
	pid, err := strconv.Atoi(head)
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// Refusal of a write to a session owned or created by another process
func (s *store) elsewhere(id, key string) error {
	process, found := running.Find(s.config.Dir(), key)
	process.Key = cmp.Or(process.Key, key)
	if !found && process.PID == 0 {
		process.PID = keyPID(key)
	}
	return &sessions.Elsewhere{Session: id, Owner: process}
}

// Owner check of a write to the session, run inside its transaction. A session owned or created by another live process is refused with
// *Elsewhere, except during an explicit in-progress handoff. Once a previous owner or creator process exits, its dead lock is released so
// interrupted turns are marked lost and this process may reclaim or clean up the session. A write only the process running the session makes
// is refused with ErrNotOwned when this process does not run it.
func (s *store) check(ctx context.Context, tx *sql.Tx, id string, mine bool) error {
	var owner, createdBy, handoff string
	err := tx.QueryRowContext(ctx, `SELECT owner, created_by, COALESCE(handoff_state, '') FROM sessions WHERE id = ?`, id).Scan(&owner, &createdBy, &handoff)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.ErrNotFound
	}
	if err != nil {
		return err
	}
	self := s.self()
	switch {
	case owner != "" && owner == self:
		return nil
	case owner != "" && s.alive(owner):
		// A write as the session's owner means this process ran it, so another took it over: writeWithin tells the registry
		if mine {
			s.lost.Store(true)
		}
		return s.elsewhere(id, owner)
	case owner != "":
		if err := release(ctx, tx, id, owner); err != nil {
			return err
		}
	}
	if createdBy != "" && createdBy != self && s.alive(createdBy) && handoff != "running" {
		if mine {
			s.lost.Store(true)
		}
		return s.elsewhere(id, createdBy)
	}
	if mine {
		s.lost.Store(true)
		return sessions.ErrNotOwned
	}
	return nil
}

// Owner check of a change of every session of the profile, run inside its transaction: refused with *Elsewhere while another live process
// owns one of them. The sessions of dead owners are let go of. Sessions this process owns stay its own, as it stopped them itself
func (s *store) checkProfile(ctx context.Context, tx *sql.Tx, profile string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, owner FROM sessions WHERE profile = ? AND owner <> ''`, profile)
	if err != nil {
		return err
	}
	type owned struct{ id, owner string }
	var found []owned
	for rows.Next() {
		var o owned
		if err := rows.Scan(&o.id, &o.owner); err != nil {
			rows.Close()
			return err
		}
		found = append(found, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	self := s.self()
	for _, o := range found {
		switch {
		case o.owner == self:
		case s.alive(o.owner):
			return s.elsewhere(o.id, o.owner)
		default:
			if err := release(ctx, tx, o.id, o.owner); err != nil {
				return err
			}
		}
	}
	return nil
}

// Lets go of the session a dead process owned: it has no owner, and the turns that process had started are lost
func release(ctx context.Context, tx *sql.Tx, id, owner string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET owner = '', owner_since = NULL WHERE id = ? AND owner = ?`, id, owner); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE session_admissions SET status = 'unknown' WHERE session_id = ? AND owner = ? AND status = 'started'`, id, owner)
	return err
}

func (s *store) Own(ctx context.Context, id string) error {
	self := s.self()
	if self == "" {
		return sessions.ErrNoProcess
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		var owner, createdBy, handoff string
		err := tx.QueryRowContext(ctx, `SELECT owner, created_by, COALESCE(handoff_state, '') FROM sessions WHERE id = ?`, id).Scan(&owner, &createdBy, &handoff)
		if errors.Is(err, sql.ErrNoRows) {
			return sessions.ErrNotFound
		}
		if err != nil {
			return err
		}
		switch {
		case owner == self:
			return nil
		case owner != "" && s.alive(owner):
			return s.elsewhere(id, owner)
		case owner != "":
			if err := release(ctx, tx, id, owner); err != nil {
				return err
			}
		}
		// Sessions created by another live process stay isolated from this process until that process exits
		// or an explicit user handoff transfers the session here.
		if createdBy != "" && createdBy != self && s.alive(createdBy) && handoff != "running" {
			return s.elsewhere(id, createdBy)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET owner = ?, owner_since = ?, created_by = ? WHERE id = ?`,
			self, now(), self, id); err != nil {
			return err
		}
		// What another process left waiting for the session is this process's to run now
		_, err = tx.ExecContext(ctx, `UPDATE session_admissions SET owner = ? WHERE session_id = ?`, self, id)
		return err
	})
	if err == nil {
		s.changed(id)
		s.registry.Owning()
	}
	return err
}

func (s *store) Disown(ctx context.Context, id string) error {
	self := s.self()
	if self == "" {
		return nil
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET owner = '', owner_since = NULL WHERE id = ? AND owner = ?`, id, self)
		return err
	})
	if err == nil {
		s.changed(id)
		s.registry.Owning()
	}
	return err
}

func (s *store) Owned(ctx context.Context, profile string) ([]*sessionsv1.Session, error) {
	keys := s.living()
	if len(keys) == 0 {
		return nil, nil
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	where, args := ownedSQL("s", keys)
	if profile != "" {
		where, args = where+" AND s.profile = ?", append(args, profile)
	}
	rows, err := db.QueryContext(ctx, `SELECT `+columns+` FROM sessions s WHERE `+where+` ORDER BY s.owner_since`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*sessionsv1.Session
	for rows.Next() {
		session, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, session)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.owners(out...)
	return out, nil
}

// OwnedElsewhere counts sessions that other live processes run, without subagents when top is set.
// A profile narrows the count to that profile.
func (s *store) OwnedElsewhere(ctx context.Context, profile string, top bool) (int, error) {
	self := s.self()
	keys := slices.DeleteFunc(s.living(), func(key string) bool { return key == self })
	if len(keys) == 0 {
		return 0, nil
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	where, args := ownedSQL("s", keys)
	if profile != "" {
		where, args = where+" AND s.profile = ?", append(args, profile)
	}
	if top {
		// A subagent belongs to its parent's turn, while a branch, a fork or a continuation counts as a session
		where += " AND COALESCE(s.relation, '') <> '" + sessions.RelationSubagent + "'"
	}
	var count int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions s WHERE `+where, args...).Scan(&count)
	return count, err
}

// Fills the owner of each session as its process stands now: live owners and live foreign creators are described with their process details,
// idle sessions created by this process have Owner cleared, and dead owners/creators are cleared so sessions can be reclaimed or cleaned up.
func (s *store) owners(list ...*sessionsv1.Session) {
	self := s.self()
	for _, session := range list {
		owner := session.GetOwner()
		if owner.GetProcess() == "" {
			session.Owner = nil
			continue
		}
		if owner.GetProcess() == self {
			if owner.GetSince() == nil {
				session.Owner = nil
				continue
			}
			owner.Here = true
			if me := s.registry.Self(); me != nil {
				p := me.Process()
				owner.Pid, owner.Purpose, owner.Host = int32(p.PID), p.Purpose, p.Host
			}
			continue
		}
		process, found := running.Find(s.config.Dir(), owner.GetProcess())
		if !found || !running.Live(s.config.Dir(), owner.GetProcess()) {
			session.Owner = nil
			continue
		}
		owner.Here = false
		owner.Pid, owner.Purpose, owner.Host = int32(process.PID), process.Purpose, process.Host
	}
}

func (s *store) Admit(ctx context.Context, admission *sessionsv1.Admission) error {
	id := cmp.Or(admission.GetId(), "adm_"+strs.Random(12))
	created := time.Now()
	if admission.GetCreated() != nil {
		created = admission.GetCreated().AsTime()
	}
	return s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, admission.GetSessionId(), true); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO session_admissions (admission_id, session_id, text, status, owner, created_at)
			VALUES (?, ?, ?, 'queued', ?, ?)`, id, admission.GetSessionId(), admission.GetText(), s.self(), seconds(created))
		return err
	})
}

func (s *store) Begin(ctx context.Context, id string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var session string
		err := tx.QueryRowContext(ctx, `SELECT session_id FROM session_admissions WHERE admission_id = ?`, id).Scan(&session)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.check(ctx, tx, session, true); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE session_admissions SET status = 'started', owner = ?, started_at = ?, attempts = attempts + 1
			WHERE admission_id = ? AND status IN ('queued', 'unknown')`, s.self(), now(), id)
		return err
	})
}

func (s *store) Settle(ctx context.Context, id string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		// An admission is settled by the process it belongs to, or by any process once that one is gone. One a live process took over with
		// its session, after this one let the session go, stays that process's
		var owner, session string
		err := tx.QueryRowContext(ctx, `SELECT owner, session_id FROM session_admissions WHERE admission_id = ?`, id).Scan(&owner, &session)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if owner != "" && owner != s.self() && s.alive(owner) {
			return s.elsewhere(session, owner)
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM session_admissions WHERE admission_id = ?`, id)
		return err
	})
}

func (s *store) Pending(ctx context.Context, session string) ([]*sessionsv1.Admission, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return admissions(ctx, db, `WHERE session_id = ?`, session)
}

func (s *store) Stranded(ctx context.Context) ([]*sessionsv1.Admission, error) {
	keys := s.living()
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if len(keys) == 0 {
		return admissions(ctx, db, `WHERE 1`)
	}
	// Admissions cascade with their session, so "not a live process's session" reads the few owned rows through idx_sessions_owner.
	return admissions(ctx, db, `WHERE session_id NOT IN (SELECT id FROM sessions WHERE owner <> '' AND owner IN (`+marks(len(keys))+`))`,
		strings2any(keys)...)
}

func admissions(ctx context.Context, q querier, where string, args ...any) ([]*sessionsv1.Admission, error) {
	rows, err := q.QueryContext(ctx, `SELECT admission_id, session_id, text, status, created_at, started_at, attempts FROM session_admissions `+where+
		` ORDER BY seq`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*sessionsv1.Admission
	for rows.Next() {
		a := &sessionsv1.Admission{}
		var created float64
		var started sql.NullFloat64
		if err := rows.Scan(&a.Id, &a.SessionId, &a.Text, &a.Status, &created, &started, &a.Attempts); err != nil {
			return nil, err
		}
		a.Created = timestamppb.New(fromSeconds(created))
		if started.Valid {
			a.Started = timestamppb.New(fromSeconds(started.Float64))
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *store) Discard(ctx context.Context, session string, ids []string) ([]string, error) {
	var discarded []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, session, false); err != nil {
			return err
		}
		lost, err := admissions(ctx, tx, `WHERE session_id = ? AND status = 'unknown'`, session)
		if err != nil {
			return err
		}
		discarded = nil
		for _, a := range lost {
			if len(ids) > 0 && !slices.Contains(ids, a.GetId()) {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM session_admissions WHERE admission_id = ?`, a.GetId()); err != nil {
				return err
			}
			discarded = append(discarded, a.GetId())
		}
		for _, id := range ids {
			if !slices.Contains(discarded, id) {
				return fmt.Errorf("%s is not a lost message in this session.", id)
			}
		}
		return nil
	})
	if err == nil {
		s.changed(session)
	}
	return discarded, err
}

func (s *store) CompressionCooldown(ctx context.Context, id string) (sessions.Cooldown, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return sessions.Cooldown{}, err
	}
	defer done()
	var c sessions.Cooldown
	var until, deadline sql.NullFloat64
	var failure sql.NullString
	err = db.QueryRowContext(ctx, `SELECT compression_failure_cooldown_until, compression_failure_error, compression_fallback_streak,
		compression_ineffective_count, compression_recovery_deadline, compression_overload_streak, compressions FROM sessions WHERE id = ?`, id).
		Scan(&until, &failure, &c.FallbackStreak, &c.IneffectiveCount, &deadline, &c.OverloadStreak, &c.Compressions)
	if errors.Is(err, sql.ErrNoRows) {
		return c, sessions.ErrNotFound
	}
	if until.Valid {
		c.Until = fromSeconds(until.Float64)
	}
	if deadline.Valid {
		c.RecoveryDeadline = fromSeconds(deadline.Float64)
	}
	c.Error = failure.String
	return c, err
}

func (s *store) SetCompressionCooldown(ctx context.Context, id string, c sessions.Cooldown) error {
	optional := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return seconds(t)
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, true); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET compression_failure_cooldown_until = ?, compression_failure_error = NULLIF(?, ''),
			compression_fallback_streak = ?, compression_ineffective_count = ?, compression_recovery_deadline = ?, compression_overload_streak = ?
			WHERE id = ?`, optional(c.Until), c.Error, c.FallbackStreak, c.IneffectiveCount, optional(c.RecoveryDeadline), c.OverloadStreak, id)
		return err
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

// Refuses a compaction of a session edited in place since the revision its summary was made at, or continued already
func unchanged(ctx context.Context, tx *sql.Tx, id string, revision int64) error {
	var current int64
	var reason sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT transcript_revision, end_reason FROM sessions WHERE id = ?`, id).Scan(&current, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.ErrNotFound
	}
	if err != nil {
		return err
	}
	if current != revision || reason.String == sessions.EndCompression {
		return sessions.ErrStale
	}
	return nil
}

func (s *store) Compact(ctx context.Context, id string, through, revision int64, list []*sessionsv1.Message) error {
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, true); err != nil {
			return err
		}
		if err := unchanged(ctx, tx, id, revision); err != nil {
			return err
		}
		// Messages at the start of the list that are stored already stay as they are, the rest of those up to through folded away
		var kept int64
		for len(list) > 0 && list[0].GetId() > 0 {
			kept = max(kept, list[0].GetId())
			list = list[1:]
		}
		rows, err := tx.QueryContext(ctx, `SELECT message_uid FROM messages WHERE session_id = ? AND active = 1 AND id > ? AND id <= ? ORDER BY id`, id, kept,
			through)
		if err != nil {
			return err
		}
		uids, err := collect(rows)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET active = 0, compacted = 1 WHERE session_id = ? AND active = 1 AND id > ? AND id <= ?`, id, kept,
			through); err != nil {
			return err
		}
		absorbed := false
		for _, m := range list {
			if m.GetSummary() && !absorbed {
				absorbed = true
				for _, uid := range uids {
					if !slices.Contains(m.Absorbed, uid) {
						m.Absorbed = append(m.Absorbed, uid)
					}
				}
			}
			m.Compacted, m.Removed = false, false
			if err := insert(ctx, tx, id, m); err != nil {
				return err
			}
		}
		// Messages stored meanwhile, after the ones the compaction saw, follow its messages
		later, err := tx.QueryContext(ctx, `SELECT id FROM messages WHERE session_id = ? AND active = 1 AND id > ? AND id < ? ORDER BY id`, id, through,
			firstID(list))
		if err != nil {
			return err
		}
		moved, err := collectIDs(later)
		if err != nil {
			return err
		}
		for _, row := range moved {
			copied, err := one(ctx, tx, row)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET active = 0, compacted = 0 WHERE id = ?`, row); err != nil {
				return err
			}
			copied.Id = 0
			if err := insert(ctx, tx, id, copied); err != nil {
				return err
			}
		}
		if err := recount(ctx, tx, id); err != nil {
			return err
		}
		// The messages it stores are new to the session, as those an append stores are, so they move its last activity the same way, and
		// the compression is counted with it
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET last_activity_at = MAX(COALESCE(last_activity_at, 0), ?), compressions = compressions + 1
			WHERE id = ?`, now(), id)
		return err
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

// Id of the first message stored of the list, past every id when none was
func firstID(list []*sessionsv1.Message) int64 {
	for _, m := range list {
		if m.GetId() > 0 {
			return m.GetId()
		}
	}
	return math.MaxInt64
}

// One message of a session by its id
func one(ctx context.Context, q querier, id int64) (*sessionsv1.Message, error) {
	return scanMessage(q.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM messages WHERE id = ?`, id))
}

func collectIDs(rows *sql.Rows) ([]int64, error) {
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *store) Continue(ctx context.Context, id string, revision int64, child *sessionsv1.Session, list []*sessionsv1.Message) (*sessionsv1.Session, error) {
	childID := cmp.Or(child.GetId(), newID(time.Now()))
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, true); err != nil {
			return err
		}
		if err := unchanged(ctx, tx, id, revision); err != nil {
			return err
		}
		parent, err := get(ctx, tx, id)
		if err != nil {
			return err
		}
		at := now()
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET ended_at = ?, end_reason = ?, owner = '', owner_since = NULL WHERE id = ?`, at,
			sessions.EndCompression, id); err != nil {
			return err
		}
		// The continuation counts every earlier compression in the conversation, and the compression that made it
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, owner, owner_since, created_by, relation, conversation_id, subagent_id,
			transcript_path, account, effort, speed, route_from, user_id, session_key, chat_id, chat_type, thread_id, display_name, origin_json, model,
			model_config, system_prompt_hash, tool_names, parent_session_id, started_at, cwd, git_branch, git_repo_root, billing_provider, billing_base_url,
			pinned, hidden, archived, yolo, last_read_at, compressions)
			SELECT ?, profile, source, surface, ?, ?, COALESCE(NULLIF(created_by, ''), ?), ?, conversation_id, subagent_id, transcript_path, account, effort, speed, route_from, user_id,
			session_key, chat_id, chat_type, thread_id, display_name, origin_json, COALESCE(NULLIF(?, ''), model), model_config, system_prompt_hash,
			tool_names, id, ?, cwd, git_branch, git_repo_root, billing_provider, billing_base_url, pinned, hidden, archived, yolo, last_read_at,
			compressions + 1
			FROM sessions WHERE id = ?`,
			childID, s.self(), at, s.self(), sessions.RelationContinuation, child.GetModel(), at, id); err != nil {
			return err
		}
		// What waited for the session waits for its continuation
		if _, err := tx.ExecContext(ctx, `UPDATE session_admissions SET session_id = ? WHERE session_id = ?`, childID, id); err != nil {
			return err
		}
		// The continuation shows the earlier session's notices before its own messages, the same way the windows that watched it show them
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_notes (session_id, after_id, text, created_at) SELECT ?, 0, text, created_at
			FROM session_notes WHERE session_id = ? ORDER BY seq`, childID, id); err != nil {
			return err
		}
		for _, m := range list {
			if err := insert(ctx, tx, childID, m); err != nil {
				return err
			}
		}
		if err := recount(ctx, tx, childID); err != nil {
			return err
		}
		if parent.GetTitle() != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET title = NULL WHERE id = ?`, id); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET title = ?, title_source = ? WHERE id = ?`, parent.GetTitle(),
				cmp.Or(parent.GetTitleSource(), sessions.TitleUser), childID)
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.changed(id, childID)
	// The continuation is this process's to run, the session it continues let go
	s.registry.Owning()
	return s.Get(ctx, childID)
}

func (s *store) Tip(ctx context.Context, id string) (string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	var tip string
	err = db.QueryRowContext(ctx, `SELECT c.id FROM sessions c WHERE c.conversation_id = (SELECT conversation_id FROM sessions WHERE id = ?)
		ORDER BY c.started_at DESC, c.id DESC LIMIT 1`, id).Scan(&tip)
	if errors.Is(err, sql.ErrNoRows) {
		return id, nil
	}
	return tip, err
}

func (s *store) Lineage(ctx context.Context, id string) ([]string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return chainOf(ctx, db, id)
}

func (s *store) Routes(ctx context.Context, scope string) (map[string]string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT session_key, entry_json FROM gateway_routing WHERE scope = ?`, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, entry string
		if err := rows.Scan(&key, &entry); err != nil {
			return nil, err
		}
		out[key] = entry
	}
	return out, rows.Err()
}

func (s *store) SetRoute(ctx context.Context, scope, key, entry string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO gateway_routing (scope, session_key, entry_json, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (scope, session_key) DO UPDATE SET entry_json = excluded.entry_json, updated_at = excluded.updated_at`, scope, key, entry, now())
		return err
	})
}

func (s *store) DeleteRoute(ctx context.Context, scope, key string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM gateway_routing WHERE scope = ? AND session_key = ?`, scope, key)
		return err
	})
}

func (s *store) PeerSession(ctx context.Context, source string, peer *sessionsv1.Peer) (string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	var id string
	err = db.QueryRowContext(ctx, `SELECT id FROM sessions WHERE surface = ? AND chat_id = ? AND COALESCE(thread_id, '') = ?
		AND (? = '' OR COALESCE(user_id, '') = ?) AND (? = '' OR COALESCE(chat_type, '') = ?) AND COALESCE(end_reason, '') <> 'compression'
		ORDER BY started_at DESC LIMIT 1`, source, peer.GetChatId(), peer.GetThreadId(), peer.GetUserId(), peer.GetUserId(), peer.GetChatType(),
		peer.GetChatType()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func (s *store) RequestHandoff(ctx context.Context, id, platform string) error {
	return s.change(ctx, id, `UPDATE sessions SET handoff_state = 'pending', handoff_platform = ?, handoff_error = NULL WHERE id = ?`, platform, id)
}

func (s *store) ClaimHandoffs(ctx context.Context, profile, platform string) ([]string, error) {
	var claimed []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, owner FROM sessions WHERE handoff_state = 'pending' AND handoff_platform = ? AND profile = ?
			ORDER BY started_at`, platform, profile)
		if err != nil {
			return err
		}
		type waiting struct{ id, owner string }
		var found []waiting
		for rows.Next() {
			var w waiting
			if err := rows.Scan(&w.id, &w.owner); err != nil {
				rows.Close()
				return err
			}
			found = append(found, w)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		// A session another live process still runs waits until that process lets go of it, as the one that hands it over does
		claimed = nil
		self := s.self()
		for _, w := range found {
			if w.owner != "" && w.owner != self && s.alive(w.owner) {
				continue
			}
			claimed = append(claimed, w.id)
		}
		for _, chunk := range chunks(claimed) {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET handoff_state = 'running' WHERE id IN (`+marks(len(chunk))+`)`, strings2any(chunk)...); err != nil {
				return err
			}
		}
		return nil
	})
	return claimed, err
}

// Settles a hand-over the process holding the app's connection claimed: the mailbox between processes, as ClaimHandoffs writes it, which
// a session another live process still runs takes too, so a hand-over that could not take the session is settled as failed rather than
// left claimed
func (s *store) FinishHandoff(ctx context.Context, id, failure string) error {
	state := "completed"
	if failure != "" {
		state = "failed"
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE sessions SET handoff_state = ?, handoff_error = NULLIF(?, '') WHERE id = ? AND handoff_state = 'running'`,
			state, failure, id)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return sessions.ErrNotFound
		}
		return nil
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

func (s *store) ReclaimHandoffs(ctx context.Context, profile, platform string) (int, error) {
	var reclaimed int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE sessions SET handoff_state = 'pending' WHERE handoff_state = 'running' AND handoff_platform = ?
			AND profile = ?`, platform, profile)
		if err != nil {
			return err
		}
		reclaimed, err = result.RowsAffected()
		return err
	})
	return int(reclaimed), err
}

// Puts a hand-over the process holding the app's connection claimed back to wait: the mailbox alone, as FinishHandoff writes it
func (s *store) ReturnHandoff(ctx context.Context, id string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET handoff_state = 'pending' WHERE id = ? AND handoff_state = 'running'`, id)
		return err
	})
}

func (s *store) HygieneFailures(ctx context.Context, key string, failed bool) (int, error) {
	var streak int
	err := s.write(ctx, func(tx *sql.Tx) error {
		if !failed {
			_, err := tx.ExecContext(ctx, `DELETE FROM gateway_hygiene_state WHERE session_key = ?`, key)
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO gateway_hygiene_state (session_key, failure_streak) VALUES (?, 1)
			ON CONFLICT (session_key) DO UPDATE SET failure_streak = failure_streak + 1`, key); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT failure_streak FROM gateway_hygiene_state WHERE session_key = ?`, key).Scan(&streak)
	})
	return streak, err
}

func (s *store) HygieneStreaks(ctx context.Context, namespace string) (map[string]int, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT session_key, failure_streak FROM gateway_hygiene_state WHERE substr(session_key, 1, ?) = ?
		AND failure_streak > 0`, len(namespace), namespace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var key string
		var streak int
		if err := rows.Scan(&key, &streak); err != nil {
			return nil, err
		}
		out[key] = streak
	}
	return out, rows.Err()
}
