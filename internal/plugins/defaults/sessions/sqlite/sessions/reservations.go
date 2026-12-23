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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Execution reservation and ledger read operations after caller principal/identity verification.

const (
	// reserveDelegateKey is stored in a reserved subagent's model_config to identify its parent session.
	reserveDelegateKey = sessions.DelegateFromKey
	// reserveMints caps ID collision retries when minting a subagent session ID.
	reserveMints = 64
	// reserveUnreadable is returned when a stored child.reserve receipt fails decoding or invariant checks.
	reserveUnreadable = "Stored subagent reservation answer is unreadable, so icebath cannot determine whether the subagent was " +
		"reserved. Run /storage repair to check the session database."
)

// VerifyClaim validates an execution's session assignment, turn generation, and proof secret.
// Returns not_found, permission_denied, or stale_generation in priority order, returning the Record on match (including terminal executions).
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
		return workers.Record{}, fault.Refuse(fault.ReasonNotFound, "execution_id", "execution not found")
	case row.Session != session:
		return workers.Record{}, &fault.ProofRejected{Entity: "execution", ID: execution, Field: "session_id",
			Detail: "execution belongs to another session"}
	case row.Generation != generation:
		return workers.Record{}, &fault.Stale{Kind: fault.StaleGeneration, Entity: "execution", ID: execution, Field: "generation",
			Detail: "execution is running a different turn"}
	}
	proved, err := workers.Proves(row.Digest, secret)
	if err != nil {
		return workers.Record{}, err
	}
	if !proved {
		return workers.Record{}, &fault.ProofRejected{Entity: "execution", ID: execution, Field: "adoption_secret",
			Detail: "secret does not prove execution"}
	}
	return row.record()
}

// ReserveAdmission reserves a compute execution for an admitted input within reserve.Epoch and returns its scope.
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

// reservation validates secret syntax, PID >= 1, and finite non-negative Birth before starting a transaction.
func reservation(reserve workers.Reserve) error {
	if err := authority.Identity("secret", reserve.Secret); err != nil {
		return err
	}
	switch {
	case reserve.PID < 1:
		return fault.Refuse(fault.ReasonInvalidParams, "pid", "execution PID must be an integer >= 1")
	case math.IsNaN(reserve.Birth) || math.IsInf(reserve.Birth, 0) || reserve.Birth < 0:
		return fault.Refuse(fault.ReasonInvalidParams, "birth", "process start time must be finite and >= 0")
	}
	return nil
}

// reserveIn runs inside a write transaction to verify epoch, admission state, sender ownership, turn generation,
// routed target session, and execution exclusivity, then updates runtime_generation and inserts the registered worker execution.
// Returns the scope, original admission session, and target execution session.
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
		return workers.Scope{}, session, "", fault.Refuse(fault.ReasonProducerNotStarted, "admission_id", "input is not the active turn of this epoch")
	}
	if !authority.SameOwner(string(row.Principal), string(reserve.Principal), reserve.Owner) {
		return workers.Scope{}, session, "", fault.Refuse(fault.ReasonPermissionDenied, "principal_id", "input belongs to another principal")
	}
	_, current, err := runtimeOf(ctx, tx, row.Session)
	if err != nil {
		return workers.Scope{}, session, "", err
	}
	generation := authority.Generation(row.Generation.Int64)
	if !row.Generation.Valid || current != generation {
		return workers.Scope{}, session, "", fault.Refuse(fault.ReasonStaleGeneration, "generation", "session moved past this input's turn")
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
		return workers.Scope{}, session, target, fault.Refuse(fault.ReasonAdmissionConflict, "execution_id", "input already has an execution")
	}
	live, err := workerStates(ctx, tx, []string{target})
	if err != nil {
		return workers.Scope{}, session, target, err
	}
	if len(live) > 0 {
		return workers.Scope{}, session, target, fault.Refuse(fault.ReasonStaleGeneration, "session_id", "another execution is active on the target session")
	}
	if err := s.check(ctx, tx, target, false); err != nil {
		return workers.Scope{}, session, target, err
	}
	// Execution fencing tracks the physical target session while queue and input identity stay on the admission session.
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

// LoseReservation revokes a reserved execution that failed before its first write, marking the execution terminal,
// setting the admission status to unknown (blocking queued inputs until resolved), and bumping runtime_revision.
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
			return fault.Refuse(fault.ReasonStaleGeneration, "admission_id", "input is no longer the active turn of this epoch")
		}
		worker, found, err := executionOf(ctx, tx, execution)
		if err != nil {
			return err
		}
		if !found || execution != workers.AdmissionExecution(row.ID) || worker.Generation != generation || worker.Epoch != epoch {
			return fault.Refuse(fault.ReasonStaleGeneration, "execution_id", "execution is not the reservation for this turn")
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

// ReserveChild executes child.reserve on the receipt stream for at.Execution.
// The receipt digest covers only {"secret"}; claim policy is evaluated live on first commit
// to either record a refusal receipt or create a subagent session and running child execution.
func (e executions) ReserveChild(ctx context.Context, at workers.Ident, payload json.RawMessage,
	claim workers.ChildClaim) (workers.ChildReservation, error) {
	ops := map[string]operation{workers.OpChildReserve: e.s.reserveChild(at, claim)}
	answer, err := e.s.receipt(ctx, at, workers.OpChildReserve, payload, ops)
	if err != nil {
		return workers.ChildReservation{}, err
	}
	return reserveAnswer(answer)
}

// reserveChild builds the transactional handler for child.reserve under at and claim.
func (s *store) reserveChild(at workers.Ident, claim workers.ChildClaim) operation {
	return func(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
		secret, ok := payload.Value("secret").(string)
		if payload.Len() != 1 || !ok || reserveChars(secret) < workers.ChildSecretMin || reserveChars(secret) > workers.ChildSecretMax {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "secret", "reservation requires only a secret between 16 and 256 characters")
		}
		low, high := workers.Descendants(at.Execution)
		var live int
		// Direct children have no additional '/' separator past the child-prefix lower bound.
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
			return nil, fault.Refuse(fault.ReasonNotFound, "session_id", "session not found")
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

// reserveSessionID generates a new session ID that is unused by any active or retired session.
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
	return "", fault.Refuse(fault.ReasonStorageUnavailable, "session_id", "all candidate session IDs for subagent were already taken")
}

// reserveChars counts characters using Python str length semantics (lone UTF-8 surrogates and invalid bytes count as 1 each).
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

// reserveAnswer decodes a stored child.reserve receipt into a ChildReservation or returns a permanent store error.
func reserveAnswer(raw json.RawMessage) (workers.ChildReservation, error) {
	var reservation workers.ChildReservation
	if err := json.Unmarshal(raw, &reservation); err != nil {
		return workers.ChildReservation{}, &fault.StoreError{Kind: fault.ErrPermanent, Text: reserveUnreadable, Err: err}
	}
	refused, made := reservation.Refused != "", reservation.Child != nil
	if refused == made || made && (reservation.Child.Session == "" || reservation.Child.Execution == "") {
		return workers.ChildReservation{}, &fault.StoreError{Kind: fault.ErrPermanent, Text: reserveUnreadable,
			Err: errors.New("stored child.reserve answer contains neither a valid child nor a refusal code")}
	}
	return reservation, nil
}

// ExecutionSession returns the session ID assigned to execution, or "" if execution is empty or not found.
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
