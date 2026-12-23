package room

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Capture bounds for room work evidence snapshots. Snapshots exceeding these limits become partial with an empty list.
const (
	evidenceTasks = 128
	evidenceRuns  = 256
	evidenceBytes = 128 << 10
	// maxSpans caps the number of authority transfers reconstructed from a room log.
	maxSpans = 1024
)

// evidenceLimits lists standard disclosures included in every work evidence record.
var evidenceLimits = []string{
	"Pending user approvals are excluded.",
	"Intermediate execution steps during a reply are excluded.",
	"External side effects outside the room are excluded.",
	"Missing replies may still have executed.",
	"Replies cannot be resumed from this record.",
}

// successorLimit discloses that evidence captured at epoch > 1 excludes work performed under prior hosts.
const successorLimit = "Work performed by prior hosts is excluded."

// limitsOf returns the disclosure list for a room at the given epoch.
func limitsOf(epoch int64) []string {
	if epoch > 1 {
		return append(slices.Clone(evidenceLimits), successorLimit)
	}
	return evidenceLimits
}

// Partial evidence reason codes indicating why task and run lists are empty.
const (
	// PartialBounds indicates the room exceeded work snapshot task, run, or byte limits.
	PartialBounds = "too_much_work"
	// PartialMissing indicates the database is missing the tasks table needed to survey work.
	PartialMissing = "tasks_missing"
	// PartialUnsupported indicates stored task records failed decoding or consistency validation.
	PartialUnsupported = "unreadable_work"
)

// Work row disposition values (additional values: superseded, historical, invalid).
const (
	workCurrent = "current"
	workInvalid = "invalid"
)

var (
	// errDamaged indicates a stored work row failed validation and was quarantined as invalid in the current transaction.
	errDamaged = errors.New("The room work record on disk is corrupted, so it was marked invalid and will not be replaced for this host and epoch.")
	// errSetAside indicates a work row was already quarantined as invalid in an earlier transaction.
	errSetAside = errors.New("The room work record for this host and epoch was previously marked invalid, so no evidence is stored or sent.")
)

// sha256Hex validates lowercase hexadecimal SHA-256 digests in evidence payloads.
var sha256Hex = lazyRegexp(`^[0-9a-f]{64}$`)

// Evidence captures a point-in-time snapshot of unfinished work, active remote guest runs, and the latest stop signal for a hosted room epoch so a successor host has handoff visibility.
type Evidence struct {
	Room      string `json:"room"`
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	// Roster is the SHA-256 digest of the canonical room member list.
	Roster string `json:"roster"`
	// Through is the latest covered log seq, and Anchor is its canonical SHA-256 digest.
	Through int64  `json:"through"`
	Anchor  string `json:"anchor"`
	// Lineage is the SHA-256 digest of the room's authority span history.
	Lineage string `json:"lineage"`
	// Partial gives the reason code if Tasks and Runs were omitted.
	Partial string         `json:"partial,omitempty"`
	Tasks   []EvidenceTask `json:"tasks"`
	Runs    []EvidenceRun  `json:"runs"`
	Stop    EvidenceStop   `json:"stop"`
	Limits  []string       `json:"limits"`
	// Revision increments from 1 on each change within the epoch. Digest covers the snapshot excluding Revision, Digest, and Captured.
	Revision int64     `json:"revision"`
	Digest   string    `json:"digest"`
	Captured time.Time `json:"captured"`
}

// EvidenceTask summarizes an open or unpublished reply task included in an Evidence snapshot.
type EvidenceTask struct {
	Task   string `json:"task"`
	Thread string `json:"thread"`
	Turn   string `json:"turn"`
	Source int64  `json:"source"`
	// Digest is the canonical work hash, Member is the target member ID, and Answers describes who executes the reply.
	Digest  string `json:"digest"`
	Member  string `json:"member"`
	Answers string `json:"answers"`
	// Current task execution status and counters.
	Status     string `json:"status"`
	Generation int64  `json:"generation"`
	Cancels    int64  `json:"cancels"`
	Settlement string `json:"settlement,omitempty"`
	Cancel     string `json:"cancel,omitempty"`
}

// EvidenceRun describes an active remote member run tracked in an Evidence snapshot.
type EvidenceRun struct {
	Task         string `json:"task"`
	Generation   int64  `json:"generation"`
	Member       string `json:"member"`
	Installation string `json:"installation"`
	Profile      string `json:"profile"`
	Run          string `json:"run"`
	// Authority and Epoch identify the hosting context when dispatched. Session is omitted until reported by the remote peer.
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	Session   string `json:"session,omitempty"`
}

// EvidenceStop records the most recent halt event in the room log.
type EvidenceStop struct {
	Seq    int64  `json:"seq"`
	Cancel string `json:"cancel,omitempty"`
}

// digest computes the canonical SHA-256 digest of the snapshot excluding Revision, Digest, and Captured.
func (e Evidence) digest() (string, error) {
	e.Revision, e.Digest, e.Captured = 0, "", time.Time{}
	return digestOf(e)
}

// empty clears task and run lists, sets the partial reason code, and updates Digest.
func (e *Evidence) empty(reason string) error {
	e.Tasks, e.Runs, e.Partial = []EvidenceTask{}, []EvidenceRun{}, reason
	digest, err := e.digest()
	e.Digest = digest
	return err
}

// digestOf returns the lowercase hex SHA-256 digest of value encoded as JSON.
func digestOf(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return hexSum(string(encoded)), nil
}

// hexSum returns the lowercase hex SHA-256 digest of text.
func hexSum(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// Span represents a contiguous range of log sequence numbers hosted by Authority at Epoch starting at From.
type Span struct {
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	From      int64  `json:"from"`
}

// history reconstructs and validates the complete authority span chain for found from its Claim and Loss events.
func history(ctx context.Context, q sqlitex.Querier, found Room) ([]Span, error) {
	transfers, err := events(ctx, q, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND kind IN (?, ?) ORDER BY seq LIMIT ?`, found.ID,
		KindClaim, KindLoss, maxSpans)
	if err != nil {
		return nil, err
	}
	if len(transfers) >= maxSpans {
		return nil, refuse(causeInvalid, "Room %s log has %d or more authority transfers, exceeding the limit.",
			found.ID, maxSpans)
	}
	if len(transfers) == 0 {
		if found.Epoch != 1 {
			return nil, refuse(causeInvalid, "Room %s log does not explain how it reached epoch %d.", found.ID,
				found.Epoch)
		}
		return []Span{{Authority: found.Authority, Epoch: 1, From: 0}}, nil
	}
	var spans []Span
	for _, event := range transfers {
		previous, next, epoch := "", "", int64(0)
		switch said := event.Payload.(type) {
		case Claim:
			previous, next, epoch = said.Previous, said.Authority, said.Epoch
		case Loss:
			previous, next, epoch = said.Previous, said.Authority, said.Epoch
		}
		if len(spans) == 0 {
			if err := exact(previous, "first host"); err != nil {
				return nil, refuse(causeInvalid, "Room %s log does not specify the initial host.", found.ID)
			}
			spans = append(spans, Span{Authority: previous, Epoch: 1, From: 0})
		}
		if event.Actor != handover() {
			return nil, refuse(causeInvalid, "Authority transfer at event %d in room %s has an invalid system actor.",
				event.Seq, found.ID)
		}
		last := spans[len(spans)-1]
		if previous != last.Authority || epoch != last.Epoch+1 || event.Epoch != epoch || event.Seq <= last.From || exact(next,
			"next host") != nil {
			return nil, refuse(causeInvalid, "Authority transfer at event %d in room %s does not follow the previous host.",
				event.Seq, found.ID)
		}
		spans = append(spans, Span{Authority: next, Epoch: epoch, From: event.Seq})
	}
	if last := spans[len(spans)-1]; last.Authority != found.Authority || last.Epoch != found.Epoch {
		return nil, refuse(causeInvalid, "Room %s log does not match its current host and epoch.", found.ID)
	}
	return spans, nil
}

// History returns the room's authority spans from creation through the current epoch (including disbanded rooms).
func (s *Store) History(ctx context.Context, room string) ([]Span, error) {
	var out []Span
	err := s.read(ctx, func(q sqlitex.Querier) error {
		found, err := wanted(ctx, q, room, true)
		if err != nil {
			return err
		}
		out, err = history(ctx, q, found)
		return err
	})
	return out, err
}

// prefix validates that events 1..through are contiguous and match their corresponding authority span epochs and actor rules.
func prefix(ctx context.Context, q sqlitex.Querier, found Room, spans []Span, through int64) error {
	var count, low, high int64
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MIN(seq), 0), COALESCE(MAX(seq), 0) FROM events WHERE room_id = ? AND `+
		`seq <= ?`, found.ID, through).Scan(&count, &low, &high); err != nil {
		return err
	}
	if count != through || through > 0 && (low != 1 || high != through) {
		return refuse(causeInvalid, "Room %s log has sequence gaps before event %d, preventing evidence capture.", found.ID,
			through)
	}
	for i, span := range spans {
		from, to := max(span.From, 1), through
		if i+1 < len(spans) {
			to = min(to, spans[i+1].From-1)
		}
		if from > to {
			continue
		}
		// Span 1 begins at room creation and contains no authority transfer event.
		boundary := int64(0)
		if span.Epoch > 1 {
			boundary = span.From
		}
		var wrong int64
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE room_id = ? AND seq BETWEEN ? AND ? AND (epoch != ? OR `+
			`(kind IN (?, ?)) != (seq = ?) OR CASE WHEN json_valid(actor) THEN json_extract(actor, '$.kind') = ? AND `+
			`json_extract(actor, '$.id') IS NOT ? ELSE 1 END)`, found.ID, from, to, span.Epoch, KindClaim, KindLoss, boundary, ActorHost,
			span.Authority).Scan(&wrong); err != nil {
			return err
		}
		if wrong > 0 {
			return refuse(causeInvalid, "Room %s log contains events in %d..%d inconsistent with host %s at epoch %d.", found.ID, from, to, span.Authority, span.Epoch)
		}
	}
	return nil
}

// capture updates the hosted room's work evidence snapshot inside a savepoint so storage or corruption errors roll back cleanly without blocking state transitions, while invalid roster or lineage errors fail the outer transaction.
func (t *tx) capture(ctx context.Context, room string) error {
	found, ok, err := roomOf(ctx, t, room)
	if err != nil || !ok || !found.Live() {
		return err
	}
	if _, _, err := seated(found.Members); err != nil {
		return err
	}
	spans, err := history(ctx, t, found)
	if err != nil {
		return err
	}
	var self string
	if err := t.QueryRowContext(ctx, `SELECT value FROM meta WHERE name = 'authority'`).Scan(&self); err != nil {
		return err
	}
	if found.Authority != self {
		return nil
	}
	if _, err := t.ExecContext(ctx, `SAVEPOINT work_capture`); err != nil {
		return err
	}
	_, err = t.record(ctx, found, spans)
	switch {
	case err == nil:
	case errors.Is(err, errSetAside):
		log.Warn().Str("room", found.ID).Int64("epoch", found.Epoch).
			Msg("Room work record was previously marked invalid, skipping evidence capture for this epoch")
	case errors.Is(err, errDamaged):
		log.Warn().Str("room", found.ID).Int64("epoch", found.Epoch).
			Msg("Room work record is damaged, marking it invalid and skipping capture for this epoch")
	case ctx.Err() != nil || contended(err):
		// Outer write must abort and roll back cleanly.
		return err
	default:
		if undone := t.unwind(ctx, "work_capture"); undone != nil {
			return errors.Join(err, undone)
		}
		log.Warn().Str("room", found.ID).Err(err).Msg("Failed to capture room work record, keeping transaction change without evidence")
		return nil
	}
	_, err = t.ExecContext(ctx, `RELEASE work_capture`)
	return err
}

// unwind rolls back to savepoint and releases it.
func (t *tx) unwind(ctx context.Context, savepoint string) error {
	if _, err := t.ExecContext(ctx, `ROLLBACK TO `+savepoint); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `RELEASE `+savepoint)
	return err
}

// record builds and persists a new work evidence revision if the digest changed from the current stored record.
func (t *tx) record(ctx context.Context, found Room, spans []Span) (Evidence, error) {
	if found.Epoch > 1 {
		if err := prefix(ctx, t, found, spans, found.Latest); err != nil {
			return Evidence{}, err
		}
	}
	evidence, err := t.survey(ctx, found, spans)
	if err != nil {
		return Evidence{}, err
	}
	entry, have, err := scanEntry(t.QueryRowContext(ctx, `SELECT `+workColumns+` FROM work WHERE room_id = ? AND authority = ? AND epoch = ?`,
		found.ID, found.Authority, found.Epoch), false)
	if err != nil {
		return Evidence{}, err
	}
	var previous Evidence
	evidence.Revision = 1
	if have {
		if previous, err = t.kept(ctx, entry); err != nil {
			return Evidence{}, err
		}
		evidence.Revision = previous.Revision + 1
	}
	encoded, err := json.Marshal(evidence)
	if err != nil {
		return Evidence{}, err
	}
	if len(encoded) > evidenceBytes {
		if err := evidence.empty(PartialBounds); err != nil {
			return Evidence{}, err
		}
	}
	if err := evidence.fits(found, spans); err != nil {
		if evidence.Partial != "" {
			return Evidence{}, err
		}
		if err := evidence.empty(PartialUnsupported); err != nil {
			return Evidence{}, err
		}
		if err := evidence.fits(found, spans); err != nil {
			return Evidence{}, err
		}
	}
	if have && previous.Digest == evidence.Digest {
		return previous, nil
	}
	return evidence, t.keepEvidence(ctx, evidence)
}

// fits verifies that the evidence snapshot passes self-validation and aligns with the room roster and authority spans.
func (e Evidence) fits(found Room, spans []Span) error {
	if err := e.check(found.ID); err != nil {
		return err
	}
	for _, task := range e.Tasks {
		if member, ok := found.Member(task.Member); !ok || member.Answers() != task.Answers {
			return refuse(causeInvalid, "Task %s in the work record targets a member assignment absent from the room roster.", task.Task)
		}
	}
	for _, run := range e.Runs {
		member, ok := found.Member(run.Member)
		if !ok || member.Peer == nil || member.Peer.Installation != run.Installation || member.Peer.Profile != run.Profile {
			return refuse(causeInvalid, "Run %s in the work record does not match a remote peer member in the room roster.", run.Run)
		}
		if !slices.ContainsFunc(spans, func(span Span) bool { return span.Authority == run.Authority && span.Epoch == run.Epoch }) {
			return refuse(causeInvalid, "Run %s in the work record references a host epoch absent from the room history.", run.Run)
		}
	}
	return nil
}

// survey constructs a fresh Evidence snapshot from current room state, log tail, latest stop, and open work tables.
func (t *tx) survey(ctx context.Context, found Room, spans []Span) (Evidence, error) {
	evidence := Evidence{Room: found.ID, Authority: found.Authority, Epoch: found.Epoch, Through: found.Latest, Limits: limitsOf(found.Epoch),
		Tasks: []EvidenceTask{}, Runs: []EvidenceRun{}, Captured: time.UnixMilli(t.stamp())}
	_, roster, err := seated(found.Members)
	if err != nil {
		return Evidence{}, err
	}
	evidence.Roster = hexSum(roster)
	if evidence.Anchor, err = anchor(ctx, t, found.ID, found.Latest); err != nil {
		return Evidence{}, err
	}
	if evidence.Lineage, err = digestOf(spans); err != nil {
		return Evidence{}, err
	}
	var cancel string
	err = t.QueryRowContext(ctx, `SELECT seq, payload FROM events WHERE room_id = ? AND kind = ? ORDER BY seq DESC LIMIT 1`, found.ID,
		KindHalt).Scan(&evidence.Stop.Seq, &cancel)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return Evidence{}, err
	default:
		var halt Halt
		if err := json.Unmarshal([]byte(cancel), &halt); err != nil {
			return Evidence{}, err
		}
		evidence.Stop.Cancel = halt.Cancel
	}
	if err := t.outstanding(ctx, found, &evidence); err != nil {
		return Evidence{}, err
	}
	evidence.Digest, err = evidence.digest()
	return evidence, err
}

// anchor computes the canonical SHA-256 digest of event seq in room, or an empty JSON list digest for seq 0.
func anchor(ctx context.Context, q sqlitex.Querier, room string, seq int64) (string, error) {
	if seq == 0 {
		return digestOf([]any{})
	}
	var id, kind, actor, payload string
	var epoch, at int64
	err := q.QueryRowContext(ctx, `SELECT id, kind, actor, epoch, payload, created_at FROM events WHERE room_id = ? AND seq = ?`, room,
		seq).Scan(&id, &kind, &actor, &epoch, &payload, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", refuse(causeInvalid, "Room %s log is missing anchor event %d for its work record.", room, seq)
	}
	if err != nil {
		return "", err
	}
	return digestOf([]any{seq, id, kind, actor, epoch, payload, at})
}

// openTask filters for tasks not yet terminal or lacking a published outcome event in the log.
const openTask = `(t.status NOT IN ('settled', 'failed', 'cancelled') OR NOT EXISTS (SELECT 1 FROM publications p WHERE p.room_id = ` +
	`t.room_id AND p.task_id = t.id AND p.kind IN ('turn.settled', 'turn.failed', 'turn.cancelled')))`

// outstanding populates open tasks and remote guest runs in evidence, setting Partial if tables are missing, limits are exceeded, or stored rows are unreadable.
func (t *tx) outstanding(ctx context.Context, found Room, evidence *Evidence) error {
	tables, err := texts(ctx, t, `SELECT name FROM sqlite_master WHERE type = 'table' AND name IN ('tasks', 'publications')`)
	if err != nil {
		return err
	}
	if !slices.Contains(tables, "tasks") {
		evidence.Partial = PartialMissing
		return nil
	}
	// If publications is absent, treat all tasks as unpublished.
	published := slices.Contains(tables, "publications")
	open := ""
	if published {
		open = " AND " + openTask
	}
	type surveyed struct {
		task          EvidenceTask
		work          string
		source        int64
		settled, stop sql.NullString
	}
	rows, err := t.QueryContext(ctx, `SELECT t.id, t.thread_id, t.turn_id, t.source_seq, t.work, t.digest, t.status, t.generation, `+
		`t.cancels, t.settlement_id, t.cancel_id FROM tasks t WHERE t.room_id = ?`+open+` ORDER BY t.source_seq, t.created_at, t.id LIMIT ?`,
		found.ID, evidenceTasks+1)
	if err != nil {
		return err
	}
	var read []surveyed
	for rows.Next() {
		var each surveyed
		if err := rows.Scan(&each.task.Task, &each.task.Thread, &each.task.Turn, &each.source, &each.work, &each.task.Digest,
			&each.task.Status, &each.task.Generation, &each.task.Cancels, &each.settled, &each.stop); err != nil {
			rows.Close()
			return err
		}
		read = append(read, each)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	receipts, err := openReceipts(ctx, t, found.ID, published, evidenceRuns+1)
	if err != nil {
		return err
	}
	if len(read) > evidenceTasks || len(receipts) > evidenceRuns {
		evidence.Partial = PartialBounds
		return nil
	}
	tasks := make([]EvidenceTask, 0, len(read))
	for _, each := range read {
		var work Work
		if err := json.Unmarshal([]byte(each.work), &work); err != nil {
			evidence.Partial = PartialUnsupported
			return nil
		}
		encoded, digest, err := work.encoded()
		if err != nil || encoded != each.work || digest != each.task.Digest || work.Source != each.source || work.check() != nil {
			evidence.Partial = PartialUnsupported
			return nil
		}
		member, _ := found.Member(work.Member)
		each.task.Source, each.task.Member, each.task.Answers = work.Source, work.Member, member.Answers()
		each.task.Settlement, each.task.Cancel = each.settled.String, each.stop.String
		tasks = append(tasks, each.task)
	}
	runs := make([]EvidenceRun, 0, len(receipts))
	for _, receipt := range receipts {
		runs = append(runs, EvidenceRun{Task: receipt.Task, Generation: receipt.Generation, Member: receipt.Member,
			Installation: receipt.Installation, Profile: receipt.Profile, Run: receipt.Run, Authority: receipt.Authority, Epoch: receipt.Epoch,
			Session: receipt.Session})
	}
	evidence.Tasks, evidence.Runs = tasks, runs
	return nil
}

// workEntry holds a scanned row from either the work or work_sends table.
type workEntry struct {
	room, authority             string
	epoch, revision             int64
	digest, record, disposition string
	sent                        bool
	installation, route, status string
}

const (
	workColumns = "room_id, authority, epoch, revision, digest, record, disposition"
	sendColumns = workColumns + ", installation, route, status"
)

// scanEntry reads a work or work_sends row from row, returning false on sql.ErrNoRows.
func scanEntry(row scanner, sent bool) (workEntry, bool, error) {
	entry := workEntry{sent: sent}
	into := []any{&entry.room, &entry.authority, &entry.epoch, &entry.revision, &entry.digest, &entry.record, &entry.disposition}
	if sent {
		into = append(into, &entry.installation, &entry.route, &entry.status)
	}
	err := row.Scan(into...)
	if errors.Is(err, sql.ErrNoRows) {
		return workEntry{}, false, nil
	}
	return entry, err == nil, err
}

// readBack strictly decodes and validates the Evidence JSON stored in entry, returning errSetAside if already invalid or errDamaged on mismatch.
func (w workEntry) readBack() (Evidence, error) {
	if w.disposition == workInvalid {
		return Evidence{}, errSetAside
	}
	var evidence Evidence
	decoder := json.NewDecoder(strings.NewReader(w.record))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&evidence); err != nil {
		return Evidence{}, errDamaged
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Evidence{}, errDamaged
	}
	if evidence.check(w.room) != nil || evidence.Authority != w.authority || evidence.Epoch != w.epoch || evidence.Revision != w.revision ||
		evidence.Digest != w.digest {
		return Evidence{}, errDamaged
	}
	return evidence, nil
}

// kept decodes entry and marks current rows as invalid in place (preserving original bytes) if validation fails.
func (t *tx) kept(ctx context.Context, entry workEntry) (Evidence, error) {
	evidence, err := entry.readBack()
	if !errors.Is(err, errDamaged) || entry.disposition != workCurrent {
		return evidence, err
	}
	table := "work"
	match := "room_id IS ? AND authority IS ? AND epoch IS ? AND revision IS ? AND digest IS ? AND record IS ? AND disposition IS ?"
	args := []any{entry.room, entry.authority, entry.epoch, entry.revision, entry.digest, entry.record, entry.disposition}
	if entry.sent {
		table, match = "work_sends", match+" AND installation IS ? AND route IS ? AND status IS ?"
		args = append(args, entry.installation, entry.route, entry.status)
	}
	if _, err := t.ExecContext(ctx, `UPDATE `+table+` SET disposition = 'invalid' WHERE `+match, args...); err != nil {
		return Evidence{}, err
	}
	return Evidence{}, errDamaged
}

// budget checks that writing or replacing entry stays within the combined work-table limits (4 MiB and 512 rows), matching schema triggers.
func (t *tx) budget(ctx context.Context, entry workEntry) error {
	table, measure := "work", workRow
	key, keys := "room_id = ? AND authority = ? AND epoch = ?", []any{entry.room, entry.authority, entry.epoch}
	proposed := `SELECT ? AS room_id, ? AS revision, ? AS digest, ? AS record, ? AS authority, ? AS epoch`
	values := []any{entry.room, entry.revision, entry.digest, entry.record, entry.authority, entry.epoch}
	if entry.sent {
		table, measure, key = "work_sends", sendRow, key+" AND installation = ?"
		keys = append(keys, entry.installation)
		proposed += `, ? AS installation, ? AS route, ? AS status`
		values = append(values, entry.installation, entry.route, entry.status)
	}
	args := append(append(append([]any{}, keys...), values...), keys...)
	var full bool
	if err := t.QueryRowContext(ctx, `SELECT (`+workTotal+`) - COALESCE((SELECT `+measure+` FROM `+table+` WHERE `+key+`), 0) + `+
		`(SELECT `+measure+` FROM (`+proposed+`)) > `+workBytes+` OR (`+workRows+`) - (SELECT COUNT(*) FROM `+table+` WHERE `+key+`) + 1 > `+
		workCount, args...).Scan(&full); err != nil {
		return err
	}
	if full {
		return refuse(causeFull, "Room work storage quota exceeded. Work record for room %s could not be saved.", entry.room)
	}
	return nil
}

// keepEvidence upserts evidence as the current work record for its room, host, and epoch after checking storage quotas.
func (t *tx) keepEvidence(ctx context.Context, evidence Evidence) error {
	encoded, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	entry := workEntry{room: evidence.Room, authority: evidence.Authority, epoch: evidence.Epoch, revision: evidence.Revision,
		digest: evidence.Digest, record: string(encoded), disposition: workCurrent}
	if err := t.budget(ctx, entry); err != nil {
		return err
	}
	_, err = t.ExecContext(ctx, `INSERT INTO work (room_id, authority, epoch, revision, digest, record, disposition, captured_at) VALUES `+
		`(?, ?, ?, ?, ?, ?, 'current', ?) ON CONFLICT (room_id, authority, epoch) DO UPDATE SET revision = excluded.revision, digest = `+
		`excluded.digest, record = excluded.record, disposition = excluded.disposition, captured_at = excluded.captured_at`, entry.room,
		entry.authority, entry.epoch, entry.revision, entry.digest, entry.record, t.stamp())
	return err
}

// Records returns all readable work records for room ordered from newest epoch to oldest, omitting invalid or unreadable rows.
func (s *Store) Records(ctx context.Context, room string) ([]Evidence, error) {
	var out []Evidence
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT `+workColumns+` FROM work WHERE room_id = ? AND disposition != 'invalid' ORDER BY epoch `+
			`DESC, authority`, room)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			entry, _, err := scanEntry(rows, false)
			if err != nil {
				return err
			}
			evidence, err := entry.readBack()
			if err != nil {
				log.Warn().Str("room", room).Str("authority", entry.authority).Int64("epoch", entry.epoch).
					Msg("Skipping unreadable room work record")
				continue
			}
			out = append(out, evidence)
		}
		return rows.Err()
	})
	return out, err
}

// Evidence returns the current work record for room under its active host and epoch, or false if none is stored.
func (s *Store) Evidence(ctx context.Context, room string) (Evidence, bool, error) {
	var evidence Evidence
	var ok bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		evidence, ok = Evidence{}, false
		found, err := wanted(ctx, q, room, true)
		if err != nil {
			return err
		}
		entry, have, err := scanEntry(q.QueryRowContext(ctx, `SELECT `+workColumns+` FROM work WHERE room_id = ? AND authority = ? AND `+
			`epoch = ? AND disposition = 'current'`, found.ID, found.Authority, found.Epoch), false)
		if err != nil || !have {
			return err
		}
		evidence, err = entry.readBack()
		ok = err == nil
		return err
	})
	return evidence, ok, err
}

// check validates all structural, digest, size, disclosure, task, and run invariants on e for room.
func (e Evidence) check(room string) error {
	if e.Room != room || e.Epoch < 1 || e.Revision < 1 || e.Through < 0 {
		return refuse(causeInvalid, "Work record does not match room or has an invalid epoch, revision, or sequence.")
	}
	if err := exact(e.Authority, "host icebath"); err != nil {
		return err
	}
	digested := sha256Hex()
	for _, sum := range []string{e.Roster, e.Anchor, e.Lineage, e.Digest} {
		if !digested.MatchString(sum) {
			return refuse(causeInvalid, "Work record contains a digest that is not valid lowercase SHA-256 hex.")
		}
	}
	switch {
	case !slices.Equal(e.Limits, limitsOf(e.Epoch)):
		return refuse(causeInvalid, "Work record does not match the required disclosures for its epoch.")
	case len(e.Tasks) > evidenceTasks || len(e.Runs) > evidenceRuns:
		return refuse(causeInvalid, "Work record exceeds task or run entry limits.")
	case e.Partial != "" && e.Partial != PartialBounds && e.Partial != PartialMissing && e.Partial != PartialUnsupported:
		return refuse(causeInvalid, "Work record has an unknown partial reason code.")
	case e.Partial != "" && len(e.Tasks)+len(e.Runs) > 0:
		return refuse(causeInvalid, "A partial work record cannot list tasks or runs.")
	case e.Stop.Seq < 0 || e.Stop.Seq > e.Through:
		return refuse(causeInvalid, "Work record references a stop sequence past its anchor sequence.")
	}
	if e.Stop.Cancel != "" {
		if err := exact(e.Stop.Cancel, "stop id"); err != nil {
			return err
		}
	}
	if err := e.checkTasks(); err != nil {
		return err
	}
	if err := e.checkRuns(); err != nil {
		return err
	}
	digest, err := e.digest()
	if err != nil {
		return err
	}
	if digest != e.Digest {
		return refuse(causeInvalid, "Work record digest mismatch.")
	}
	encoded, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(encoded) > evidenceBytes {
		return refuse(causeInvalid, "Work record exceeds %d bytes.", evidenceBytes)
	}
	return nil
}

// checkTasks validates task identifiers, counters, status, digest format, and uniqueness across Tasks.
func (e Evidence) checkTasks() error {
	seen := map[string]bool{}
	digested := sha256Hex()
	for _, task := range e.Tasks {
		for _, field := range [][2]string{{task.Task, "task id"}, {task.Thread, "task thread"}, {task.Turn, "turn id"},
			{task.Member, "member id"}} {
			if err := exact(field[0], field[1]); err != nil {
				return err
			}
		}
		for _, field := range [][2]string{{task.Settlement, "settlement id"}, {task.Cancel, "stop id"}} {
			if field[0] == "" {
				continue
			}
			if err := exact(field[0], field[1]); err != nil {
				return err
			}
		}
		if strings.TrimSpace(task.Answers) == "" || task.Generation < 0 || task.Cancels < 0 || task.Source < 1 || task.Source > e.Through ||
			!knownStatus(task.Status) || !digested.MatchString(task.Digest) || seen[task.Task] {
			return refuse(causeInvalid, "Task %s in the work record has invalid fields or is duplicated.", task.Task)
		}
		seen[task.Task] = true
	}
	return nil
}

// checkRuns validates remote run identifiers, counters, epoch bounds, and uniqueness across Runs.
func (e Evidence) checkRuns() error {
	type named struct {
		task, member, installation, profile, authority string
		generation, epoch                              int64
	}
	seen := map[named]bool{}
	for _, run := range e.Runs {
		for _, field := range [][2]string{{run.Task, "task id"}, {run.Member, "member id"}, {run.Installation, "member icebath"},
			{run.Profile, "remote member profile"}, {run.Run, "run id"}, {run.Authority, "host icebath"}} {
			if err := exact(field[0], field[1]); err != nil {
				return err
			}
		}
		if run.Session != "" {
			if err := exact(run.Session, "member session"); err != nil {
				return err
			}
		}
		key := named{task: run.Task, member: run.Member, installation: run.Installation, profile: run.Profile, authority: run.Authority,
			generation: run.Generation, epoch: run.Epoch}
		if run.Generation < 1 || run.Epoch < 1 || seen[key] || e.Epoch == 1 && (run.Authority != e.Authority || run.Epoch != 1) {
			return refuse(causeInvalid, "Run %s in the work record has invalid fields or is duplicated.", run.Run)
		}
		seen[key] = true
	}
	return nil
}
