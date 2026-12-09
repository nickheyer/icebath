package room

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// What a record of the work of a room keeps at most: past it the record says the work could not be told whole, and lists none
const (
	evidenceTasks = 128
	evidenceRuns  = 256
	evidenceBytes = 128 << 10
	// maxSpans caps the changes of hands a log may tell. A log that tells this many or more is refused as past its bound
	maxSpans = 1024
)

// evidenceLimits lists the gaps that every room work record states
var evidenceLimits = []string{"Approvals waiting on the user are not in it.", "The steps a reply took while it ran are not in it.",
	"A reply's actions outside the room are not in it.", "A reply missing from it may still have run.", "A reply can't be resumed from it."}

// successorLimit is the gap a record states from the second host of its room on: what the hosts before did is theirs to tell
const successorLimit = "The work of the hosts before is not in it."

// limitsOf returns the gaps a record of a room hosted at the epoch states
func limitsOf(epoch int64) []string {
	if epoch > 1 {
		return append(slices.Clone(evidenceLimits), successorLimit)
	}
	return evidenceLimits
}

// Why a record of the work of a room lists nothing
const (
	// There was more work than a record holds
	PartialBounds = "too_much_work"
	// The rooms file has no table of the replies, so there was no work to read
	PartialMissing = "tasks_missing"
	// A reply kept in the rooms file does not read back as it was written, or the work read does not fit the room it was read for
	PartialUnsupported = "unreadable_work"
)

// What a row of the work tables is beyond current: a record of an earlier host or epoch, one sent toward a copy the room left before
// the copy took it, and one whose bytes did not read back, which stays as it is and that nothing takes the place of
const (
	workCurrent = "current"
	workInvalid = "invalid"
)

var (
	// errDamaged refuses a current work row whose record did not read back as the record of its row. The row was marked invalid where
	// it stands, its bytes kept, so the mark commits with the write the read was made in
	errDamaged = errors.New("The room's work record kept on this computer is damaged, so it was set aside and nothing takes its " +
		"place for its host and epoch.")
	// errSetAside refuses a work row that was marked invalid before
	errSetAside = errors.New("The room's work record for this host and epoch was set aside as damaged, so none is kept or sent for them.")
)

// A SHA-256 digest as a record carries it, lower case hex
var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// A record of what the icebath that hosts a room was doing in it under one epoch, kept as it changes, so whoever takes the room over
// knows: the replies not over or whose outcome is not in the log, the runs of members of other icebaths it started, and the stop asked
// last
type Evidence struct {
	Room      string `json:"room"`
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	// Digest of the roster as it was
	Roster string `json:"roster"`
	// Seq of the newest event of the log the record follows, and the digest of that event, of an empty list for a log with no event
	Through int64  `json:"through"`
	Anchor  string `json:"anchor"`
	// Digest of the hosts of the room from its start, which History gives
	Lineage string `json:"lineage"`
	// Why the record lists nothing, empty for one that tells the work whole
	Partial string         `json:"partial,omitempty"`
	Tasks   []EvidenceTask `json:"tasks"`
	Runs    []EvidenceRun  `json:"runs"`
	Stop    EvidenceStop   `json:"stop"`
	Limits  []string       `json:"limits"`
	// How often the record changed under its epoch, from 1, and the digest of what it says
	Revision int64     `json:"revision"`
	Digest   string    `json:"digest"`
	Captured time.Time `json:"captured"`
}

// A reply a record of work names
type EvidenceTask struct {
	Task   string `json:"task"`
	Thread string `json:"thread"`
	Turn   string `json:"turn"`
	Source int64  `json:"source"`
	// Digest of the work of the reply, and who answers it: the member, and its profile or the profile and the icebath of a member elsewhere
	Digest  string `json:"digest"`
	Member  string `json:"member"`
	Answers string `json:"answers"`
	// How it stood
	Status     string `json:"status"`
	Generation int64  `json:"generation"`
	Cancels    int64  `json:"cancels"`
	Settlement string `json:"settlement,omitempty"`
	Cancel     string `json:"cancel,omitempty"`
}

// A run of a reply of a member of another icebath a record of work names
type EvidenceRun struct {
	Task         string `json:"task"`
	Generation   int64  `json:"generation"`
	Member       string `json:"member"`
	Installation string `json:"installation"`
	Profile      string `json:"profile"`
	Run          string `json:"run"`
	// The host of the room and its epoch when the reply was sent, and the session at the member icebath the run answers in, empty while
	// this icebath was not told it
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	Session   string `json:"session,omitempty"`
}

// The stop of a room a record of work names last: its seq in the log and its id, none for a room never stopped
type EvidenceStop struct {
	Seq    int64  `json:"seq"`
	Cancel string `json:"cancel,omitempty"`
}

// The digest of what the record says, its revision, digest and time aside
func (e Evidence) digest() (string, error) {
	e.Revision, e.Digest, e.Captured = 0, "", time.Time{}
	return digestOf(e)
}

// empty makes the record list none of the work, for the reason given, with the digest of what it says then
func (e *Evidence) empty(reason string) error {
	e.Tasks, e.Runs, e.Partial = []EvidenceTask{}, []EvidenceRun{}, reason
	digest, err := e.digest()
	e.Digest = digest
	return err
}

// Sha256 hex of the JSON of a value
func digestOf(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return hexSum(string(encoded)), nil
}

// Sha256 hex of the text
func hexSum(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// One span of the hosts of a room: the icebath that hosted it, at which epoch, from which seq of its log on
type Span struct {
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	From      int64  `json:"from"`
}

// The hosts of the room from its start, from the changes of hands its log tells, each span the one before handed on: the first host at
// epoch 1 from before the first event, then one span for each change of hands, written by the room itself, from the host of the span
// before to the next at the epoch after. A room that never changed hands is at epoch 1 and has one span. A log that tells maxSpans
// changes of hands or more, a room past epoch 1 whose log tells none, a change written by another author or that does not follow the
// span before, and a last span that is not the host and epoch the room has now are refused: the log does not explain who hosts the room
func history(ctx context.Context, q sqlitex.Querier, found Room) ([]Span, error) {
	transfers, err := events(ctx, q, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND kind IN (?, ?) ORDER BY seq LIMIT ?`, found.ID,
		KindClaim, KindLoss, maxSpans)
	if err != nil {
		return nil, err
	}
	if len(transfers) >= maxSpans {
		return nil, refuse(causeInvalid, "The log for the room %s tells %d changes of hands or more, past what its hosts are read from.",
			found.ID, maxSpans)
	}
	if len(transfers) == 0 {
		if found.Epoch != 1 {
			return nil, refuse(causeInvalid, "The log for the room %s does not tell how it came to be hosted at epoch %d.", found.ID,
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
				return nil, refuse(causeInvalid, "The log for the room %s does not name the host it started at.", found.ID)
			}
			spans = append(spans, Span{Authority: previous, Epoch: 1, From: 0})
		}
		if event.Actor != handover() {
			return nil, refuse(causeInvalid, "The change of hands at event %d in the log for the room %s was not written by the room itself.",
				event.Seq, found.ID)
		}
		last := spans[len(spans)-1]
		if previous != last.Authority || epoch != last.Epoch+1 || event.Epoch != epoch || event.Seq <= last.From || exact(next,
			"next host") != nil {
			return nil, refuse(causeInvalid, "The change of hands at event %d in the log for the room %s does not follow the host before it.",
				event.Seq, found.ID)
		}
		spans = append(spans, Span{Authority: next, Epoch: epoch, From: event.Seq})
	}
	if last := spans[len(spans)-1]; last.Authority != found.Authority || last.Epoch != found.Epoch {
		return nil, refuse(causeInvalid, "The log for the room %s does not explain its current host.", found.ID)
	}
	return spans, nil
}

// The hosts of the room from its start, of a disbanded room whose log is kept too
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

// prefix refuses a log that does not bear its hosts out up to the seq given: its events from 1 with no gap, each at the epoch of the span
// it falls in, each the host wrote written by the host of that span, and a change of hands where each span after the first starts and
// nowhere else
func prefix(ctx context.Context, q sqlitex.Querier, found Room, spans []Span, through int64) error {
	var count, low, high int64
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MIN(seq), 0), COALESCE(MAX(seq), 0) FROM events WHERE room_id = ? AND `+
		`seq <= ?`, found.ID, through).Scan(&count, &low, &high); err != nil {
		return err
	}
	if count != through || through > 0 && (low != 1 || high != through) {
		return refuse(causeInvalid, "The log for the room %s misses events up to event %d, so its work record can't follow it.", found.ID,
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
		// The first span starts with the room, so no change of hands may fall in it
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
			return refuse(causeInvalid, "The log for the room %s has events from %d to %d that the host %s at epoch %d did not write as "+
				"its span says.", found.ID, from, to, span.Authority, span.Epoch)
		}
	}
	return nil
}

// Takes what the room is doing into its record of work under its epoch, in the write at hand. For every live room the stored roster and
// the hosts the log tells are read back first, and a refusal of either fails the write the capture rides on, as a room that can't say
// who sits in it or who hosted it is not one to change. The record itself is kept for a room this installation hosts, under a savepoint:
// a record that can't be made or kept is logged and rolled back alone, and a kept record found damaged stays marked invalid, so the
// write it rides on never waits on a record. Each capture that meets a record set aside, then or before, says so in the log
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
			Msg("A room's work record was set aside as damaged before, so the room keeps no record for its epoch")
	case errors.Is(err, errDamaged):
		log.Warn().Str("room", found.ID).Int64("epoch", found.Epoch).
			Msg("A room's work record was damaged, so it was set aside and the room keeps no record for its epoch")
	case ctx.Err() != nil || contended(err):
		// The write can't go on, and the caller rolls all of it back
		return err
	default:
		if undone := t.unwind(ctx, "work_capture"); undone != nil {
			return errors.Join(err, undone)
		}
		log.Warn().Str("room", found.ID).Err(err).Msg("A room's work record could not be kept, so the change was kept without it")
		return nil
	}
	_, err = t.ExecContext(ctx, `RELEASE work_capture`)
	return err
}

// unwind rolls the write at hand back to the savepoint, then lets the savepoint go
func (t *tx) unwind(ctx context.Context, savepoint string) error {
	if _, err := t.ExecContext(ctx, `ROLLBACK TO `+savepoint); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `RELEASE `+savepoint)
	return err
}

// record makes the work of a live room this installation hosts into its record, in the write at hand, and keeps it as the next revision
// of the record of its host and epoch unless it says what the kept record says. A room past epoch 1 has its log checked against its
// hosts first. A record over its byte bound lists none of the work, and so does one that does not check or does not fit the room, unless
// it lists none already, which refuses it. A kept record that does not read back is set aside and refuses the capture. It returns the
// record that stands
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

// fits refuses a record that does not check, or that does not fit the room it was made of: each reply's member seated and answering
// as the record says, each run's member seated on another icebath at the icebath and profile of the run, and each run sent by a host
// at an epoch of a span of the room
func (e Evidence) fits(found Room, spans []Span) error {
	if err := e.check(found.ID); err != nil {
		return err
	}
	for _, task := range e.Tasks {
		if member, ok := found.Member(task.Member); !ok || member.Answers() != task.Answers {
			return refuse(causeInvalid, "The reply %s in the room's work record is for a member the room does not seat as it says.", task.Task)
		}
	}
	for _, run := range e.Runs {
		member, ok := found.Member(run.Member)
		if !ok || member.Peer == nil || member.Peer.Installation != run.Installation || member.Peer.Profile != run.Profile {
			return refuse(causeInvalid, "The run %s in the room's work record is not of a member the room seats on another icebath.", run.Run)
		}
		if !slices.ContainsFunc(spans, func(span Span) bool { return span.Authority == run.Authority && span.Epoch == run.Epoch }) {
			return refuse(causeInvalid, "The run %s in the room's work record was sent by no host the room's log tells.", run.Run)
		}
	}
	return nil
}

// The work of the room as it stands now, its digest made, its revision left for the caller to give: the roster, the newest event the
// record follows, the hosts of the spans, the last stop, and the replies not over or whose outcome is not in the log with the runs of
// members of other icebaths they started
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

// anchor returns the digest of the event of the room's log at the seq, of an empty list for seq 0. A seq the log has no event for refuses
func anchor(ctx context.Context, q sqlitex.Querier, room string, seq int64) (string, error) {
	if seq == 0 {
		return digestOf([]any{})
	}
	var id, kind, actor, payload string
	var epoch, at int64
	err := q.QueryRowContext(ctx, `SELECT id, kind, actor, epoch, payload, created_at FROM events WHERE room_id = ? AND seq = ?`, room,
		seq).Scan(&id, &kind, &actor, &epoch, &payload, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", refuse(causeInvalid, "The log for the room %s has no event %d for its work record to follow.", room, seq)
	}
	if err != nil {
		return "", err
	}
	return digestOf([]any{seq, id, kind, actor, epoch, payload, at})
}

// openTask is the condition on the task t that it is not over, or that its outcome is not in the log yet
const openTask = `(t.status NOT IN ('settled', 'failed', 'cancelled') OR NOT EXISTS (SELECT 1 FROM publications p WHERE p.room_id = ` +
	`t.room_id AND p.task_id = t.id AND p.kind IN ('turn.settled', 'turn.failed', 'turn.cancelled')))`

// outstanding puts into the record the replies of the room not over or whose outcome is not in the log, and the runs of members of other
// icebaths whose reply's outcome is not in the log, the file keeping that reply or not. A file with no table of the replies, more of
// either than a record holds, and a reply whose work does not read back as it was written each leave the lists empty, with the reason
func (t *tx) outstanding(ctx context.Context, found Room, evidence *Evidence) error {
	tables, err := texts(ctx, t, `SELECT name FROM sqlite_master WHERE type = 'table' AND name IN ('tasks', 'publications')`)
	if err != nil {
		return err
	}
	if !slices.Contains(tables, "tasks") {
		evidence.Partial = PartialMissing
		return nil
	}
	// Without the table of what the log published every task the file keeps is read, as no outcome is known to be in the log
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

// workEntry is one row of the work tables as it was read: the record it keeps, what it is kept under and its disposition, and for a
// record sent toward a copy the installation that keeps the copy, the route it goes by and how its delivery stands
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

// scanEntry reads one row of the work table, or of the table of records sent with sent, and returns false for no row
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

// readBack returns the record the row keeps, refused with errSetAside for a row marked invalid and with errDamaged unless it reads back
// whole, with no field it does not know and nothing after it, as a record that checks and is the record of the row's room, host, epoch,
// revision and digest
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

// kept returns the record the row keeps, read back in the write at hand. A current row that does not read back is marked invalid where it
// stands, only while every column it was read with is unchanged, so its bytes stay as they were, and errDamaged refuses it. A row that
// was set aside before is refused with errSetAside, and a row of an earlier host that does not read back with errDamaged, unchanged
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

// budget refuses a work row that would take the work tables past their bounds together, 4 MiB counted the way the schema triggers count
// a row and 512 rows, as those triggers do, with a refusal the caller reads. A row written again under its key counts in place of the row
// it replaces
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
		return refuse(causeFull, "The room work records on this computer are full, so the record for the room %s was not kept.", entry.room)
	}
	return nil
}

// Keeps the record of work as the current one of its room, host and epoch, within the bounds of the work tables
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

// The records of the work of the room, the one of its epoch now first, then those of the hosts before as each handed them on. A record
// that was set aside as damaged is left out, and so is one that does not read back, which the next capture sets aside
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
					Msg("A room's work record does not read back, so it was left out")
				continue
			}
			out = append(out, evidence)
		}
		return rows.Err()
	})
	return out, err
}

// The record of the work of the room under the epoch it is hosted at now, as this installation keeps it. false when it keeps none, and
// errDamaged for one that does not read back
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

// Refusal of a record of work that is not what a record says, for a record handed on by another icebath and for one read back from the
// file: of its room, with a host, an epoch and a revision, its digests SHA-256 hex, stating the gaps of a record of its epoch, telling the
// work whole or giving a known reason for listing none of it, within its entry and byte bounds, its stop within the log it follows, each
// reply and run well formed and named once, a run of a room never handed on sent by its one host at epoch 1, and of the digest it carries
func (e Evidence) check(room string) error {
	if e.Room != room || e.Epoch < 1 || e.Revision < 1 || e.Through < 0 {
		return refuse(causeInvalid, "The room's work record is for another room or has no epoch.")
	}
	if err := exact(e.Authority, "host icebath"); err != nil {
		return err
	}
	for _, sum := range []string{e.Roster, e.Anchor, e.Lineage, e.Digest} {
		if !sha256Hex.MatchString(sum) {
			return refuse(causeInvalid, "The room's work record carries a digest that is not a SHA-256 digest in lower case hex.")
		}
	}
	switch {
	case !slices.Equal(e.Limits, limitsOf(e.Epoch)):
		return refuse(causeInvalid, "The room's work record does not state the gaps that a record of its epoch states.")
	case len(e.Tasks) > evidenceTasks || len(e.Runs) > evidenceRuns:
		return refuse(causeInvalid, "The room's work record is over its entry limit.")
	case e.Partial != "" && e.Partial != PartialBounds && e.Partial != PartialMissing && e.Partial != PartialUnsupported:
		return refuse(causeInvalid, "The room's work record gives a reason for listing no work that this icebath does not know.")
	case e.Partial != "" && len(e.Tasks)+len(e.Runs) > 0:
		return refuse(causeInvalid, "A room work record that can't tell the work whole lists none of it.")
	case e.Stop.Seq < 0 || e.Stop.Seq > e.Through:
		return refuse(causeInvalid, "The room's work record names a stop past the events it follows.")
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
		return refuse(causeInvalid, "The room's work record does not match its digest.")
	}
	encoded, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(encoded) > evidenceBytes {
		return refuse(causeInvalid, "The room's work record is over %d bytes.", evidenceBytes)
	}
	return nil
}

// checkTasks refuses a reply of the record that is not well formed: its ids, the member it is for and who answers it, a stop and a
// settlement count from 0, a message within the log the record follows, a known status, the digest of its work, and its task named once
func (e Evidence) checkTasks() error {
	seen := map[string]bool{}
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
			!statuses[task.Status] || !sha256Hex.MatchString(task.Digest) || seen[task.Task] {
			return refuse(causeInvalid, "The reply %s in the room's work record does not fit the record.", task.Task)
		}
		seen[task.Task] = true
	}
	return nil
}

// checkRuns refuses a run of the record that is not well formed: its ids, a try and an epoch from 1, the one host of a room never handed
// on at epoch 1, and each run of a try of a member at an icebath and a host named once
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
			return refuse(causeInvalid, "The run %s in the room's work record does not fit the record.", run.Run)
		}
		seen[key] = true
	}
	return nil
}
