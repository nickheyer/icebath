package room

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// What the logs of rooms keep at most
const (
	// Most bytes of what one event holds
	MaxEventBytes = 256 << 10
	// Most events the log of one room keeps
	MaxEvents = 50_000
	// Most bytes the events of one room take
	maxRoomBytes = 256 << 20
	// Most bytes the events of every room of this computer take together, four rooms' worth as with the files of rooms. Past it the
	// disbanded rooms go, the one disbanded first first, and once none is left nothing more is written
	maxStoreBytes = 4 * maxRoomBytes
	// Events and bytes kept past those limits for what must still be written in a room that is full: a stop, and what the host says of
	// a reply. The event that disbands a room is written whatever the limits
	reserveEvents = 64
	reserveBytes  = 1 << 20
	// Most bytes of the events one read of a log gives
	pageBytes = 2 << 20
	// Most bytes of the author of an event as the file keeps it
	maxActorBytes = 4 << 10
	// Most times the person lets one discussion that paused go on
	MaxContinues = 5
)

// Kinds of event a log holds, each with the one type of payload below
const (
	KindMessage      = "message.user"
	KindReply        = "message.member"
	KindStart        = "turn.started"
	KindSettlement   = "turn.settled"
	KindFailure      = "turn.failed"
	KindCancellation = "turn.cancelled"
	KindDeferral     = "turn.deferred"
	KindCreation     = "room.created"
	KindRenaming     = "room.renamed"
	KindDisbanding   = "room.disbanded"
	KindHalt         = "room.stop_requested"
	KindActivity     = "room.activity"
	KindContinuation = "room.continued"
	KindOutage       = "member.unavailable"
	KindClaim        = "authority.claimed"
	KindLoss         = "authority.lost"
)

// Who writes events: the person, a member, the icebath that hosts the room, and the room itself for what is done to it
const (
	ActorUser   = "user"
	ActorMember = "member"
	ActorHost   = "host"
	ActorSystem = "system"
)

// How a discussion stood when the host last looked: every member had its say, or it paused at the most rounds or replies it may take
const (
	ActivitySettled = "settled"
	ActivityBounded = "bounded"
)

// Who writes the events of each kind
var authors = map[string]string{KindMessage: ActorUser, KindReply: ActorMember, KindStart: ActorHost, KindSettlement: ActorHost,
	KindFailure: ActorHost, KindCancellation: ActorHost, KindDeferral: ActorHost, KindHalt: ActorHost, KindActivity: ActorHost,
	KindContinuation: ActorHost, KindOutage: ActorHost, KindCreation: ActorSystem, KindRenaming: ActorSystem, KindDisbanding: ActorSystem,
	KindClaim: ActorSystem, KindLoss: ActorSystem}

// Kinds written from the reserve whoever asks, as they are what stops a room that is full
var control = map[string]bool{KindHalt: true}

// How far past the limits of a log an event is written
type margin int

const (
	// Within the limits
	marginNone margin = iota
	// Into the reserve
	marginReserve
	// Whatever the limits, for the event that ends a log, so a room full to the last of its reserve is still disbanded
	marginLast
)

// Who wrote an event
type Actor struct {
	Kind string `json:"kind"`
	// Id of the member, of the icebath that hosts the room, or local for the person at this computer
	ID string `json:"id"`
	// What a person reads for it, and the profile a member answers as or a message was sent from
	Name    string `json:"name,omitempty"`
	Profile string `json:"profile,omitempty"`
}

// The room itself as the author of what is done to it
func system() Actor {
	return Actor{Kind: ActorSystem, ID: "room-control"}
}

// The room itself as the author of a change of the icebath that hosts it
func handover() Actor {
	return Actor{Kind: ActorSystem, ID: "authority-control"}
}

// What an event of one kind holds. Each kind has one type, and only the types of this package are payloads
type Payload interface {
	// Kind of the events that hold it
	Kind() string
	// Refusal of one that is not well formed
	check() error
	// Thread, discussion and task the event is of, each empty for an event of none
	of() (thread, discussion, task string)
}

// Where a reply stands in the discussion it is part of
type Coordinates struct {
	// Id of the event of the message of the person the discussion answers, and the thread that message is on
	Discussion string `json:"discussion"`
	Thread     string `json:"thread"`
	// Member whose reply it is, its place among the members that answer in its round and the round, both from 0
	Member string `json:"member"`
	Index  int    `json:"index"`
	Round  int    `json:"round"`
	// Task that runs the reply, and the id of the reply in its thread
	Task string `json:"task"`
	Turn string `json:"turn"`
}

// Refusal of coordinates that name no reply: every id well formed, the place and the round counted from 0
func (c Coordinates) check() error {
	for _, field := range [][2]string{{c.Discussion, "id of a discussion"}, {c.Thread, "thread of a reply"}, {c.Member, "id of a member"},
		{c.Task, "id of a task"}, {c.Turn, "id of a turn"}} {
		if err := exact(field[0], field[1]); err != nil {
			return err
		}
	}
	if c.Index < 0 || c.Index >= MaxMembers || c.Round < 0 {
		return refuse(causeInvalid, "A reply has a place in its round and a round, both counted from 0.")
	}
	return nil
}

// Thread, discussion and task of the reply
func (c Coordinates) of() (string, string, string) {
	return c.Thread, c.Discussion, c.Task
}

// Member whose reply the event is of
func (c Coordinates) seat() string {
	return c.Member
}

// A message of the person: message.user
type Message struct {
	Thread string `json:"thread"`
	Text   string `json:"text"`
	Files  []File `json:"files,omitempty"`
}

func (Message) Kind() string { return KindMessage }

func (m Message) check() error {
	if err := exact(m.Thread, "thread of a message"); err != nil {
		return err
	}
	if !utf8.ValidString(m.Text) {
		return refuse(causeInvalid, "A message is text.")
	}
	return checkFiles(m.Files)
}

func (m Message) of() (string, string, string) { return m.Thread, "", "" }

// A reply a member posted: message.member
type Reply struct {
	Coordinates
	Text  string `json:"text"`
	Files []File `json:"files,omitempty"`
	// Members its files are for, every member when none is named
	To []string `json:"to,omitempty"`
}

func (Reply) Kind() string { return KindReply }

func (r Reply) check() error {
	if err := r.Coordinates.check(); err != nil {
		return err
	}
	if !utf8.ValidString(r.Text) {
		return refuse(causeInvalid, "A reply is text.")
	}
	seen := map[string]bool{}
	for _, member := range r.To {
		if err := exact(member, "id of a member"); err != nil {
			return err
		}
		if seen[member] {
			return refuse(causeInvalid, "The member %s is named twice among those the files of a reply are for.", member)
		}
		seen[member] = true
	}
	return checkFiles(r.Files)
}

// The host started a member on a reply: turn.started
type Start struct {
	Coordinates
	// Which try at the reply this is, from 1
	Generation int64 `json:"generation"`
}

func (Start) Kind() string { return KindStart }

func (s Start) check() error {
	if s.Generation < 1 {
		return refuse(causeInvalid, "A try at a reply is counted from 1.")
	}
	return s.Coordinates.check()
}

// A member ended its reply: turn.settled
type Settlement struct {
	Coordinates
	// Seq of the newest event the member had read
	Seen int64 `json:"seen"`
	// Id of the event of the reply it posted, empty when it passed
	Reply  string `json:"reply,omitempty"`
	Passed bool   `json:"passed"`
}

func (Settlement) Kind() string { return KindSettlement }

func (s Settlement) check() error {
	switch {
	case s.Seen < 1:
		return refuse(causeInvalid, "A reply that ended says the newest event its member read.")
	case s.Passed && s.Reply != "":
		return refuse(causeInvalid, "A member that passed posted no reply.")
	case !s.Passed:
		if err := exact(s.Reply, "id of the event of a reply"); err != nil {
			return err
		}
	}
	return s.Coordinates.check()
}

// A reply failed: turn.failed
type Failure struct {
	Coordinates
	Seen  int64  `json:"seen"`
	Error string `json:"error"`
	// What kind of failure it was, a word of the vocabulary every failure of the agent is told by
	Reason string `json:"reason,omitempty"`
}

func (Failure) Kind() string { return KindFailure }

func (f Failure) check() error {
	if f.Seen < 1 || strings.TrimSpace(f.Error) == "" {
		return refuse(causeInvalid, "A reply that failed says the newest event its member read and why it failed.")
	}
	if f.Reason != "" {
		if err := exact(f.Reason, "word for a kind of failure"); err != nil {
			return err
		}
	}
	return f.Coordinates.check()
}

// A reply was stopped before it ended: turn.cancelled
type Cancellation struct {
	Coordinates
	Seen   int64  `json:"seen"`
	Reason string `json:"reason"`
}

func (Cancellation) Kind() string { return KindCancellation }

func (c Cancellation) check() error {
	if c.Seen < 1 || strings.TrimSpace(c.Reason) == "" {
		return refuse(causeInvalid, "A reply that was stopped says the newest event its member read and why it was stopped.")
	}
	return c.Coordinates.check()
}

// A reply waits for the person to have it tried again or let go: turn.deferred
type Deferral struct {
	Coordinates
	Seen int64 `json:"seen"`
	// Try at the reply that is put off, from 1
	Generation int64  `json:"generation"`
	Reason     string `json:"reason"`
}

func (Deferral) Kind() string { return KindDeferral }

func (d Deferral) check() error {
	if d.Seen < 1 || d.Generation < 1 || strings.TrimSpace(d.Reason) == "" {
		return refuse(causeInvalid, "A reply that is put off says the newest event its member read, which try it was and why it waits.")
	}
	return d.Coordinates.check()
}

// The room was made: room.created
type Creation struct {
	Name string `json:"name"`
	// Ids of the members it seats
	Members []string `json:"members"`
}

func (Creation) Kind() string { return KindCreation }

func (c Creation) check() error {
	if _, err := named(c.Name); err != nil {
		return err
	}
	for _, member := range c.Members {
		if err := exact(member, "id of a member"); err != nil {
			return err
		}
	}
	return nil
}

func (Creation) of() (string, string, string) { return "", "", "" }

// The room was given another name: room.renamed
type Renaming struct {
	Name string `json:"name"`
}

func (Renaming) Kind() string { return KindRenaming }

func (r Renaming) check() error {
	name, err := named(r.Name)
	if err == nil && name != r.Name {
		return refuse(causeInvalid, "The name of a room has no spaces around it.")
	}
	return err
}

func (Renaming) of() (string, string, string) { return "", "", "" }

// The room was disbanded: room.disbanded
type Disbanding struct{}

func (Disbanding) Kind() string { return KindDisbanding }

func (Disbanding) check() error { return nil }

func (Disbanding) of() (string, string, string) { return "", "", "" }

// The work of the room was stopped, which ends every discussion started before it: room.stop_requested
type Halt struct {
	// Id the stop was asked under
	Cancel string `json:"cancel"`
}

func (Halt) Kind() string { return KindHalt }

func (h Halt) check() error { return exact(h.Cancel, "id of a stop") }

func (Halt) of() (string, string, string) { return "", "", "" }

// A discussion came to rest: room.activity
type Activity struct {
	Discussion string `json:"discussion"`
	Thread     string `json:"thread"`
	// ActivitySettled or ActivityBounded, and the word for why
	Status string `json:"status"`
	Reason string `json:"reason"`
}

func (Activity) Kind() string { return KindActivity }

func (a Activity) check() error {
	if a.Status != ActivitySettled && a.Status != ActivityBounded {
		return refuse(causeInvalid, "A discussion comes to rest settled or bounded.")
	}
	for _, field := range [][2]string{{a.Discussion, "id of a discussion"}, {a.Thread, "thread of a discussion"},
		{a.Reason, "reason a discussion came to rest"}} {
		if err := exact(field[0], field[1]); err != nil {
			return err
		}
	}
	return nil
}

func (a Activity) of() (string, string, string) { return a.Thread, a.Discussion, "" }

// The person let a discussion that paused go on: room.continued
type Continuation struct {
	Discussion string `json:"discussion"`
	Thread     string `json:"thread"`
	// Which time this is for the discussion, from 1 to MaxContinues
	Grant int `json:"grant"`
}

func (Continuation) Kind() string { return KindContinuation }

func (c Continuation) check() error {
	if c.Grant < 1 || c.Grant > MaxContinues {
		return refuse(causeInvalid, "A discussion goes on %d times at most after it paused.", MaxContinues)
	}
	if err := exact(c.Discussion, "id of a discussion"); err != nil {
		return err
	}
	return exact(c.Thread, "thread of a discussion")
}

func (c Continuation) of() (string, string, string) { return c.Thread, c.Discussion, "" }

// The members could not be given their replies: member.unavailable
type Outage struct {
	Error string `json:"error"`
	// Word for what went wrong
	Reason string `json:"reason,omitempty"`
}

func (Outage) Kind() string { return KindOutage }

func (o Outage) check() error {
	if strings.TrimSpace(o.Error) == "" {
		return refuse(causeInvalid, "Members that can't be reached come with what went wrong.")
	}
	if o.Reason == "" {
		return nil
	}
	return exact(o.Reason, "reason members can't be reached")
}

func (Outage) of() (string, string, string) { return "", "", "" }

// This icebath took the room over from the one that hosted it: authority.claimed
type Claim struct {
	// Icebath that hosted the room, and this one, at the epoch it hosts it from
	Previous  string `json:"previous"`
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	// It was a copy kept here of the room hosted there
	Promoted bool `json:"promoted"`
	// Why, in the words of the person who took it over
	Reason string `json:"reason,omitempty"`
}

func (Claim) Kind() string { return KindClaim }

func (c Claim) check() error {
	if err := exact(c.Previous, "icebath a room was hosted by"); err != nil {
		return err
	}
	if err := exact(c.Authority, "icebath that hosts a room"); err != nil {
		return err
	}
	if c.Epoch < 2 {
		return refuse(causeInvalid, "A room taken over is hosted at an epoch after the first.")
	}
	if utf8.RuneCountInString(c.Reason) > MaxName {
		return refuse(causeInvalid, "Why a room was taken over is said in %d characters at most.", MaxName)
	}
	return nil
}

func (Claim) of() (string, string, string) { return "", "", "" }

// Another icebath took the room over from this one: authority.lost
type Loss struct {
	// This icebath, and the one that hosts the room now at the epoch it does
	Previous  string `json:"previous"`
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
}

func (Loss) Kind() string { return KindLoss }

func (l Loss) check() error {
	if err := exact(l.Previous, "icebath a room was hosted by"); err != nil {
		return err
	}
	if err := exact(l.Authority, "icebath that hosts a room"); err != nil {
		return err
	}
	if l.Epoch < 2 {
		return refuse(causeInvalid, "A room taken over is hosted at an epoch after the first.")
	}
	return nil
}

func (Loss) of() (string, string, string) { return "", "", "" }

// What the text the file keeps of an event of the kind holds
func decode(kind, raw string) (Payload, error) {
	switch kind {
	case KindMessage:
		return parsed[Message](raw)
	case KindReply:
		return parsed[Reply](raw)
	case KindStart:
		return parsed[Start](raw)
	case KindSettlement:
		return parsed[Settlement](raw)
	case KindFailure:
		return parsed[Failure](raw)
	case KindCancellation:
		return parsed[Cancellation](raw)
	case KindDeferral:
		return parsed[Deferral](raw)
	case KindCreation:
		return parsed[Creation](raw)
	case KindRenaming:
		return parsed[Renaming](raw)
	case KindDisbanding:
		return parsed[Disbanding](raw)
	case KindHalt:
		return parsed[Halt](raw)
	case KindActivity:
		return parsed[Activity](raw)
	case KindContinuation:
		return parsed[Continuation](raw)
	case KindOutage:
		return parsed[Outage](raw)
	case KindClaim:
		return parsed[Claim](raw)
	case KindLoss:
		return parsed[Loss](raw)
	}
	return nil, refuse(causeInvalid, "The log holds an event of the kind %s, which this icebath does not know.", kind)
}

// What the text holds as the payload type of its kind
func parsed[T Payload](raw string) (Payload, error) {
	var payload T
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// One event of the log of a room
type Event struct {
	Room string
	// Its place in the log, from 1 with no gaps
	Seq int64
	ID  string
	// Who wrote it, and the epoch the room was hosted at then
	Actor   Actor
	Epoch   int64
	Payload Payload
	At      time.Time
}

// What kind of event it is
func (e Event) Kind() string {
	return e.Payload.Kind()
}

// An event to write
type Draft struct {
	// Room it goes to, as the icebath that writes it hosts it
	Binding
	// Id of the event: writing the same event again under it gives the one written first
	ID string
	// Who wrote a message of the person or a reply. A message of the person is local's when it names none, and a reply is its member's;
	// every other kind is written by the host or the room itself and names none
	Actor   Actor
	Payload Payload
	// When Fenced, the event is written only while the newest event of the log is the one of the seq After, 0 for an empty log
	After  int64
	Fenced bool
	// Written from the reserve when the host writes it, so what it says of a reply still lands in a room that is full
	Reserve bool
}

// One read of a log
type Page struct {
	Events []Event
	// Seq of the last event given, the one asked after when none is, and of the newest event of the log
	Cursor, Latest int64
	// The log holds more after the cursor
	More bool
	// Icebath that hosts the room, and the epoch it does at
	Authority string
	Epoch     int64
}

const eventColumns = "room_id, seq, id, kind, actor, epoch, payload, created_at"

// Events of a room after a seq, oldest first: at most as many as asked, and no more than the bytes given together. It takes the room,
// the seq, the most events and the most bytes
const pageQuery = `WITH page AS (SELECT ` + eventColumns + `, SUM(LENGTH(CAST(id AS BLOB)) + LENGTH(CAST(kind AS BLOB)) + ` +
	`LENGTH(CAST(actor AS BLOB)) + LENGTH(CAST(payload AS BLOB))) OVER (ORDER BY seq) AS bytes FROM events WHERE room_id = ? AND seq > ? ` +
	`ORDER BY seq LIMIT ?) SELECT ` + eventColumns + ` FROM page WHERE bytes <= ? ORDER BY seq`

// The event a row holds, with the text the file keeps of what it holds
func scanEvent(row scanner) (Event, string, error) {
	var event Event
	var kind, actor, payload string
	var at int64
	if err := row.Scan(&event.Room, &event.Seq, &event.ID, &kind, &actor, &event.Epoch, &payload, &at); err != nil {
		return Event{}, "", err
	}
	if err := json.Unmarshal([]byte(actor), &event.Actor); err != nil {
		return Event{}, "", err
	}
	held, err := decode(kind, payload)
	if err != nil {
		return Event{}, "", err
	}
	event.Payload, event.At = held, time.UnixMilli(at)
	return event, payload, nil
}

// Events a query gives, in its order
func events(ctx context.Context, q sqlitex.Querier, query string, args ...any) ([]Event, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		event, _, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	return out, rows.Err()
}

// Event of the id in the room's log, false for none
func eventOf(ctx context.Context, q sqlitex.Querier, room, id string) (Event, bool, error) {
	event, _, err := scanEvent(q.QueryRowContext(ctx, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND id = ?`, room, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Event{}, false, nil
	}
	return event, err == nil, err
}

// Who writes an event of the kind into a room hosted by the authority, given who the draft names
func author(kind string, given Actor, authority string, payload Payload) (Actor, error) {
	actor := given
	switch authors[kind] {
	case ActorUser:
		if actor.Kind == "" {
			actor.Kind = ActorUser
		}
		if actor.ID == "" {
			actor.ID = "local"
		}
	case ActorMember:
		reply, _ := payload.(Reply)
		if actor.Kind == "" {
			actor.Kind = ActorMember
		}
		if actor.ID == "" {
			actor.ID = reply.Member
		}
		if actor.ID != reply.Member {
			return Actor{}, refuse(causeInvalid, "A reply is written by the member it is the reply of.")
		}
	case ActorHost:
		if given != (Actor{}) && given != (Actor{Kind: ActorHost, ID: authority}) {
			return Actor{}, refuse(causeInvalid, "An event of the kind %s is written by the icebath that hosts the room.", kind)
		}
		return Actor{Kind: ActorHost, ID: authority}, nil
	case ActorSystem:
		return Actor{}, refuse(causeInvalid, "An event of the kind %s is written as its room is made, renamed or disbanded, and no other way.",
			kind)
	default:
		return Actor{}, refuse(causeInvalid, "A room keeps no events of the kind %s.", kind)
	}
	if actor.Kind != authors[kind] {
		return Actor{}, refuse(causeInvalid, "An event of the kind %s is not written by a %s.", kind, actor.Kind)
	}
	if err := exact(actor.ID, "id of the author of an event"); err != nil {
		return Actor{}, err
	}
	if actor.Name = strings.TrimSpace(actor.Name); utf8.RuneCountInString(actor.Name) > MaxName {
		return Actor{}, refuse(causeInvalid, "The name of the author of an event has %d characters at most.", MaxName)
	}
	if actor.Profile != "" {
		if err := exact(actor.Profile, "profile of the author of an event"); err != nil {
			return Actor{}, err
		}
	}
	return actor, nil
}

// Refusal of an event the room or the store has no room for: ErrFull once the room keeps the most events or bytes it may, or every room
// together does and no disbanded room is left to make room. What is written from the reserve goes past those limits by the reserve, and
// the event that ends a log is never refused
func (t *tx) fits(ctx context.Context, found Room, size int64, past margin) error {
	if past == marginLast {
		return nil
	}
	var spare, spareBytes int64
	if past == marginReserve {
		spare, spareBytes = reserveEvents, reserveBytes
	}
	if found.Latest >= MaxEvents+spare {
		return refuse(causeFull, "This room keeps no more events. Start a new room to go on.")
	}
	if found.Bytes+size > maxRoomBytes+spareBytes {
		return refuse(causeFull, "The log of this room is as large as it gets. Start a new room to go on.")
	}
	limit := maxStoreBytes + spareBytes
	kept, err := t.bytes(ctx)
	if err != nil {
		return err
	}
	if kept+size > limit {
		if _, err := t.prune(ctx, false, max(0, limit-size)); err != nil {
			return err
		}
		if kept, err = t.bytes(ctx); err != nil {
			return err
		}
	}
	if kept+size > limit {
		return ErrFull
	}
	return nil
}

// Writes the event at the next place of the room's log as the room was read and moves the room on, in the write at hand; ErrFull when
// there is no room for it, ErrChanged when the log moved since the room was read
func (t *tx) put(ctx context.Context, found Room, id string, actor Actor, payload Payload, past margin) (Event, error) {
	who, err := json.Marshal(actor)
	if err != nil {
		return Event{}, err
	}
	what, err := json.Marshal(payload)
	if err != nil {
		return Event{}, err
	}
	switch {
	case len(who) > maxActorBytes:
		return Event{}, refuse(causeInvalid, "The author of an event takes %d bytes at most.", maxActorBytes)
	case len(what) > MaxEventBytes:
		return Event{}, refuse(causeInvalid, "One event of a room takes %d bytes at most.", MaxEventBytes)
	}
	kind := payload.Kind()
	size := int64(len(id) + len(kind) + len(who) + len(what))
	if err := t.fits(ctx, found, size, past); err != nil {
		return Event{}, err
	}
	seq := found.Latest + 1
	thread, discussion, task := payload.of()
	if _, err := t.ExecContext(ctx, `INSERT INTO events (room_id, seq, id, kind, actor, epoch, payload, thread, discussion, task, `+
		`created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, found.ID, seq, id, kind, string(who), found.Epoch, string(what), thread,
		discussion, task, t.stamp()); err != nil {
		return Event{}, err
	}
	moved, err := one(t.ExecContext(ctx, `UPDATE rooms SET next_seq = ?, event_bytes = event_bytes + ?, updated_at = ? WHERE id = ? AND `+
		`next_seq = ?`, seq+1, size, t.stamp(), found.ID, seq))
	if err != nil {
		return Event{}, err
	}
	if !moved {
		return Event{}, ErrChanged
	}
	return Event{Room: found.ID, Seq: seq, ID: id, Actor: actor, Epoch: found.Epoch, Payload: payload, At: time.UnixMilli(t.stamp())}, nil
}

// Refusal of members named that the room does not seat
func (r Room) seats(members ...string) error {
	for _, id := range members {
		if _, ok := r.Member(id); !ok {
			return refuse(causeInvalid, "The room %s seats no member %s.", r.ID, id)
		}
	}
	return nil
}

// Writes the event at the end of the room's log; the event written before when one of its id says the same, and true. An event says the
// same when its kind, who wrote it, the epoch and what it holds are the same, whatever its author is called by then. The files of a
// message or a reply are kept for good with it. ErrEventTaken for an id that holds another event, ErrNoRoom for a room that is gone or
// disbanded, ErrAuthority when another icebath hosts it, ErrChanged when the draft is fenced and the log moved on, ErrFiles when its
// files are not committed to it, ErrFull when there is no room for it
func (s *Store) Append(ctx context.Context, draft Draft) (Event, bool, error) {
	room, err := ident(draft.Room, "id of a room")
	if err != nil {
		return Event{}, false, err
	}
	id, err := ident(draft.ID, "id of an event")
	if err != nil {
		return Event{}, false, err
	}
	if draft.Payload == nil {
		return Event{}, false, refuse(causeInvalid, "An event holds something.")
	}
	if err := draft.Payload.check(); err != nil {
		return Event{}, false, err
	}
	if draft.Epoch < 1 || draft.Fenced && draft.After < 0 {
		return Event{}, false, refuse(causeInvalid, "An event names the epoch its room is hosted at, from 1, and the log it follows.")
	}
	if err := exact(draft.Authority, "id of the icebath that hosts a room"); err != nil {
		return Event{}, false, err
	}
	kind := draft.Payload.Kind()
	actor, err := author(kind, draft.Actor, draft.Authority, draft.Payload)
	if err != nil {
		return Event{}, false, err
	}
	what, err := json.Marshal(draft.Payload)
	if err != nil {
		return Event{}, false, err
	}
	var written Event
	var replayed bool
	err = s.write(ctx, func(t *tx) error {
		written, replayed = Event{}, false
		existing, held, err := scanEvent(t.QueryRowContext(ctx, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND id = ?`, room, id))
		switch {
		case err == nil:
			if existing.Kind() != kind || existing.Actor.Kind != actor.Kind || existing.Actor.ID != actor.ID || held != string(what) ||
				existing.Epoch != draft.Epoch {
				return ErrEventTaken
			}
			written, replayed = existing, true
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		found, err := wanted(ctx, t, room, false)
		if err != nil {
			return err
		}
		if found.Authority != draft.Authority || found.Epoch != draft.Epoch {
			return ErrAuthority
		}
		if draft.Fenced && found.Latest != draft.After {
			return ErrChanged
		}
		if of, ok := draft.Payload.(interface{ seat() string }); ok {
			if err := found.seats(of.seat()); err != nil {
				return err
			}
		}
		switch said := draft.Payload.(type) {
		case Message:
			err = t.retain(ctx, room, id, said.Files)
		case Reply:
			if err = found.seats(said.To...); err == nil {
				err = t.retain(ctx, room, id, said.Files)
			}
		}
		if err != nil {
			return err
		}
		past := marginNone
		if control[kind] || draft.Reserve && actor.Kind == ActorHost {
			past = marginReserve
		}
		written, err = t.put(ctx, found, id, actor, draft.Payload, past)
		return err
	})
	if err != nil {
		return Event{}, false, err
	}
	return written, replayed, nil
}

// The event of the id in the room's log, of a disbanded room whose log is kept too when asked; false when the log holds none
func (s *Store) Event(ctx context.Context, room, id string, disbanded bool) (Event, bool, error) {
	var event Event
	var ok bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		if _, err := wanted(ctx, q, room, disbanded); err != nil {
			return err
		}
		var err error
		event, ok, err = eventOf(ctx, q, room, id)
		return err
	})
	if err != nil {
		return Event{}, false, err
	}
	return event, ok, nil
}

// Events of the room's log after the seq given, oldest first: at most limit of them and no more than one read takes in bytes, of a
// disbanded room whose log is kept too when asked
func (s *Store) Events(ctx context.Context, room string, after int64, limit int, disbanded bool) (Page, error) {
	room, err := ident(room, "id of a room")
	if err != nil {
		return Page{}, err
	}
	if limit < 1 || limit > PageLimit {
		return Page{}, refuse(causeInvalid, "A read of a log gives between 1 and %d events at once.", PageLimit)
	}
	if after < 0 {
		return Page{}, refuse(causeInvalid, "A log is read from its start or after one of its events.")
	}
	var page Page
	err = s.read(ctx, func(q sqlitex.Querier) error {
		found, err := wanted(ctx, q, room, disbanded)
		if err != nil {
			return err
		}
		if after > found.Latest {
			return refuse(causeInvalid, "The log of the room ends at event %d, before the one asked after.", found.Latest)
		}
		page = Page{Cursor: after, Latest: found.Latest, Authority: found.Authority, Epoch: found.Epoch}
		page.Events, err = events(ctx, q, pageQuery, room, after, limit, pageBytes)
		if err != nil {
			return err
		}
		if n := len(page.Events); n > 0 {
			page.Cursor = page.Events[n-1].Seq
		}
		page.More = page.Cursor < page.Latest
		return nil
	})
	if err != nil {
		return Page{}, err
	}
	return page, nil
}

// Writes that the work of the room is stopped under the id given, which ends every discussion started before it; the event written
// before when the stop was asked under that id already, and true
func (s *Store) Stop(ctx context.Context, binding Binding, cancel string) (Event, bool, error) {
	cancel, err := ident(cancel, "id of a stop")
	if err != nil {
		return Event{}, false, err
	}
	return s.Append(ctx, Draft{Binding: binding, ID: stopEventID(cancel), Payload: Halt{Cancel: cancel}})
}
