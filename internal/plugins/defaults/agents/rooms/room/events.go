package room

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// Room log retention and read limits.
const (
	// MaxEventBytes caps the byte size of one event payload.
	MaxEventBytes = 256 << 10
	// MaxEvents caps the event count in one room log.
	MaxEvents = 50_000
	// maxRoomBytes caps total event bytes in one room.
	maxRoomBytes = 256 << 20
	// maxStoreBytes caps total event bytes across all local rooms (four rooms' worth, matching room files).
	// Past this limit the store purges disbanded rooms oldest-first and stops writing events once none remain.
	maxStoreBytes = 4 * maxRoomBytes
	// reserveEvents and reserveBytes allow a full room to still record a stop or host delivery note.
	// Room disband events bypass both limits.
	reserveEvents = 64
	reserveBytes  = 1 << 20
	// pageBytes caps event bytes returned per log read.
	pageBytes = 2 << 20
	// maxActorBytes caps stored event author byte length.
	maxActorBytes = 4 << 10
	// MaxContinues caps user continuations for one paused discussion.
	MaxContinues = 5
)

// Room log event kinds, each paired with one payload type below.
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
	KindTools        = "turn.tools"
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
	KindContinuation: ActorHost, KindRouted: ActorHost, KindAssignment: ActorHost, KindTools: ActorHost, KindOutage: ActorHost,
	KindCreation: ActorSystem,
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
	// ID is the member id, the id for the icebath that hosts the room, local for the user at this computer, ChatID for a chat sender who
	// posted through /room, or peer: and the installation for another icebath posting into a room here
	ID string `json:"id"`
	// Name is the display label, and Profile is the member or sender profile ID.
	Name    string `json:"name,omitempty"`
	Profile string `json:"profile,omitempty"`
}

// ChatActor prefixes the actor ID for a chat user posting via /room, followed by the hashed chat author ID (ChatID).
const ChatActor = "chat:"

// ChatID hashes a chat author ID into ChatActor plus the first 32 hex digits of its SHA-256 digest. Chat user IDs can
// include characters or lengths invalid for event author IDs, so the actor ID acts as a safe key while Message.By stores the sender.
func ChatID(author string) string {
	sum := sha256.Sum256([]byte(author))
	return ChatActor + hex.EncodeToString(sum[:16])
}

// PeerActor prefixes the actor ID for a message posted by a peer icebath instance into a locally hosted room, followed by its installation ID.
const PeerActor = "peer:"

// system returns the system actor for room control changes.
func system() Actor {
	return Actor{Kind: ActorSystem, ID: "room-control"}
}

// handover returns the system actor for room authority transfers.
func handover() Actor {
	return Actor{Kind: ActorSystem, ID: "authority-control"}
}

// Payload is the event body. Only package-defined payload types are supported.
type Payload interface {
	// Kind returns the event kind string for this payload.
	Kind() string
	// check validates the payload fields.
	check() error
	// of returns the linked thread, discussion, and task IDs (empty when absent).
	of() (thread, discussion, task string)
}

// Coordinates locates a reply within its discussion.
type Coordinates struct {
	// Discussion is the triggering user message event ID, and Thread is its thread ID.
	Discussion string `json:"discussion"`
	Thread     string `json:"thread"`
	// Member is the replying member ID, Index is its zero-based position in the round, and Round is the zero-based round number.
	Member string `json:"member"`
	Index  int    `json:"index"`
	Round  int    `json:"round"`
	// Task is the reply task ID, and Turn is the reply turn ID in its thread.
	Task string `json:"task"`
	Turn string `json:"turn"`
}

// check validates that all coordinate IDs are well formed and Index and Round are zero-based.
func (c Coordinates) check() error {
	for _, field := range [][2]string{{c.Discussion, "discussion id"}, {c.Thread, "reply thread"}, {c.Member, "member id"},
		{c.Task, "task id"}, {c.Turn, "turn id"}} {
		if err := exact(field[0], field[1]); err != nil {
			return err
		}
	}
	if c.Index < 0 || c.Index >= MaxMembers || c.Round < 0 {
		return refuse(causeInvalid, "Reply index and round must start at 0.")
	}
	return nil
}

// of returns the reply thread, discussion, and task IDs.
func (c Coordinates) of() (string, string, string) {
	return c.Thread, c.Discussion, c.Task
}

// seat returns the replying member ID for the event.
func (c Coordinates) seat() string {
	return c.Member
}

// Message is a user message event (message.user).
type Message struct {
	Thread string `json:"thread"`
	Text   string `json:"text"`
	Files  []File `json:"files,omitempty"`
	// By identifies the chat user who posted the message via /room on the hosting instance, or is zero otherwise.
	// Triggered member replies run under this author. Only the hosting instance's /room populates it, never peer posts.
	By tools.Author `json:"by,omitzero"`
}

func (Message) Kind() string { return KindMessage }

func (m Message) check() error {
	if err := exact(m.Thread, "message thread"); err != nil {
		return err
	}
	if !utf8.ValidString(m.Text) {
		return refuse(causeInvalid, "Message text must be valid UTF-8.")
	}
	if by, _ := tools.CleanAuthor(m.By.ID, m.By.Name, m.By.Bot, 0, ""); by != m.By {
		return refuse(causeInvalid, "The chat sender of a message must be a cleaned author with no hop count.")
	}
	return checkFiles(m.Files)
}

func (m Message) of() (string, string, string) { return m.Thread, "", "" }

// Reply is a member reply event (message.member).
type Reply struct {
	Coordinates
	Text  string `json:"text"`
	Files []File `json:"files,omitempty"`
	// To lists target member IDs for attached files (empty means all members).
	To []string `json:"to,omitempty"`
}

func (Reply) Kind() string { return KindReply }

func (r Reply) check() error {
	if err := r.Coordinates.check(); err != nil {
		return err
	}
	if !utf8.ValidString(r.Text) {
		return refuse(causeInvalid, "Reply text must be valid UTF-8.")
	}
	seen := map[string]bool{}
	for _, member := range r.To {
		if err := exact(member, "member id"); err != nil {
			return err
		}
		if seen[member] {
			return refuse(causeInvalid, "Member %s is listed twice in file recipients.", member)
		}
		seen[member] = true
	}
	return checkFiles(r.Files)
}

// Start records the start of a member reply attempt (turn.started).
type Start struct {
	Coordinates
	// Generation is the 1-based attempt number for this reply.
	Generation int64 `json:"generation"`
}

func (Start) Kind() string { return KindStart }

func (s Start) check() error {
	if s.Generation < 1 {
		return refuse(causeInvalid, "Reply attempt generation must start at 1.")
	}
	return s.Coordinates.check()
}

// Settlement records completion of a member reply (turn.settled).
type Settlement struct {
	Coordinates
	// Seen is the sequence number of the last event read by the member.
	Seen int64 `json:"seen"`
	// Reply is the posted reply event ID, empty if Passed is true.
	Reply  string `json:"reply,omitempty"`
	Passed bool   `json:"passed"`
}

func (Settlement) Kind() string { return KindSettlement }

func (s Settlement) check() error {
	switch {
	case s.Seen < 1:
		return refuse(causeInvalid, "A finished reply requires the member's last seen event sequence.")
	case s.Passed && s.Reply != "":
		return refuse(causeInvalid, "A passed turn cannot include a reply.")
	case !s.Passed:
		if err := exact(s.Reply, "reply event id"); err != nil {
			return err
		}
	}
	return s.Coordinates.check()
}

// Failure records a failed reply turn (turn.failed).
type Failure struct {
	Coordinates
	Seen  int64  `json:"seen"`
	Error string `json:"error"`
	// Reason is a standardized failure category identifier.
	Reason string `json:"reason,omitempty"`
}

func (Failure) Kind() string { return KindFailure }

func (f Failure) check() error {
	if f.Seen < 1 || strings.TrimSpace(f.Error) == "" {
		return refuse(causeInvalid, "A failed reply requires the member's last seen event sequence and an error message.")
	}
	if f.Reason != "" {
		if err := exact(f.Reason, "failure kind"); err != nil {
			return err
		}
	}
	return f.Coordinates.check()
}

// Cancellation records a cancelled reply turn (turn.cancelled).
type Cancellation struct {
	Coordinates
	Seen   int64  `json:"seen"`
	Reason string `json:"reason"`
}

func (Cancellation) Kind() string { return KindCancellation }

func (c Cancellation) check() error {
	if c.Seen < 1 || strings.TrimSpace(c.Reason) == "" {
		return refuse(causeInvalid, "A cancelled reply requires the member's last seen event sequence and a reason.")
	}
	return c.Coordinates.check()
}

// Deferral records a deferred reply waiting for user retry or discard (turn.deferred).
type Deferral struct {
	Coordinates
	Seen int64 `json:"seen"`
	// Generation is the 1-based attempt number that was deferred.
	Generation int64  `json:"generation"`
	Reason     string `json:"reason"`
}

func (Deferral) Kind() string { return KindDeferral }

func (d Deferral) check() error {
	if d.Seen < 1 || d.Generation < 1 || strings.TrimSpace(d.Reason) == "" {
		return refuse(causeInvalid, "A deferred reply requires the member's last seen event sequence, attempt number, and reason.")
	}
	return d.Coordinates.check()
}

// Creation records room creation (room.created).
type Creation struct {
	Name string `json:"name"`
	// Members lists the initial member IDs.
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

// Renaming records a room rename (room.renamed).
type Renaming struct {
	Name string `json:"name"`
}

func (Renaming) Kind() string { return KindRenaming }

func (r Renaming) check() error {
	name, err := named(r.Name)
	if err == nil && name != r.Name {
		return refuse(causeInvalid, "Room names cannot have leading or trailing whitespace.")
	}
	return err
}

func (Renaming) of() (string, string, string) { return "", "", "" }

// Disbanding records that the room was disbanded (room.disbanded).
type Disbanding struct{}

func (Disbanding) Kind() string { return KindDisbanding }

func (Disbanding) check() error { return nil }

func (Disbanding) of() (string, string, string) { return "", "", "" }

// Settings records room context and routing configuration (room.context_set).
// Purpose describes the room goal, Notes provides shared member context,
// Routing selects recipients for unaddressed user messages, and Lead specifies the lead member ID under lead routing.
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
		return refuse(causeInvalid, "Room settings must have trimmed whitespace and specify a lead only under lead routing.")
	}
	return nil
}

func (Settings) of() (string, string, string) { return "", "", "" }

// Membership records a member roster update (room.members_changed).
// Previous and Members store the roster before and after the change at room Revision.
type Membership struct {
	Previous []Member `json:"previous"`
	Members  []Member `json:"members"`
	Revision int64    `json:"revision"`
}

func (Membership) Kind() string { return KindMembers }

func (m Membership) check() error {
	if m.Revision < 1 {
		return refuse(causeInvalid, "A roster edit requires the 1-based base room revision.")
	}
	for _, roster := range [][]Member{m.Previous, m.Members} {
		kept, _, err := seated(roster)
		if err != nil {
			return err
		}
		if !slices.EqualFunc(kept, roster, sameSeat) {
			return refuse(causeInvalid, "Member IDs, handles, and names must have trimmed whitespace.")
		}
	}
	return nil
}

func (Membership) of() (string, string, string) { return "", "", "" }

// sameSeat reports whether two member definitions match across all fields including peer address.
func sameSeat(a, b Member) bool {
	if (a.Peer == nil) != (b.Peer == nil) {
		return false
	}
	if a.Peer != nil && *a.Peer != *b.Peer {
		return false
	}
	return a.ID == b.ID && a.Profile == b.Profile && a.Handle == b.Handle && a.Name == b.Name
}

// Routed records router selection for an unaddressed user message (room.routed).
// Members lists selected IDs, Everyone broadcasts to all members when true, and Fallback is set if routing failed.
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
		return refuse(causeInvalid, "Routed events require a members slice (empty when everyone receives the message).")
	case r.Everyone == (len(r.Members) > 0) || r.Fallback && !r.Everyone:
		return refuse(causeInvalid, "Routed events must target specific members or everyone, and fallback routing must target everyone.")
	}
	return distinct(r.Members)
}

func (r Routed) of() (string, string, string) { return r.Thread, r.Discussion, "" }

// Assignment records lead routing for an unaddressed user message (room.assignment).
// Fallback is set when the lead routing task failed or returned no valid pick, assigning only the lead.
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
		return refuse(causeInvalid, "Lead assignment must target at least one member.")
	case a.Fallback && (len(a.Members) != 1 || a.Members[0] != a.Lead):
		return refuse(causeInvalid, "Fallback lead assignment must target only the lead.")
	}
	return distinct(a.Members)
}

func (a Assignment) of() (string, string, string) { return a.Thread, a.Discussion, a.Task }

// MaxToolRecords caps the tool calls one turn.tools event lists; MaxToolName caps the characters kept from each tool name.
const (
	MaxToolRecords = 32
	MaxToolName    = 128
)

// ToolUse is one tool call a member made while writing a reply.
type ToolUse struct {
	Name   string `json:"name"`
	Failed bool   `json:"failed,omitempty"`
	// Seconds is the call duration, nil when it is not known.
	Seconds *float64 `json:"seconds,omitempty"`
}

// Tools lists the tool calls behind a posted reply for the people reading the room (turn.tools).
// No prompt reads it, it carries nothing from a call's arguments or result, and it has no task ID, so it never reads as a turn outcome.
type Tools struct {
	Member string    `json:"member"`
	Reply  string    `json:"reply"`
	Tools  []ToolUse `json:"tools"`
	// Omitted counts further tool calls left out of the record.
	Omitted int `json:"omitted,omitempty"`
}

func (Tools) Kind() string { return KindTools }

func (t Tools) check() error {
	if err := exact(t.Member, "member id"); err != nil {
		return err
	}
	if err := exact(t.Reply, "reply event id"); err != nil {
		return err
	}
	switch {
	case len(t.Tools) == 0 || len(t.Tools) > MaxToolRecords:
		return refuse(causeInvalid, "A tool record lists 1 to %d tool calls.", MaxToolRecords)
	case t.Omitted < 0:
		return refuse(causeInvalid, "A tool record cannot omit a negative number of tool calls.")
	}
	for _, use := range t.Tools {
		switch {
		case !utf8.ValidString(use.Name) || strings.TrimSpace(use.Name) != use.Name || use.Name == "" ||
			utf8.RuneCountInString(use.Name) > MaxToolName:
			return refuse(causeInvalid, "Tool names in a tool record must be 1 to %d characters without surrounding spaces.", MaxToolName)
		case use.Seconds != nil && (math.IsNaN(*use.Seconds) || math.IsInf(*use.Seconds, 0) || *use.Seconds < 0):
			return refuse(causeInvalid, "Tool call durations must be finite and not negative.")
		}
	}
	return nil
}

func (Tools) of() (string, string, string) { return "", "", "" }

// distinct rejects malformed, duplicate, or excess member IDs.
func distinct(members []string) error {
	if len(members) > MaxMembers {
		return refuse(causeInvalid, "A room can have at most %d members.", MaxMembers)
	}
	seen := map[string]bool{}
	for _, member := range members {
		if err := exact(member, "member id"); err != nil {
			return err
		}
		if seen[member] {
			return refuse(causeInvalid, "Member %s is listed twice.", member)
		}
		seen[member] = true
	}
	return nil
}

// Halt records a room stop request, ending all prior discussions (room.stop_requested).
type Halt struct {
	// Cancel is the stop request ID.
	Cancel string `json:"cancel"`
}

func (Halt) Kind() string { return KindHalt }

func (h Halt) check() error { return exact(h.Cancel, "stop id") }

func (Halt) of() (string, string, string) { return "", "", "" }

// Activity records that a discussion has ended (room.activity).
type Activity struct {
	Discussion string `json:"discussion"`
	Thread     string `json:"thread"`
	// Status is ActivitySettled or ActivityBounded, and Reason is the completion reason identifier.
	Status string `json:"status"`
	Reason string `json:"reason"`
}

func (Activity) Kind() string { return KindActivity }

func (a Activity) check() error {
	if a.Status != ActivitySettled && a.Status != ActivityBounded {
		return refuse(causeInvalid, "Activity status must be settled or bounded.")
	}
	for _, field := range [][2]string{{a.Discussion, "discussion id"}, {a.Thread, "discussion thread"},
		{a.Reason, "activity reason"}} {
		if err := exact(field[0], field[1]); err != nil {
			return err
		}
	}
	return nil
}

func (a Activity) of() (string, string, string) { return a.Thread, a.Discussion, "" }

// Continuation records a user continuation of a paused discussion (room.continued).
type Continuation struct {
	Discussion string `json:"discussion"`
	Thread     string `json:"thread"`
	// Grant is the 1-based continuation count, up to MaxContinues.
	Grant int `json:"grant"`
}

func (Continuation) Kind() string { return KindContinuation }

func (c Continuation) check() error {
	if c.Grant < 1 || c.Grant > MaxContinues {
		return refuse(causeInvalid, "A paused discussion can continue at most %d times.", MaxContinues)
	}
	if err := exact(c.Discussion, "discussion id"); err != nil {
		return err
	}
	return exact(c.Thread, "discussion thread")
}

func (c Continuation) of() (string, string, string) { return c.Thread, c.Discussion, "" }

// Outage records that members were unreachable when requesting replies (member.unavailable).
type Outage struct {
	Error string `json:"error"`
	// Reason is a standardized failure category identifier.
	Reason string `json:"reason,omitempty"`
}

func (Outage) Kind() string { return KindOutage }

func (o Outage) check() error {
	if strings.TrimSpace(o.Error) == "" {
		return refuse(causeInvalid, "Outage events require an error message.")
	}
	if o.Reason == "" {
		return nil
	}
	return exact(o.Reason, "unreachable reason")
}

func (Outage) of() (string, string, string) { return "", "", "" }

// Claim records room authority takeover by this icebath instance (authority.claimed).
type Claim struct {
	// Previous is the prior host instance ID, Authority is this instance ID, and Epoch is the new host epoch.
	Previous  string `json:"previous"`
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	// Promoted reports whether this instance promoted its local replica of a remotely hosted room.
	Promoted bool `json:"promoted"`
	// Reason is an optional user-supplied takeover reason.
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
		return refuse(causeInvalid, "Takeover authority epoch must be at least 2.")
	}
	if utf8.RuneCountInString(c.Reason) > MaxName {
		return refuse(causeInvalid, "Takeover reason cannot exceed %d characters.", MaxName)
	}
	return nil
}

func (Claim) of() (string, string, string) { return "", "", "" }

// Loss records room authority loss to another icebath instance (authority.lost).
type Loss struct {
	// Previous is this instance ID, and Authority is the new host instance ID at Epoch.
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
		return refuse(causeInvalid, "Takeover authority epoch must be at least 2.")
	}
	return nil
}

func (Loss) of() (string, string, string) { return "", "", "" }

// decode unmarshals JSON payload text into the concrete Payload type for kind.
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
	case KindTools:
		return parsed[Tools](raw)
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
	return nil, refuse(causeInvalid, "Unsupported room event kind %s.", kind)
}

// parsed unmarshals raw JSON into payload type T.
func parsed[T Payload](raw string) (Payload, error) {
	var payload T
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// Event is an entry in a room event log.
type Event struct {
	Room string
	// Seq is the contiguous 1-based log sequence number.
	Seq int64
	ID  string
	// Actor is the author that wrote this event at Epoch.
	Actor   Actor
	Epoch   int64
	Payload Payload
	At      time.Time
}

// Kind returns the event kind string.
func (e Event) Kind() string {
	return e.Payload.Kind()
}

// Draft describes a new event to append to a room log.
type Draft struct {
	// Binding identifies the room, host authority, and epoch expected by the writer.
	Binding
	// ID is the idempotent event ID. Rewriting the same event returns the first entry.
	ID string
	// Actor specifies the author for user messages and member replies (defaulting to local or the member ID).
	// System and host events ignore Actor or leave it empty.
	Actor   Actor
	Payload Payload
	// Fenced enables optimistic concurrency checking against After (0 when the log is empty).
	After  int64
	Fenced bool
	// Reserve permits host events to use reserved log space past normal limits.
	Reserve bool
}

// Page is a slice of events returned by a room log read.
type Page struct {
	Events []Event
	// Cursor is the last returned sequence number (or requested offset when empty), and Latest is the log head sequence.
	Cursor, Latest int64
	// More reports whether additional events follow Cursor.
	More bool
	// Authority is the current room host at Epoch.
	Authority string
	Epoch     int64
}

const eventColumns = "room_id, seq, id, kind, actor, epoch, payload, created_at"

// pageQuery selects events after a given sequence number, ordered oldest-first within row and byte limits.
// Parameters: room_id, after seq, limit, max bytes.
const pageQuery = `WITH page AS (SELECT ` + eventColumns + `, SUM(LENGTH(CAST(id AS BLOB)) + LENGTH(CAST(kind AS BLOB)) + ` +
	`LENGTH(CAST(actor AS BLOB)) + LENGTH(CAST(payload AS BLOB))) OVER (ORDER BY seq) AS bytes FROM events WHERE room_id = ? AND seq > ? ` +
	`ORDER BY seq LIMIT ?) SELECT ` + eventColumns + ` FROM page WHERE bytes <= ? ORDER BY seq`

// scanEvent scans one event row and returns the decoded Event plus raw JSON payload text.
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

// events queries and scans multiple event rows in query order.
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

// eventOf fetches a single room event by ID, returning false when not found.
func eventOf(ctx context.Context, q sqlitex.Querier, room, id string) (Event, bool, error) {
	event, _, err := scanEvent(q.QueryRowContext(ctx, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND id = ?`, room, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Event{}, false, nil
	}
	return event, err == nil, err
}

// author validates and normalizes the event author for kind, host authority, and payload.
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
			return Actor{}, refuse(causeInvalid, "A reply must be authored by its owning member.")
		}
	case ActorHost:
		if given != (Actor{}) && given != (Actor{Kind: ActorHost, ID: authority}) {
			return Actor{}, refuse(causeInvalid, "A %s event must be authored by the room's host icebath.", kind)
		}
		return Actor{Kind: ActorHost, ID: authority}, nil
	case ActorSystem:
		return Actor{}, refuse(causeInvalid, "A %s event is generated by room state changes and cannot be appended directly.",
			kind)
	default:
		return Actor{}, refuse(causeInvalid, "Unknown room event kind %s.", kind)
	}
	if actor.Kind != authors[kind] {
		return Actor{}, refuse(causeInvalid, "A %s event cannot be authored by a %s.", kind, actor.Kind)
	}
	if err := exact(actor.ID, "event author id"); err != nil {
		return Actor{}, err
	}
	if actor.Name = jsonx.PyStrip(actor.Name); utf8.RuneCountInString(actor.Name) > MaxName {
		return Actor{}, refuse(causeInvalid, "Event author name cannot exceed %d characters.", MaxName)
	}
	if actor.Profile != "" {
		if err := profiled(actor.Profile); err != nil {
			return Actor{}, err
		}
	}
	return actor, nil
}

// fits enforces room and store capacity bounds, pruning disbanded rooms if needed and honoring reserved/final margins.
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

// put inserts the next event row and advances the room sequence counter atomically.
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
		return Event{}, refuse(causeInvalid, "Event author cannot exceed %d bytes.", maxActorBytes)
	case len(what) > MaxEventBytes:
		return Event{}, refuse(causeInvalid, "Event payload cannot exceed %d bytes.", MaxEventBytes)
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

// seats verifies that every member ID belongs to the room roster.
func (r Room) seats(members ...string) error {
	for _, id := range members {
		if _, ok := r.Member(id); !ok {
			return refuse(causeInvalid, "Room %s has no member %s.", r.ID, id)
		}
	}
	return nil
}

// append validates and writes draft under actor, handling idempotent replays and retaining attached files.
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

// Append writes draft to the end of the room log, returning existing and true on an identical idempotent replay.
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
		return Event{}, false, refuse(causeInvalid, "Event payload cannot be nil.")
	}
	if err := draft.Payload.check(); err != nil {
		return Event{}, false, err
	}
	if draft.Epoch < 1 || draft.Fenced && draft.After < 0 {
		return Event{}, false, refuse(causeInvalid, "Events require a 1-based host epoch and a non-negative fence sequence.")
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

// Event fetches a single room event by ID, optionally including disbanded rooms with retained logs.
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

// Events returns up to limit log events after sequence number after within the read byte budget.
// When disbanded is true, rooms with retained logs remain readable.
func (s *Store) Events(ctx context.Context, room string, after int64, limit int, disbanded bool) (Page, error) {
	room, err := ident(room, "room id")
	if err != nil {
		return Page{}, err
	}
	if limit < 1 || limit > PageLimit {
		return Page{}, refuse(causeInvalid, "Log page limit must be between 1 and %d events.", PageLimit)
	}
	if after < 0 {
		return Page{}, refuse(causeInvalid, "Log offset cannot be negative.")
	}
	var page Page
	err = s.read(ctx, func(q sqlitex.Querier) error {
		found, err := wanted(ctx, q, room, disbanded)
		if err != nil {
			return err
		}
		if after > found.Latest {
			return refuse(causeInvalid, "Room log ends at event %d before the requested offset.", found.Latest)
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

// Stop records a room stop request under cancel, returning the existing event and true on replay.
func (s *Store) Stop(ctx context.Context, binding Binding, cancel string) (Event, bool, error) {
	cancel, err := ident(cancel, "stop id")
	if err != nil {
		return Event{}, false, err
	}
	return s.Append(ctx, Draft{Binding: binding, ID: stopEventID(cancel), Payload: Halt{Cancel: cancel}})
}
