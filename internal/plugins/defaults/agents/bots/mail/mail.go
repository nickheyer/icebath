package mail

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Delivery lifecycle statuses.
const (
	// Queued and waiting for a slot in the target Bot Session.
	Queued = "queued"
	// Active reply in progress.
	Running = "running"
	// Completed. Reply may be empty if the bot chose not to respond.
	Settled = "settled"
	// Reply failed.
	Failed = "failed"
	// Stopped by a user or sender.
	Cancelled = "cancelled"
	// Not delivered (safe to retry).
	Refused = "refused"
	// Reached the bot, but the final outcome is unknown (do not auto-retry).
	Ambiguous = "ambiguous"
)

// Ended reports whether status is terminal.
func Ended(status string) bool {
	switch status {
	case Settled, Failed, Cancelled, Refused, Ambiguous:
		return true
	}
	return false
}

// Delivery author kind values.
const (
	// Local bot via its Bot Session message tool.
	FromBot = "bot"
	// User via BotsService, the /bots command, or the HTTP API.
	FromPerson = "person"
	// Background run delivering results to a Bot Session, such as a scheduled job.
	FromJob = "job"
	// Bot on a remote peer icebath.
	FromPeer = "peer"
)

// Delivery category values.
const (
	// Direct message from a user or bot.
	Message = "message"
	// Output from a background run, such as a scheduled job.
	Result = "result"
	// Error from a failed background run.
	Failure = "failure"
	// Reply or error delivered back to the sending bot for a follow-up turn.
	Answer = "answer"
	// Delivery note appended to the sender's session without triggering a reply.
	Note = "note"
)

// Delivery refusal, failure, and interruption reason codes.
const (
	// Target Bot Session remained busy past the queue timeout.
	Busy = "target_busy"
	// Message expired before processing began.
	Expired = "queued_expired"
	// Target Bot Session loop guard rejected incoming bot messages.
	Looping = "loop_guard"
	// Message ID was marked not_sent before delivery arrived.
	NotSent = "not_sent"
	// Target profile is not a bot.
	NoBot = "no_bot"
	// Owning icebath process exited before the reply finished.
	CutOff = "cut_off"
	// Reply exceeded its turn deadline.
	Deadline = "turn_deadline_exceeded"
	// Cancelled by a user or sender.
	Stopped = "stopped"
	// Remote peer could not be reached.
	Unreached = "peer_unreachable"
	// Remote peer rejected the delivery.
	Rejected = "peer_refused"
	// Target profile turned off failure reports, so the report was recorded without waking the bot.
	Suppressed = "suppressed"
	// Bot on a relaying client's other connection is offline, so nothing was queued.
	Offline = "runtime_offline"
	// Relaying client picked the message up but never reported how it ended.
	Lapsed = "delivery_timeout"
	// Target may have acted on the message, so it must not be resent.
	Unsure = "unknown_outcome"
	// Unspecified failure reason.
	Unknown = "unknown"
)

// Size limits for bot messages (runes) and general delivery text (bytes).
const (
	MaxMessage = 16_000
	MaxText    = 1 << 20
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Valid delivery ID format: 32 to 64 lowercase hex digits.
var shape = lazyRegexp(`^[0-9a-f]{32,64}$`)

// Shaped reports whether id matches the delivery ID format.
func Shaped(id string) bool {
	return shape().MatchString(id)
}

// NewID generates a random 32-character hex delivery ID.
func NewID() string {
	return strs.Random(32)
}

// Derived deterministically hashes parts into a delivery ID.
func Derived(parts ...string) string {
	encoded, _ := json.Marshal(parts)
	return mint(encoded)
}

// AnswerID returns the deterministic delivery ID for a delivery's answer.
func AnswerID(id string) string {
	return Derived("answer", id)
}

// mint returns the lowercase hex SHA-256 digest of data.
func mint(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// DefaultHandle is the bot handle used for the default profile.
const DefaultHandle = "icebath"

// HandleOf returns the bot handle for a local profile name.
func HandleOf(name string) string {
	if name == profile.Default {
		return DefaultHandle
	}
	return name
}

// ProfileOf maps a bot handle back to its local profile name.
func ProfileOf(handle string) string {
	if handle == DefaultHandle {
		return profile.Default
	}
	return handle
}

// Author identifies the sender of a delivery.
type Author struct {
	// Sender kind (one of the From* constants).
	Kind string
	// Local sender profile name, or empty when sent by a peer bot.
	Profile string
	// Sender bot handle and display name, or user/job label.
	Handle, Name string
	// Peer name on the receiving profile for remote senders, or the remote icebath ID if unknown.
	Origin string
	// Local session ID where answers should be delivered, if any.
	Session string
	// Exchange hop count assigned by the sending bot's chain, written only by icebath.
	Hops int
	// Connection ID a relaying client uses for the sender's icebath, or empty unless a client relayed the message.
	Via string
	// Local profile whose scoped credential admitted a message from outside this icebath, or empty when a local sender or a caller
	// reaching every profile sent it. Scoped callers of that profile may read and stop the message.
	Bearer string
}

// Mail contains the immutable fields of an incoming delivery.
type Mail struct {
	ID string
	// Target local profile name, or empty when targeting a peer bot.
	Target string
	// Target peer name and remote bot handle, or empty when targeting a local bot.
	Peer, Bot string
	// Relaying client connection of the target bot named by Bot, or empty unless a client carries the message.
	Link string
	// Target session ID, resolved to the Bot Session when claimed if empty.
	Session  string
	Author   Author
	Category string
	// Sender-written body and wrapped prompt text.
	Message, Text string
	// Maximum queue wait before refusal, or zero when unlimited.
	Wait time.Duration
	// Fan-out group answered together once every member ends, or empty for a message answered on its own.
	Fan string
}

// lane returns the serialization key for local Bot Session deliveries, or empty for peer and relayed deliveries.
func (m Mail) lane() string {
	if m.Peer != "" || m.Link != "" {
		return ""
	}
	return m.Target
}

// digest hashes the canonical delivery payload for idempotency checks.
func (m Mail) digest() string {
	encoded, _ := json.Marshal([]string{m.Target, m.Peer, m.Bot, m.Link, m.Session, m.Author.Kind, m.Author.Profile, m.Author.Handle,
		m.Author.Origin, m.Author.Via, m.Author.Bearer, m.Author.Session, strconv.Itoa(m.Author.Hops), m.Category, m.Message})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// Delivery represents a persisted delivery and its processing state.
type Delivery struct {
	Mail
	Status string
	// Failure or refusal reason code.
	Reason string
	// User-facing error message.
	Error string
	// Bot reply text and whether the bot remained silent.
	Reply  string
	Silent bool
	// Attempt count and unexpected process interruption count.
	Tries, Cuts int
	// Active or last runner run ID.
	Run string
	// Claiming process ID and lease expiration time.
	Process string
	Expires time.Time
	// Requested stop reason, if any.
	Stop string
	// Queue deadline after which the delivery is refused if not started.
	Until time.Time
	// Delivery ID of the generated answer, if any.
	Answered string
	// Lifecycle timestamps.
	Created, Updated, Started, Ended time.Time
}

// Held reports whether an active process lease covers this delivery at now.
func (d Delivery) Held(now time.Time) bool {
	return d.Process != "" && d.Expires.After(now)
}

// Waiting returns all unlaunched, unleased queued deliveries ordered oldest first, including items behind the head of a lane.
func (s *Store) Waiting(ctx context.Context) ([]Delivery, error) {
	var out []Delivery
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = gather(q.QueryContext(ctx, `SELECT `+columns+` FROM deliveries WHERE status = ? AND run = '' AND link = '' AND
			(process = '' OR expires_at <= ?) ORDER BY created_at, rowid`, Queued, time.Now().UnixMilli()))
		return err
	})
	return out, err
}

// End captures the terminal state and optional answer delivery for Finish.
type End struct {
	Status, Reason, Error, Reply string
	Silent                       bool
	// Optional answer delivery inserted atomically with the finish update.
	Answer *Mail
}

// Guard configures per-profile loop protection rate limits.
type Guard struct {
	On bool
	// Maximum bot messages allowed within Window before triggering Pause.
	Most          int
	Window, Pause time.Duration
}

// Filter selects deliveries returned by Store.List.
type Filter struct {
	// Restrict to deliveries sent to or from this profile.
	Profile string
	// Restrict to deliveries exchanged between Profile and this other local profile.
	With string
	// Restrict to deliveries exchanged with this peer and remote bot.
	Peer, Bot string
	// Restrict to deliveries exchanged with the remote bot named by Bot on this relaying client connection.
	Link string
	// Also include the deliveries admitted from outside this icebath through this profile's scoped credential (to With when set), which
	// that credential may read. Applies with Profile alone or with With.
	Bearer string
	// Restrict to deliveries in these statuses.
	Statuses []string
	// Maximum results (defaults to 100, capped at 500).
	Limit int
	// Pagination cursor: return deliveries created before this time.
	Before time.Time
}

// Standing summarizes queue depth, cooldown, and recent activity for a profile.
type Standing struct {
	// Counts of queued and running deliveries.
	Queued, Running int
	// Loop guard cooldown expiration time, or zero if not paused.
	Paused time.Time
	// Most recent delivery to or from the profile, if any.
	Last *Delivery
}

// Letter is the wire payload sent between peer icebath instances.
type Letter struct {
	// Shared delivery ID.
	ID string `json:"id"`
	// Message body written by the sender.
	Text string `json:"text"`
	From Sender `json:"from"`
	// Maximum wait duration in seconds (capped at 60).
	Wait int `json:"wait,omitempty"`
}

// Sender identifies the remote author in a Letter.
type Sender struct {
	Handle string `json:"handle"`
	Name   string `json:"name,omitempty"`
	// Remote icebath instance ID used to resolve the peer name.
	Icebath string `json:"icebath,omitempty"`
	// True if sent by a user on the remote profile rather than a bot.
	Person bool `json:"person,omitempty"`
	// Exchange hop count from the sender's chain.
	Hops int `json:"hops,omitempty"`
}

// Receipt is the external API representation of a Delivery.
type Receipt struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Reason   string `json:"reason,omitempty"`
	Error    string `json:"error,omitempty"`
	Reply    string `json:"reply,omitempty"`
	Silent   bool   `json:"silent,omitempty"`
	To       string `json:"to"`
	From     string `json:"from"`
	Category string `json:"category"`
	// Target session ID and active run ID, once assigned.
	Session string `json:"session,omitempty"`
	Run     string `json:"run,omitempty"`
	Tries   int    `json:"tries,omitempty"`
	// Unix timestamps in seconds (0 if unset).
	Created float64 `json:"created_at"`
	Started float64 `json:"started_at,omitempty"`
	Ended   float64 `json:"ended_at,omitempty"`
	// Live state of the target Bot Session while the message is unsettled, never stored.
	State string `json:"target_state,omitempty"`
	// Reason in sentences in the language of the asking client, never stored.
	ReasonWords string `json:"reason_words,omitempty"`
}

// Receipt converts a Delivery to its API Receipt.
func (d Delivery) Receipt() Receipt {
	return Receipt{ID: d.ID, Status: d.Status, Reason: d.Reason, Error: d.Error, Reply: d.Reply, Silent: d.Silent, To: d.To(), From: d.From(),
		Category: d.Category, Session: d.Session, Run: d.Run, Tries: d.Tries, Created: seconds(d.Created), Started: seconds(d.Started),
		Ended: seconds(d.Ended)}
}

// To formats the recipient address.
func (d Delivery) To() string {
	switch {
	case d.Peer != "":
		return d.Peer + "/" + d.Bot
	case d.Link != "":
		return d.Bot + "@" + d.Link
	}
	return HandleOf(d.Target)
}

// From formats the sender address.
func (d Delivery) From() string {
	switch {
	case d.Author.Via != "":
		return d.Author.Handle + "@" + d.Author.Via
	case d.Author.Origin != "":
		return d.Author.Origin + "/" + d.Author.Handle
	case d.Author.Handle != "":
		return d.Author.Handle
	}
	return d.Author.Name
}

// seconds converts a time.Time to Unix seconds, returning 0 when unset.
func seconds(at time.Time) float64 {
	if at.IsZero() {
		return 0
	}
	return float64(at.UnixMilli()) / 1000
}
