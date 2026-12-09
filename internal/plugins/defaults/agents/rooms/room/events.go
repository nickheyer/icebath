package room

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// The room logs stay within these limits
const (
	// MaxEventBytes caps the bytes in one event payload
	MaxEventBytes = 256 << 10
	// MaxEvents caps the events in one room log
	MaxEvents = 50_000
	// maxRoomBytes caps the bytes that the events in one room take
	maxRoomBytes = 256 << 20
	// maxStoreBytes caps the bytes that the events in every room on this computer take together, four rooms' worth like the room
	// files. Past that limit the store purges disbanded rooms in the order they were disbanded, and once no disbanded room remains the
	// store writes no more events
	maxStoreBytes = 4 * maxRoomBytes
	// reserveEvents and reserveBytes let a full room still record a stop and the host's word about a reply past the limits above. The
	// event that disbands a room is written regardless of the limits
	reserveEvents = 64
	reserveBytes  = 1 << 20
	// pageBytes caps the event bytes that one log read returns
	pageBytes = 2 << 20
	// maxActorBytes caps the bytes in the stored event author
	maxActorBytes = 4 << 10
	// MaxContinues caps how often the user lets one paused discussion continue
	MaxContinues = 5
)

// The event kinds in a room log, each with exactly one payload type below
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
	KindSettings     = "room.context_set"
	KindMembers      = "room.members_changed"
	KindRouted       = "room.routed"
	KindAssignment   = "room.assignment"
	KindHalt         = "room.stop_requested"
	KindActivity     = "room.activity"
	KindContinuation = "room.continued"
	KindOutage       = "member.unavailable"
	KindClaim        = "authority.claimed"
	KindLoss         = "authority.lost"
)

// The event authors: the user, a member, the icebath that hosts the room, and the room itself for changes made to it
const (
	ActorUser   = "user"
	ActorMember = "member"
	ActorHost   = "host"
	ActorSystem = "system"
)

// ActivitySettled and ActivityBounded report how a discussion ended up when the host last looked at it: every member had a turn, or it
// paused at the maximum rounds or replies
const (
	ActivitySettled = "settled"
	ActivityBounded = "bounded"
)

// authors maps each event kind to the actor kind that writes it
var authors = map[string]string{KindMessage: ActorUser, KindReply: ActorMember, KindStart: ActorHost, KindSettlement: ActorHost,
	KindFailure: ActorHost, KindCancellation: ActorHost, KindDeferral: ActorHost, KindHalt: ActorHost, KindActivity: ActorHost,
	KindContinuation: ActorHost, KindRouted: ActorHost, KindAssignment: ActorHost, KindOutage: ActorHost, KindCreation: ActorSystem,
	KindRenaming: ActorSystem, KindDisbanding: ActorSystem, KindSettings: ActorSystem, KindMembers: ActorSystem, KindClaim: ActorSystem,
	KindLoss: ActorSystem}

// control lists the kinds written from the reserve for any author, because they stop a full room
var control = map[string]bool{KindHalt: true}

// margin sets how far past the log limits an event may go
type margin int

const (
	// marginNone keeps the event within the limits
	marginNone margin = iota
	// marginReserve lets the event use the reserve
	marginReserve
	// marginLast lets the event that ends a log pass every limit, so a room full to the last reserve byte still disbands
	marginLast
)

// Actor is the author of an event
type Actor struct {
	Kind string `json:"kind"`
	// ID is the member id, the id for the icebath that hosts the room, or local for the user at this computer
	ID string `json:"id"`
	// Name is the label a user reads, and Profile is the profile that a member answers as or that sent a message
	Name    string `json:"name,omitempty"`
	Profile string `json:"profile,omitempty"`
}

// system returns the room itself as the author of changes made to the room
func system() Actor {
	return Actor{Kind: ActorSystem, ID: "room-control"}
}

// handover returns the room itself as the author of a change to the icebath that hosts the room
func handover() Actor {
	return Actor{Kind: ActorSystem, ID: "authority-control"}
}

// Payload is the content of an event. Each kind has one payload type, and only the types in this package are payloads
type Payload interface {
	// Kind returns the event kind for the payload
	Kind() string
	// check refuses a malformed payload
	check() error
	// of returns the thread, the discussion and the task the event belongs to. Each is empty when the event has no such link
	of() (thread, discussion, task string)
}

// Coordinates locates a reply in its discussion
type Coordinates struct {
	// Discussion is the event id for the user message that the discussion answers, and Thread is the thread with that message
	Discussion string `json:"discussion"`
	Thread     string `json:"thread"`
	// Member owns the reply. Index is the member place among the members answering in the round, and Round counts rounds, both from 0
	Member string `json:"member"`
	Index  int    `json:"index"`
	Round  int    `json:"round"`
	// Task runs the reply, and Turn is the reply id in its thread
	Task string `json:"task"`
	Turn string `json:"turn"`
}

// check refuses coordinates that point at no reply: every id well formed, and the place and the round counted from 0
func (c Coordinates) check() error {
	for _, field := range [][2]string{{c.Discussion, "discussion id"}, {c.Thread, "reply thread"}, {c.Member, "member id"},
		{c.Task, "task id"}, {c.Turn, "turn id"}} {
		if err := exact(field[0], field[1]); err != nil {
			return err
		}
	}
	if c.Index < 0 || c.Index >= MaxMembers || c.Round < 0 {
		return refuse(causeInvalid, "A reply has a place in its round and a round, both counted from 0.")
	}
	return nil
}

// of returns the reply thread, discussion and task
func (c Coordinates) of() (string, string, string) {
	return c.Thread, c.Discussion, c.Task
}

// seat returns the member that owns the reply in the event
func (c Coordinates) seat() string {
	return c.Member
}

// Message is a user message: message.user
type Message struct {
	Thread string `json:"thread"`
	Text   string `json:"text"`
	Files  []File `json:"files,omitempty"`
}

func (Message) Kind() string { return KindMessage }

func (m Message) check() error {
	if err := exact(m.Thread, "message thread"); err != nil {
		return err
	}
	if !utf8.ValidString(m.Text) {
		return refuse(causeInvalid, "A message is text.")
	}
	return checkFiles(m.Files)
}

func (m Message) of() (string, string, string) { return m.Thread, "", "" }

// Reply is a reply that a member posted: message.member
type Reply struct {
	Coordinates
	Text  string `json:"text"`
	Files []File `json:"files,omitempty"`
	// To lists the members the files are for. An empty list means every member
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
		if err := exact(member, "member id"); err != nil {
			return err
		}
		if seen[member] {
			return refuse(causeInvalid, "The member %s is listed twice in a reply's file recipients.", member)
		}
		seen[member] = true
	}
	return checkFiles(r.Files)
}

// Start records that the host started a member on a reply: turn.started
type Start struct {
	Coordinates
	// Generation counts the tries at the reply, from 1
	Generation int64 `json:"generation"`
}

func (Start) Kind() string { return KindStart }

func (s Start) check() error {
	if s.Generation < 1 {
		return refuse(causeInvalid, "A try at a reply is counted from 1.")
	}
	return s.Coordinates.check()
}

// Settlement records that a member ended its reply: turn.settled
type Settlement struct {
	Coordinates
	// Seen is the seq for the last event that the member read
	Seen int64 `json:"seen"`
	// Reply is the event id for the posted reply, and stays empty when the member passed
	Reply  string `json:"reply,omitempty"`
	Passed bool   `json:"passed"`
}

func (Settlement) Kind() string { return KindSettlement }

func (s Settlement) check() error {
	switch {
	case s.Seen < 1:
		return refuse(causeInvalid, "A finished reply needs its member's last read event.")
	case s.Passed && s.Reply != "":
		return refuse(causeInvalid, "A member that passed can't also post a reply.")
	case !s.Passed:
		if err := exact(s.Reply, "reply event id"); err != nil {
			return err
		}
	}
	return s.Coordinates.check()
}

// Failure records a failed reply: turn.failed
type Failure struct {
	Coordinates
	Seen  int64  `json:"seen"`
	Error string `json:"error"`
	// Reason is a word from the vocabulary that describes every agent failure
	Reason string `json:"reason,omitempty"`
}

func (Failure) Kind() string { return KindFailure }

func (f Failure) check() error {
	if f.Seen < 1 || strings.TrimSpace(f.Error) == "" {
		return refuse(causeInvalid, "A failed reply needs its member's last read event and a failure reason.")
	}
	if f.Reason != "" {
		if err := exact(f.Reason, "failure kind"); err != nil {
			return err
		}
	}
	return f.Coordinates.check()
}

// Cancellation records a reply stopped before it ended: turn.cancelled
type Cancellation struct {
	Coordinates
	Seen   int64  `json:"seen"`
	Reason string `json:"reason"`
}

func (Cancellation) Kind() string { return KindCancellation }

func (c Cancellation) check() error {
	if c.Seen < 1 || strings.TrimSpace(c.Reason) == "" {
		return refuse(causeInvalid, "A stopped reply needs its member's last read event and a stop reason.")
	}
	return c.Coordinates.check()
}

// Deferral records a reply that waits for the user to retry it or discard it: turn.deferred
type Deferral struct {
	Coordinates
	Seen int64 `json:"seen"`
	// Generation is the deferred try at the reply, from 1
	Generation int64  `json:"generation"`
	Reason     string `json:"reason"`
}

func (Deferral) Kind() string { return KindDeferral }

func (d Deferral) check() error {
	if d.Seen < 1 || d.Generation < 1 || strings.TrimSpace(d.Reason) == "" {
		return refuse(causeInvalid, "A deferred reply needs its member's last read event, its try number and a wait reason.")
	}
	return d.Coordinates.check()
}

// Creation records a new room: room.created
type Creation struct {
	Name string `json:"name"`
	// Members lists the ids for the seated members
	Members []string `json:"members"`
}

func (Creation) Kind() string { return KindCreation }

func (c Creation) check() error {
	if _, err := named(c.Name); err != nil {
		return err
	}
	for _, member := range c.Members {
		if err := exact(member, "member id"); err != nil {
			return err
		}
	}
	return nil
}

func (Creation) of() (string, string, string) { return "", "", "" }

// Renaming records a new room name: room.renamed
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

// Disbanding records that the room was disbanded: room.disbanded
type Disbanding struct{}

func (Disbanding) Kind() string { return KindDisbanding }

func (Disbanding) check() error { return nil }

func (Disbanding) of() (string, string, string) { return "", "", "" }

// Settings records the room settings: room.context_set. Purpose says what the room is for and Notes are shared notes that every member
// reads. Routing picks which members a user message reaches, and Lead is the member that leads the room under lead routing
type Settings struct {
	Purpose string `json:"purpose"`
	Notes   string `json:"notes"`
	Routing string `json:"routing"`
	Lead    string `json:"lead"`
}

func (Settings) Kind() string { return KindSettings }

func (s Settings) check() error {
	normal, err := settle(s.Purpose, s.Notes, s.Routing, s.Lead)
	if err != nil {
		return err
	}
	if normal != s {
		return refuse(causeInvalid, "Room settings are stored with their spaces trimmed and with a lead only under lead routing.")
	}
	return nil
}

func (Settings) of() (string, string, string) { return "", "", "" }

// Membership records a roster edit: room.members_changed. Previous is the roster before the edit and Members is the roster after it.
// Revision is the room revision that the editor saw
type Membership struct {
	Previous []Member `json:"previous"`
	Members  []Member `json:"members"`
	Revision int64    `json:"revision"`
}

func (Membership) Kind() string { return KindMembers }

func (m Membership) check() error {
	if m.Revision < 1 {
		return refuse(causeInvalid, "A roster edit records the room revision it was made against, from 1.")
	}
	for _, roster := range [][]Member{m.Previous, m.Members} {
		kept, _, err := seated(roster)
		if err != nil {
			return err
		}
		if !slices.EqualFunc(kept, roster, sameSeat) {
			return refuse(causeInvalid, "A roster edit lists its members with their ids, handles and names trimmed.")
		}
	}
	return nil
}

func (Membership) of() (string, string, string) { return "", "", "" }

// sameSeat reports whether two seats are equal in every field, including the remote member address
func sameSeat(a, b Member) bool {
	if (a.Peer == nil) != (b.Peer == nil) {
		return false
	}
	if a.Peer != nil && *a.Peer != *b.Peer {
		return false
	}
	return a.ID == b.ID && a.Profile == b.Profile && a.Handle == b.Handle && a.Name == b.Name
}

// Routed records whom the router call gave a user message that names nobody to: room.routed. Members lists the ids of the members it
// picked, and Everyone gives the message to every member, with Fallback set when the call failed or gave no valid pick
type Routed struct {
	Discussion string   `json:"discussion"`
	Thread     string   `json:"thread"`
	Members    []string `json:"members"`
	Everyone   bool     `json:"everyone"`
	Fallback   bool     `json:"fallback"`
}

func (Routed) Kind() string { return KindRouted }

func (r Routed) check() error {
	if err := exact(r.Discussion, "discussion id"); err != nil {
		return err
	}
	if err := exact(r.Thread, "discussion thread"); err != nil {
		return err
	}
	switch {
	case r.Members == nil:
		return refuse(causeInvalid, "A routed message lists the members picked, and the list is empty when every member takes it.")
	case r.Everyone == (len(r.Members) > 0) || r.Fallback && !r.Everyone:
		return refuse(causeInvalid, "A routed message goes to the members picked or to every member, and a failed pick gives it to "+
			"every member.")
	}
	return distinct(r.Members)
}

func (r Routed) of() (string, string, string) { return r.Thread, r.Discussion, "" }

// Assignment records whom the lead of the room gave a user message that names nobody to, in its routing task: room.assignment. Fallback
// is set when the lead named nobody it could pick or the routing task failed, which gives the message to the lead alone
type Assignment struct {
	Discussion string   `json:"discussion"`
	Thread     string   `json:"thread"`
	Task       string   `json:"task"`
	Lead       string   `json:"lead"`
	Members    []string `json:"members"`
	Fallback   bool     `json:"fallback"`
}

func (Assignment) Kind() string { return KindAssignment }

func (a Assignment) check() error {
	for _, field := range [][2]string{{a.Discussion, "discussion id"}, {a.Thread, "discussion thread"}, {a.Task, "task id"},
		{a.Lead, "lead member id"}} {
		if err := exact(field[0], field[1]); err != nil {
			return err
		}
	}
	switch {
	case len(a.Members) == 0:
		return refuse(causeInvalid, "A lead gives a message to one member at least.")
	case a.Fallback && (len(a.Members) != 1 || a.Members[0] != a.Lead):
		return refuse(causeInvalid, "A lead that could not pick takes the message alone.")
	}
	return distinct(a.Members)
}

func (a Assignment) of() (string, string, string) { return a.Thread, a.Discussion, a.Task }

// distinct refuses member ids that are not well formed, an id named twice, and more ids than a room seats
func distinct(members []string) error {
	if len(members) > MaxMembers {
		return refuse(causeInvalid, "A room seats %d members at most.", MaxMembers)
	}
	seen := map[string]bool{}
	for _, member := range members {
		if err := exact(member, "member id"); err != nil {
			return err
		}
		if seen[member] {
			return refuse(causeInvalid, "The member %s is named twice.", member)
		}
		seen[member] = true
	}
	return nil
}

// Halt records that the room work stopped, which ends every discussion started before it: room.stop_requested
type Halt struct {
	// Cancel is the stop id that the request gave
	Cancel string `json:"cancel"`
}

func (Halt) Kind() string { return KindHalt }

func (h Halt) check() error { return exact(h.Cancel, "stop id") }

func (Halt) of() (string, string, string) { return "", "", "" }

// Activity records that a discussion came to rest: room.activity
type Activity struct {
	Discussion string `json:"discussion"`
	Thread     string `json:"thread"`
	// Status is ActivitySettled or ActivityBounded, and Reason is the word for why
	Status string `json:"status"`
	Reason string `json:"reason"`
}

func (Activity) Kind() string { return KindActivity }

func (a Activity) check() error {
	if a.Status != ActivitySettled && a.Status != ActivityBounded {
		return refuse(causeInvalid, "A discussion comes to rest settled or bounded.")
	}
	for _, field := range [][2]string{{a.Discussion, "discussion id"}, {a.Thread, "discussion thread"},
		{a.Reason, "reason a discussion came to rest"}} {
		if err := exact(field[0], field[1]); err != nil {
			return err
		}
	}
	return nil
}

func (a Activity) of() (string, string, string) { return a.Thread, a.Discussion, "" }

// Continuation records that the user let a paused discussion continue: room.continued
type Continuation struct {
	Discussion string `json:"discussion"`
	Thread     string `json:"thread"`
	// Grant counts the continues for the discussion, from 1 to MaxContinues
	Grant int `json:"grant"`
}

func (Continuation) Kind() string { return KindContinuation }

func (c Continuation) check() error {
	if c.Grant < 1 || c.Grant > MaxContinues {
		return refuse(causeInvalid, "A discussion goes on %d times at most after it paused.", MaxContinues)
	}
	if err := exact(c.Discussion, "discussion id"); err != nil {
		return err
	}
	return exact(c.Thread, "discussion thread")
}

func (c Continuation) of() (string, string, string) { return c.Thread, c.Discussion, "" }

// Outage records that the members could not get their replies: member.unavailable
type Outage struct {
	Error string `json:"error"`
	// Reason is the word for the failure
	Reason string `json:"reason,omitempty"`
}

func (Outage) Kind() string { return KindOutage }

func (o Outage) check() error {
	if strings.TrimSpace(o.Error) == "" {
		return refuse(causeInvalid, "Unreachable members need an error.")
	}
	if o.Reason == "" {
		return nil
	}
	return exact(o.Reason, "unreachable reason")
}

func (Outage) of() (string, string, string) { return "", "", "" }

// Claim records that this icebath took the room over from the icebath that hosted it: authority.claimed
type Claim struct {
	// Previous hosted the room before. Authority is this icebath, and Epoch is the first epoch it hosts the room at
	Previous  string `json:"previous"`
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	// Promoted reports whether this icebath continued its local copy of a room hosted elsewhere
	Promoted bool `json:"promoted"`
	// Reason gives the takeover reason, worded by the user who took the room over
	Reason string `json:"reason,omitempty"`
}

func (Claim) Kind() string { return KindClaim }

func (c Claim) check() error {
	if err := exact(c.Previous, "previous host"); err != nil {
		return err
	}
	if err := exact(c.Authority, "host icebath"); err != nil {
		return err
	}
	if c.Epoch < 2 {
		return refuse(causeInvalid, "A room taken over is hosted at an epoch after the first.")
	}
	if utf8.RuneCountInString(c.Reason) > MaxName {
		return refuse(causeInvalid, "A takeover reason has %d characters at most.", MaxName)
	}
	return nil
}

func (Claim) of() (string, string, string) { return "", "", "" }

// Loss records that another icebath took the room over from this icebath: authority.lost
type Loss struct {
	// Previous is this icebath, and Authority is the icebath that hosts the room now, at Epoch
	Previous  string `json:"previous"`
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
}

func (Loss) Kind() string { return KindLoss }

func (l Loss) check() error {
	if err := exact(l.Previous, "previous host"); err != nil {
		return err
	}
	if err := exact(l.Authority, "host icebath"); err != nil {
		return err
	}
	if l.Epoch < 2 {
		return refuse(causeInvalid, "A room taken over is hosted at an epoch after the first.")
	}
	return nil
}

func (Loss) of() (string, string, string) { return "", "", "" }

// decode parses stored payload text into the payload type for the event kind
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
	case KindSettings:
		return parsed[Settings](raw)
	case KindMembers:
		return parsed[Membership](raw)
	case KindRouted:
		return parsed[Routed](raw)
	case KindAssignment:
		return parsed[Assignment](raw)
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
	return nil, refuse(causeInvalid, "The log has an event with the kind %s, which this icebath does not support.", kind)
}

// parsed decodes the text into the payload type for its kind
func parsed[T Payload](raw string) (Payload, error) {
	var payload T
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// Event is one event in a room log
type Event struct {
	Room string
	// Seq places the event in the log, from 1 with no gaps
	Seq int64
	ID  string
	// Actor wrote the event while the room was hosted at Epoch
	Actor   Actor
	Epoch   int64
	Payload Payload
	At      time.Time
}

// Kind returns the event kind
func (e Event) Kind() string {
	return e.Payload.Kind()
}

// Draft is an event to write
type Draft struct {
	// Binding is the target room, with the host and epoch that the writing icebath knows
	Binding
	// ID is the event id. Writing the same event again under the id returns the event written first
	ID string
	// Actor is the author of a user message or a reply. A user message without an author belongs to local, and a reply belongs to its
	// member. The host or the room itself writes every other kind, and the draft leaves the actor empty for them
	Actor   Actor
	Payload Payload
	// Fenced writes the event only while the log ends at the seq After. After is 0 when the log is empty
	After  int64
	Fenced bool
	// Reserve lets a host event use the reserve, so the host's word about a reply still reaches a full room
	Reserve bool
}

// Page is one log read
type Page struct {
	Events []Event
	// Cursor is the seq for the last event returned, or the requested seq when the page is empty, and Latest is the seq for the newest
	// log event
	Cursor, Latest int64
	// More reports whether the log continues after the cursor
	More bool
	// Authority hosts the room at Epoch
	Authority string
	Epoch     int64
}

const eventColumns = "room_id, seq, id, kind, actor, epoch, payload, created_at"

// pageQuery reads room events after a seq, oldest first, up to the requested count and within the byte budget. It takes the room, the
// seq, the event count and the byte budget
const pageQuery = `WITH page AS (SELECT ` + eventColumns + `, SUM(LENGTH(CAST(id AS BLOB)) + LENGTH(CAST(kind AS BLOB)) + ` +
	`LENGTH(CAST(actor AS BLOB)) + LENGTH(CAST(payload AS BLOB))) OVER (ORDER BY seq) AS bytes FROM events WHERE room_id = ? AND seq > ? ` +
	`ORDER BY seq LIMIT ?) SELECT ` + eventColumns + ` FROM page WHERE bytes <= ? ORDER BY seq`

// scanEvent reads the event in a row, with the stored payload text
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
	payloaded, err := decode(kind, payload)
	if err != nil {
		return Event{}, "", err
	}
	event.Payload, event.At = payloaded, time.UnixMilli(at)
	return event, payload, nil
}

// events returns the events that a query reads, in query order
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

// eventOf returns the room log event with the id, and false when the log has no such event
func eventOf(ctx context.Context, q sqlitex.Querier, room, id string) (Event, bool, error) {
	event, _, err := scanEvent(q.QueryRowContext(ctx, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND id = ?`, room, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Event{}, false, nil
	}
	return event, err == nil, err
}

// author returns the actor that writes an event with the given kind into a room that the authority hosts, starting from the draft actor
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
			return Actor{}, refuse(causeInvalid, "A reply must be written by its own member.")
		}
	case ActorHost:
		if given != (Actor{}) && given != (Actor{Kind: ActorHost, ID: authority}) {
			return Actor{}, refuse(causeInvalid, "A %s event must be written by the room's host icebath.", kind)
		}
		return Actor{Kind: ActorHost, ID: authority}, nil
	case ActorSystem:
		return Actor{}, refuse(causeInvalid, "A %s event is written by the room itself when the room changes, so it can't be appended.",
			kind)
	default:
		return Actor{}, refuse(causeInvalid, "Rooms do not have %s events.", kind)
	}
	if actor.Kind != authors[kind] {
		return Actor{}, refuse(causeInvalid, "A %s event can't be written by a %s.", kind, actor.Kind)
	}
	if err := exact(actor.ID, "event author id"); err != nil {
		return Actor{}, err
	}
	if actor.Name = jsonx.PyStrip(actor.Name); utf8.RuneCountInString(actor.Name) > MaxName {
		return Actor{}, refuse(causeInvalid, "An event author's name has %d characters at most.", MaxName)
	}
	if actor.Profile != "" {
		if err := exact(actor.Profile, "event author profile"); err != nil {
			return Actor{}, err
		}
	}
	return actor, nil
}

// fits refuses an event that neither the room nor the store has space for: ErrFull once the room reaches its event or byte limit, or
// every room together does and no disbanded room is left to purge. An event written from the reserve goes past those limits by the
// reserve, and the store never refuses the event that ends a log
func (t *tx) fits(ctx context.Context, found Room, size int64, past margin) error {
	if past == marginLast {
		return nil
	}
	var spare, spareBytes int64
	if past == marginReserve {
		spare, spareBytes = reserveEvents, reserveBytes
	}
	if found.Latest >= MaxEvents+spare {
		return refuse(causeFull, "This room has reached its event limit. Start a new room to continue.")
	}
	if found.Bytes+size > maxRoomBytes+spareBytes {
		return refuse(causeFull, "This room's log has reached its size limit. Start a new room to continue.")
	}
	limit := maxStoreBytes + spareBytes
	stored, err := t.bytes(ctx)
	if err != nil {
		return err
	}
	if stored+size > limit {
		if _, err := t.prune(ctx, false, max(0, limit-size)); err != nil {
			return err
		}
		if stored, err = t.bytes(ctx); err != nil {
			return err
		}
	}
	if stored+size > limit {
		return ErrFull
	}
	return nil
}

// put writes the event at the next log position for the room read earlier and moves the room forward, in the current write. It
// returns ErrFull when the room has no space for the event, and ErrChanged when the log moved since the read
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
		return Event{}, refuse(causeInvalid, "A room event is %d bytes at most.", MaxEventBytes)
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

// seats refuses member ids that have no seat in the room
func (r Room) seats(members ...string) error {
	for _, id := range members {
		if _, ok := r.Member(id); !ok {
			return refuse(causeInvalid, "The room %s has no member %s.", r.ID, id)
		}
	}
	return nil
}

// append writes the checked draft at the end of the room log under the actor, in the current write. It returns the event written
// earlier under the draft id, and true, when that event matches: the same kind, author, epoch and payload, regardless of the author's
// current name. The files in a message or a reply stay with the event for good. It refuses ErrEventTaken for an id with a different
// event, ErrNoRoom for a missing or disbanded room, ErrAuthority when another icebath hosts the room, ErrChanged when the draft is fenced
// and the log moved forward, ErrFiles when the files are not committed to the event, and ErrFull when the room has no space for it
func (t *tx) append(ctx context.Context, draft Draft, actor Actor) (Event, bool, error) {
	kind := draft.Payload.Kind()
	what, err := json.Marshal(draft.Payload)
	if err != nil {
		return Event{}, false, err
	}
	existing, stored, err := scanEvent(t.QueryRowContext(ctx, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND id = ?`,
		draft.Room, draft.ID))
	switch {
	case err == nil:
		if existing.Kind() != kind || existing.Actor.Kind != actor.Kind || existing.Actor.ID != actor.ID || stored != string(what) ||
			existing.Epoch != draft.Epoch {
			return Event{}, false, ErrEventTaken
		}
		return existing, true, nil
	case !errors.Is(err, sql.ErrNoRows):
		return Event{}, false, err
	}
	found, err := wanted(ctx, t, draft.Room, false)
	if err != nil {
		return Event{}, false, err
	}
	if found.Authority != draft.Authority || found.Epoch != draft.Epoch {
		return Event{}, false, ErrAuthority
	}
	if draft.Fenced && found.Latest != draft.After {
		return Event{}, false, ErrChanged
	}
	if member, ok := draft.Payload.(interface{ seat() string }); ok {
		if err := found.seats(member.seat()); err != nil {
			return Event{}, false, err
		}
	}
	switch said := draft.Payload.(type) {
	case Message:
		err = t.retain(ctx, draft.Room, draft.ID, said.Files)
	case Reply:
		if err = found.seats(said.To...); err == nil {
			err = t.retain(ctx, draft.Room, draft.ID, said.Files)
		}
	}
	if err != nil {
		return Event{}, false, err
	}
	past := marginNone
	if control[kind] || draft.Reserve && actor.Kind == ActorHost {
		past = marginReserve
	}
	written, err := t.put(ctx, found, draft.ID, actor, draft.Payload, past)
	return written, false, err
}

// Append writes the event at the end of the room log. It returns the event written earlier under the same id, and true, when that
// event matches the draft, and refuses with the errors that append gives
func (s *Store) Append(ctx context.Context, draft Draft) (Event, bool, error) {
	room, err := ident(draft.Room, "room id")
	if err != nil {
		return Event{}, false, err
	}
	id, err := ident(draft.ID, "event id")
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
		return Event{}, false, refuse(causeInvalid, "An event needs its room's host epoch, starting at 1, and its previous log position.")
	}
	if err := exact(draft.Authority, "host icebath id"); err != nil {
		return Event{}, false, err
	}
	actor, err := author(draft.Payload.Kind(), draft.Actor, draft.Authority, draft.Payload)
	if err != nil {
		return Event{}, false, err
	}
	draft.Room, draft.ID = room, id
	var written Event
	var replayed bool
	err = s.write(ctx, func(t *tx) error {
		var err error
		written, replayed, err = t.append(ctx, draft, actor)
		return err
	})
	if err != nil {
		return Event{}, false, err
	}
	return written, replayed, nil
}

// Event returns the room log event with the id, including events in a disbanded room with a kept log when asked. It returns false when
// the log has no such event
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

// Events reads the room log after the given seq, oldest first, up to limit events and within the read byte budget. A disbanded room
// with a kept log is readable too when asked
func (s *Store) Events(ctx context.Context, room string, after int64, limit int, disbanded bool) (Page, error) {
	room, err := ident(room, "room id")
	if err != nil {
		return Page{}, err
	}
	if limit < 1 || limit > PageLimit {
		return Page{}, refuse(causeInvalid, "A log read returns between 1 and %d events.", PageLimit)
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
			return refuse(causeInvalid, "The room's log ends at event %d, before the requested position.", found.Latest)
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

// Stop records that the room work stopped under the given stop id, which ends every discussion started before it. It returns the
// event written earlier when a stop was already requested under that id, and true
func (s *Store) Stop(ctx context.Context, binding Binding, cancel string) (Event, bool, error) {
	cancel, err := ident(cancel, "stop id")
	if err != nil {
		return Event{}, false, err
	}
	return s.Append(ctx, Draft{Binding: binding, ID: stopEventID(cancel), Payload: Halt{Cancel: cancel}})
}
