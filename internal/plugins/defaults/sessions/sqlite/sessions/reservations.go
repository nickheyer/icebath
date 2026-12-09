package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The owner's reservations of executions and its reads of the execution ledger: the claim check of each request an execution sends, the
// private execution reserved for an admitted input and its loss, the subagent execution a running execution reserves on its own receipt
// stream, and the reads of where an execution runs and whether any execution still runs. The caller verified the identity of the
// process before any of these runs, and the values it verified arrive as parameters

const (
	// reserveDelegateKey is the key of the model settings of a reserved subagent session that names the session it was delegated from. The
	// session.create of the subagent merges its own settings in beside it
	reserveDelegateKey = "_delegate_from"
	// reserveMints is how many new session ids a child reservation tries before it gives up, each one taken by a session or by a delete
	reserveMints = 64
	// reserveUnreadable is the sentence of the store failure for a stored child reservation that is neither a child nor a refusal
	reserveUnreadable = "The stored answer to a subagent reservation can't be read, so icebath can't tell whether the subagent was " +
		"reserved. Check the session database with Repair in /storage."
)

// VerifyClaim is the claim check the owner runs on each request of an execution, after PublicationTarget resolved the session the request
// addresses. It is one read, without the epoch fence and without the turn generation of the session. An execution the store does not have
// is not_found, an execution assigned to another session is permission_denied, a generation other than the execution's is
// stale_generation, and a secret that does not prove the stored digest is permission_denied, in that order, so a secret that is not
// identity text is invalid_params only once the execution matched. It answers the record of the execution, a terminal one included.
func (e executions) VerifyClaim(ctx context.Context, execution, session string, generation authority.Generation,
	secret string) (workers.Record, error) {
	var row executionRow
	var found bool
	err := e.s.readRetrying(ctx, func(db *sql.DB) error {
		var err error
		row, found, err = executionOf(ctx, db, execution)
		return err
	})
	switch {
	case err != nil:
		return workers.Record{}, err
	case !found:
		return workers.Record{}, fault.Refuse(fault.ReasonNotFound, "execution_id", "no execution has this id")
	case row.Session != session:
		return workers.Record{}, &fault.ProofRejected{Entity: "execution", ID: execution, Field: "session_id",
			Detail: "the execution belongs to another session"}
	case row.Generation != generation:
		return workers.Record{}, &fault.Stale{Kind: fault.StaleGeneration, Entity: "execution", ID: execution, Field: "generation",
			Detail: "the execution runs another turn"}
	}
	proved, err := workers.Proves(row.Digest, secret)
	if err != nil {
		return workers.Record{}, err
	}
	if !proved {
		return workers.Record{}, &fault.ProofRejected{Entity: "execution", ID: execution, Field: "adoption_secret",
			Detail: "the secret does not prove the execution"}
	}
	return row.record()
}

// ReserveAdmission reserves the private compute execution of an admitted input that reserve.Epoch started, and answers its scope with the
// epoch. The checks before the store are reservation, and the write is reserveIn
func (e executions) ReserveAdmission(ctx context.Context, reserve workers.Reserve) (workers.Scope, error) {
	s := e.s
	if err := reservation(reserve); err != nil {
		return workers.Scope{}, err
	}
	var scope workers.Scope
	var session, target string
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		scope, session, target, err = s.reserveIn(ctx, tx, reserve, workers.KindCompute)
		return err
	})
	if err != nil {
		return workers.Scope{}, typed(err, session)
	}
	if target != session {
		s.changed(session, target)
	} else {
		s.changed(target)
	}
	return scope, nil
}

// reservation runs the checks of a reservation before the store: a secret that is not identity text, a process id below 1 and a start
// time that is not a finite number from 0 are invalid_params
func reservation(reserve workers.Reserve) error {
	if err := authority.Identity("secret", reserve.Secret); err != nil {
		return err
	}
	switch {
	case reserve.PID < 1:
		return fault.Refuse(fault.ReasonInvalidParams, "pid", "the process id of the execution is not a whole number from 1")
	case math.IsNaN(reserve.Birth) || math.IsInf(reserve.Birth, 0) || reserve.Birth < 0:
		return fault.Refuse(fault.ReasonInvalidParams, "birth", "the start time of the process is not a finite number from 0")
	}
	return nil
}

// reserveIn reserves the execution of kind for the admitted input inside a write that the caller runs, and returns its scope, the session
// the input was sent to (set as soon as the input is read, also with a refusal) and the session the execution runs on. In order it runs
// the epoch fence, refuses an input with no live row and no retired copy as not_found, an input that is not the running turn of the epoch
// as producer_not_started, a stored sender that does not belong to reserve.Principal under reserve.Owner as permission_denied, a session of
// the input the store does not have as not_found and one that moved on from the turn of the input as stale_generation. The session the
// local conversation of the input routes to now is where the execution runs, where a receipt whose lineage does not validate is
// storage_unavailable. An input that already has its execution is admission_conflict, never a replay, and a live execution on the session
// it runs on is stale_generation. Then that session takes the generation of the input and joins the lineage of the input when it is not
// the session the input was sent to, and a registered execution of kind is inserted that keeps the digest of the claim of its scope for
// reserve.Claimant(). The queue and the identity of the input stay with the session it was sent to. Its refusals are plain
func (s *store) reserveIn(ctx context.Context, tx *sql.Tx, reserve workers.Reserve, kind workers.Kind) (workers.Scope, string, string, error) {
	if err := s.fence(ctx, tx, reserve.Epoch); err != nil {
		return workers.Scope{}, "", "", err
	}
	row, err := admissionRow(ctx, tx, reserve.Admission)
	if err != nil {
		return workers.Scope{}, "", "", err
	}
	session := row.Session
	if row.Status != string(authority.AdmissionStarted) || !row.Epoch.Valid || authority.Epoch(row.Epoch.Int64) != reserve.Epoch {
		return workers.Scope{}, session, "", fault.Refuse(fault.ReasonProducerNotStarted, "admission_id", "the input is not the running turn of this epoch")
	}
	if !authority.SameOwner(string(row.Principal), string(reserve.Principal), reserve.Owner) {
		return workers.Scope{}, session, "", fault.Refuse(fault.ReasonPermissionDenied, "principal_id", "the input belongs to another sender")
	}
	_, current, err := runtimeOf(ctx, tx, row.Session)
	if err != nil {
		return workers.Scope{}, session, "", err
	}
	generation := authority.Generation(row.Generation.Int64)
	if !row.Generation.Valid || current != generation {
		return workers.Scope{}, session, "", fault.Refuse(fault.ReasonStaleGeneration, "generation", "the session moved on from the turn of the input")
	}
	target, err := physicalTarget(ctx, tx, row.Session)
	if err != nil {
		return workers.Scope{}, session, "", err
	}
	execution := workers.AdmissionExecution(row.ID)
	_, taken, err := executionOf(ctx, tx, execution)
	if err != nil {
		return workers.Scope{}, session, target, err
	}
	if taken {
		return workers.Scope{}, session, target, fault.Refuse(fault.ReasonAdmissionConflict, "execution_id", "the input already has its execution")
	}
	live, err := workerStates(ctx, tx, []string{target})
	if err != nil {
		return workers.Scope{}, session, target, err
	}
	if len(live) > 0 {
		return workers.Scope{}, session, target, fault.Refuse(fault.ReasonStaleGeneration, "session_id", "another execution holds the session the input runs on")
	}
	if err := s.check(ctx, tx, target, false); err != nil {
		return workers.Scope{}, session, target, err
	}
	// The fence of the execution follows the session it runs on, while the queue and the identity of the input stay where it was sent
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET runtime_generation = ? WHERE id = ?`, int64(generation), target); err != nil {
		return workers.Scope{}, session, target, err
	}
	if target != row.Session {
		if _, err := tx.ExecContext(ctx, `UPDATE admissions SET lineage_json = json_insert(lineage_json, '$[#]', ?) WHERE admission_id = ?`,
			target, row.ID); err != nil {
			return workers.Scope{}, session, target, err
		}
	}
	scope := workers.Scope{Profile: reserve.Profile, Session: target, Execution: execution, Generation: generation, PID: reserve.PID,
		Birth: reserve.Birth, Secret: reserve.Secret, Epoch: reserve.Epoch}
	claim, err := scope.Claim(reserve.Claimant())
	if err != nil {
		return workers.Scope{}, session, target, err
	}
	digest, err := workers.SecretDigest(claim)
	if err != nil {
		return workers.Scope{}, session, target, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status,
		adoption_digest) VALUES (?, ?, ?, ?, ?, 'registered', ?)`, execution, target, string(kind), int64(reserve.Epoch),
		int64(generation), digest); err != nil {
		return workers.Scope{}, session, target, err
	}
	return scope, session, target, nil
}

// LoseReservation revokes the execution reserved for an admitted input whose goroutine ended before its first write, under the epoch that
// reserved it, so the input is never run again on its own. In one write it runs the epoch fence, refuses an input with no live row and
// no retired copy as not_found, and refuses an input that is not the running turn of the epoch at the generation, and an execution that
// is missing, is not the reservation of that input or runs at another generation or epoch, as stale_generation, so a second loss is
// refused and never applied again. The execution then becomes terminal with its descendants and its read receipts retired, the input
// becomes unknown, which holds the inputs queued behind it until it is resolved, and the revision of the session the input was sent to
// moves by one.
func (e executions) LoseReservation(ctx context.Context, epoch authority.Epoch, admission, execution string,
	generation authority.Generation) error {
	s := e.s
	var session string
	err := s.write(ctx, func(tx *sql.Tx) error {
		session = ""
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		row, err := admissionRow(ctx, tx, admission)
		if err != nil {
			return err
		}
		session = row.Session
		if row.Status != string(authority.AdmissionStarted) || !row.Epoch.Valid || authority.Epoch(row.Epoch.Int64) != epoch ||
			!row.Generation.Valid || authority.Generation(row.Generation.Int64) != generation {
			return fault.Refuse(fault.ReasonStaleGeneration, "admission_id", "the input is no longer the running turn of this epoch")
		}
		worker, found, err := executionOf(ctx, tx, execution)
		if err != nil {
			return err
		}
		if !found || execution != workers.AdmissionExecution(row.ID) || worker.Generation != generation || worker.Epoch != epoch {
			return fault.Refuse(fault.ReasonStaleGeneration, "execution_id", "the execution is not the reservation of this turn")
		}
		if err := s.check(ctx, tx, row.Session, false); err != nil {
			return err
		}
		if err := endExecution(ctx, tx, execution); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE admissions SET status = 'unknown' WHERE admission_id = ?`, row.ID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET runtime_revision = runtime_revision + 1 WHERE id = ?`, row.Session)
		return err
	})
	if err != nil {
		return typed(err, session)
	}
	s.changed(session)
	return nil
}

// ReserveChild runs child.reserve on the receipt stream of at.Execution with the payload as sent and answers the stored reservation. The
// receipt digest covers that payload alone, {"secret"}, and claim is taken as given, so a resend with other limits or another refusal
// replays the stored answer. Past the fences and the replay, a payload with another key or without a secret of
// workers.ChildSecretMin to workers.ChildSecretMax characters is invalid_params. A code from claim.Refuses, counted over the live direct
// children of the execution, is a committed receipt that answers the code. Otherwise a subagent session is made and a running child
// execution of at.Execution is inserted on it at generation 0 under at.Epoch, keeping the digest of the claim of its scope for
// claim.Principal. The session comes from at.Session with the subagent relation and source, takes claim.Profile, or the profile of its
// parent when that is empty, and the owner-reserved facts of the claim. A working folder the claim leaves empty, the git branch and the
// repository root are its parent's, and its model settings name the parent it was delegated from.
func (e executions) ReserveChild(ctx context.Context, at workers.Ident, payload json.RawMessage,
	claim workers.ChildClaim) (workers.ChildReservation, error) {
	ops := map[string]operation{workers.OpChildReserve: e.s.reserveChild(at, claim)}
	answer, err := e.s.receipt(ctx, at, workers.OpChildReserve, payload, ops)
	if err != nil {
		return workers.ChildReservation{}, err
	}
	return reserveAnswer(answer)
}

// reserveChild returns the operation child.reserve for the write at at under the claim: the refusal of the claim as the stored answer, or
// a new subagent session with its running child execution
func (s *store) reserveChild(at workers.Ident, claim workers.ChildClaim) operation {
	return func(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
		secret, ok := payload.Value("secret").(string)
		if payload.Len() != 1 || !ok || reserveChars(secret) < workers.ChildSecretMin || reserveChars(secret) > workers.ChildSecretMax {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "secret", "a reservation carries one secret of 16 to 256 characters and nothing else")
		}
		low, high := workers.Descendants(at.Execution)
		var live int
		// A direct child has no further separator past the prefix that the low bound of the range is
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_executions WHERE execution_id >= ? AND execution_id < ?
			AND instr(substr(execution_id, length(?) + 1), '/') = 0 AND status <> 'terminal'`, low, high, low).Scan(&live); err != nil {
			return nil, err
		}
		if code := claim.Refuses(at.Execution, live); code != "" {
			return workers.ChildReservation{Refused: code}, nil
		}
		var profile string
		var cwd, branch, root sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT profile, cwd, git_branch, git_repo_root FROM sessions WHERE id = ?`, session).Scan(&profile, &cwd,
			&branch, &root)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil, fault.Refuse(fault.ReasonNotFound, "session_id", "no session has this id")
		case err != nil:
			return nil, err
		}
		started := time.Now()
		id, err := reserveSessionID(ctx, tx, started)
		if err != nil {
			return nil, err
		}
		marker, err := json.Marshal(map[string]string{reserveDelegateKey: session})
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, created_by, relation, conversation_id, subagent_id,
			transcript_path, model_config, parent_session_id, started_at, cwd, git_branch, git_repo_root, billing_provider, account)
			VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, NULLIF(?, ''), ?, ?, NULLIF(?, ''), ?)`, id,
			cmp.Or(claim.Profile, profile), sessions.SourceSubagent, surfaceName(sessions.SourceSubagent), s.self(), sessions.RelationSubagent, id,
			claim.Subagent, claim.Transcript, string(marker), session, seconds(started), cmp.Or(claim.Directory, cwd.String), branch, root,
			claim.Provider, claim.Account); err != nil {
			return nil, err
		}
		child := workers.Child{Session: id, Execution: workers.ChildExecution(at.Execution)}
		proof, err := claim.Scope(child, secret).Claim(claim.Principal)
		if err != nil {
			return nil, err
		}
		digest, err := workers.SecretDigest(proof)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status,
			adoption_digest) VALUES (?, ?, ?, ?, ?, 'running', ?)`, child.Execution, child.Session, string(workers.KindChild), int64(at.Epoch),
			int64(child.Generation), digest); err != nil {
			return nil, err
		}
		return workers.ChildReservation{Child: &child}, nil
	}
}

// reserveSessionID returns a new id for a reserved subagent session, minted from the clock reading the session starts at: an id that no
// session holds and that no delete retired, so the subagent never lands beside the marker of a deleted session
func reserveSessionID(ctx context.Context, tx *sql.Tx, at time.Time) (string, error) {
	for range reserveMints {
		id := sessions.NewID(at, sessions.DefaultHex)
		var taken int
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sessions WHERE id = ?) OR EXISTS (SELECT 1 FROM retired_sessions
			WHERE session_id = ?)`, id, id).Scan(&taken); err != nil {
			return "", err
		}
		if taken == 0 {
			return id, nil
		}
	}
	return "", fault.Refuse(fault.ReasonStorageUnavailable, "session_id", "every new session id tried for the subagent was taken")
}

// reserveChars counts the characters of text the way Python counts a str, which the bounds of a child secret count in: a lone surrogate
// in its three-byte form is one character, and so is each byte that is not UTF-8
func reserveChars(text string) int {
	count := 0
	for i := 0; i < len(text); count++ {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == utf8.RuneError && size == 1 && i+3 <= len(text) && text[i] == 0xed && text[i+1] >= 0xa0 && text[i+1] <= 0xbf &&
			text[i+2] >= 0x80 && text[i+2] <= 0xbf {
			size = 3
		}
		i += size
	}
	return count
}

// reserveAnswer reads the stored result of child.reserve: the child the reservation made, or the code it refused with. Any other shape is
// a permanent store failure, because the store never stores one
func reserveAnswer(raw json.RawMessage) (workers.ChildReservation, error) {
	var reservation workers.ChildReservation
	if err := json.Unmarshal(raw, &reservation); err != nil {
		return workers.ChildReservation{}, &fault.StoreError{Kind: fault.ErrPermanent, Text: reserveUnreadable, Err: err}
	}
	refused, made := reservation.Refused != "", reservation.Child != nil
	if refused == made || made && (reservation.Child.Session == "" || reservation.Child.Execution == "") {
		return workers.ChildReservation{}, &fault.StoreError{Kind: fault.ErrPermanent, Text: reserveUnreadable,
			Err: errors.New("the stored answer of child.reserve is neither one child nor one refusal code")}
	}
	return reservation, nil
}

// ExecutionSession returns the session the execution is assigned to, and an empty string for an empty id or an id no execution has.
func (e executions) ExecutionSession(ctx context.Context, execution string) (string, error) {
	if execution == "" {
		return "", nil
	}
	var session string
	err := e.s.readRetrying(ctx, func(db *sql.DB) error {
		session = ""
		err := db.QueryRowContext(ctx, `SELECT session_id FROM worker_executions WHERE execution_id = ?`, execution).Scan(&session)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return "", err
	}
	return session, nil
}

// LiveWorker reports whether any execution in the store is not terminal.
func (e executions) LiveWorker(ctx context.Context) (bool, error) {
	live := false
	err := e.s.readRetrying(ctx, func(db *sql.DB) error {
		var found int
		err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM worker_executions WHERE status <> 'terminal')`).Scan(&found)
		live = found == 1
		return err
	})
	if err != nil {
		return false, err
	}
	return live, nil
}
