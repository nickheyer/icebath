package mail

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strconv"
	"time"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How a delivery stands
const (
	// Admitted, waiting for its place in the Bot Session it goes into
	Queued = "queued"
	// The reply to it began
	Running = "running"
	// Answered: the reply, empty when the bot stayed silent
	Settled = "settled"
	// The reply to it failed
	Failed = "failed"
	// Stopped by a person or by whoever sent it
	Cancelled = "cancelled"
	// Not delivered, and safe to send again
	Refused = "refused"
	// It reached the bot, and what came of it is not known: not to be sent again
	Ambiguous = "ambiguous"
)

// Whether a delivery of the status is over
func Ended(status string) bool {
	switch status {
	case Settled, Failed, Cancelled, Refused, Ambiguous:
		return true
	}
	return false
}

// Who sent a delivery
const (
	// A bot of this icebath, with the message tool of its Bot Session
	FromBot = "bot"
	// A person, from the Bots screen, /bots or the HTTP API
	FromPerson = "person"
	// A run whose result goes to a Bot Session, such as a scheduled job's
	FromJob = "job"
	// A bot of another icebath
	FromPeer = "peer"
)

// What a delivery is
const (
	// What a bot, a person or a bot of another icebath wrote to the bot
	Message = "message"
	// What a run delivered to the bot, such as the output of a scheduled job
	Result = "result"
	// Why a run that delivers to the bot did not finish
	Failure = "failure"
	// What came of a message a bot sent, which that bot answers in a reply of its own
	Answer = "answer"
	// What came of a message a bot sent, added to the session it was sent from with no reply to it
	Note = "note"
)

// Words of why a delivery was refused, failed or was cut, beside the kinds of failure of a provider that a failed reply names
const (
	// Another reply held the Bot Session past the queue wait
	Busy = "target_busy"
	// It waited past its lifetime before any reply to it began
	Expired = "queued_expired"
	// The loop guard of the Bot Session refused the messages of bots for a while
	Looping = "loop_guard"
	// The id was settled as never sent before a message came under it
	NotSent = "not_sent"
	// The bot it went to is no bot here, or no longer
	NoBot = "no_bot"
	// The reply began and its icebath went away before it ended
	CutOff = "cut_off"
	// The reply went past the limit of its time
	Deadline = "turn_deadline_exceeded"
	// A person or the sender stopped it
	Stopped = "stopped"
	// The other icebath could not be reached
	Unreached = "peer_unreachable"
	// The other icebath refused it
	Rejected = "peer_refused"
	// Nothing tells why
	Unknown = "unknown"
)

// Most characters of a message a bot writes, of its own or from another icebath, and most bytes of anything else a delivery carries
const (
	MaxMessage = 16_000
	MaxText    = 1 << 20
)

// Shape of the id of a delivery: 32 to 64 lower case hex digits
var shape = regexp.MustCompile(`^[0-9a-f]{32,64}$`)

// Whether the text has the shape of the id of a delivery
func Shaped(id string) bool {
	return shape.MatchString(id)
}

// A new id of a delivery
func NewID() string {
	return strs.Random(32)
}

// The id of a delivery made of what names it, the same for the same parts, such as the result of one run to one Bot Session
func Derived(parts ...string) string {
	encoded, _ := json.Marshal(parts)
	return mint(encoded)
}

// Id of the answer of the delivery of the id, one answer a delivery
func AnswerID(id string) string {
	return Derived("answer", id)
}

// 64 hex digits of the sha256 of the bytes
func mint(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Handle the bot of the default profile answers to, which no profile can be named
const DefaultHandle = "icebath"

// Handle of the bot of a profile of this icebath: icebath for the default profile, the name of any other
func HandleOf(name string) string {
	if name == profile.Default {
		return DefaultHandle
	}
	return name
}

// Profile of this icebath the handle of a bot names
func ProfileOf(handle string) string {
	if handle == DefaultHandle {
		return profile.Default
	}
	return handle
}

// Who sent a delivery
type Author struct {
	// One of the From kinds
	Kind string
	// Profile of this icebath that sent it: the bot's, the one the user was on, the job's. Empty for a bot of another icebath
	Profile string
	// Handle and name of the bot that sent it, or what a person or a job is called
	Handle, Name string
	// Peer a delivery of another icebath came from, as the profile it came to names that peer. The name that icebath gave itself when
	// the profile knows no peer of it
	Origin string
	// Session of this icebath the answer goes back into, empty when nothing goes back
	Session string
	// Message of an exchange between bots it is, as the chain of the bot that sent it counted it: 0 for the first, or for one no exchange
	// carried. Written by icebath alone, never by the model
	Hops int
}

// What a delivery carries as it is admitted
type Mail struct {
	ID string
	// Profile of this icebath it goes to, empty for a bot of a peer
	Target string
	// Peer of the author's profile the bot lives on, and the handle of the bot there. Both empty for a bot of this icebath
	Peer, Bot string
	// Session it goes into: empty for the Bot Session of the target, found as it is claimed
	Session  string
	Author   Author
	Category string
	// What the sender wrote, and what the bot is sent: the message under the words of who sent it
	Message, Text string
	// Longest it waits for its reply to begin before it is refused as not delivered, zero for no limit
	Wait time.Duration
}

// Line of the deliveries that go one after another: those into one Bot Session of this icebath. Empty for those to a bot of a peer, which
// that icebath puts in line itself
func (m Mail) lane() string {
	if m.Peer != "" {
		return ""
	}
	return m.Target
}

// Digest of what a delivery carries, which the same id must carry again to be the same delivery
func (m Mail) digest() string {
	encoded, _ := json.Marshal([]string{m.Target, m.Peer, m.Bot, m.Session, m.Author.Kind, m.Author.Profile, m.Author.Handle,
		m.Author.Origin, m.Author.Session, strconv.Itoa(m.Author.Hops), m.Category, m.Message})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// A delivery as the store keeps it
type Delivery struct {
	Mail
	Status string
	// Word of why it was refused, failed, was stopped or is not known, one of those above or a kind of failure of a provider
	Reason string
	// What went wrong, a sentence a user reads
	Error string
	// What the bot answered, and whether it stayed silent
	Reply  string
	Silent bool
	// Runs started for it, and how often its icebath went away under it
	Tries, Cuts int
	// Run of the runner host, or of the other icebath, that answers it now or last
	Run string
	// Icebath that follows it, and until when its claim holds unless renewed
	Process string
	Expires time.Time
	// Why a stop was asked of it, empty while none was
	Stop string
	// When it is refused as not delivered unless its reply began, zero for no limit
	Until time.Time
	// Id of the answer made of it, empty while none was
	Answered string
	// When it was admitted, last changed, its reply began and it ended
	Created, Updated, Started, Ended time.Time
}

// Whether a claim of an icebath holds it now
func (d Delivery) Held(now time.Time) bool {
	return d.Process != "" && d.Expires.After(now)
}

// Deliveries that wait, never given to their bot and held by no claim, oldest first and whatever their place in their line: those an
// icebath looks over for any that waited past their lifetime, which Due gives only once they come first in their line or their queue wait
// passed
func (s *Store) Waiting(ctx context.Context) ([]Delivery, error) {
	var out []Delivery
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = gather(q.QueryContext(ctx, `SELECT `+columns+` FROM deliveries WHERE status = ? AND run = '' AND
			(process = '' OR expires_at <= ?) ORDER BY created_at, rowid`, Queued, time.Now().UnixMilli()))
		return err
	})
	return out, err
}

// How a delivery ended, as the icebath that followed it settles it
type End struct {
	Status, Reason, Error, Reply string
	Silent                       bool
	// The answer that goes back to the bot that sent it, admitted with the end. nil for none
	Answer *Mail
}

// How the loop guard of the Bot Session a delivery goes into is set, as the settings of its profile say
type Guard struct {
	On bool
	// Most messages of bots within the window, and how long their messages are refused once there were more
	Most          int
	Window, Pause time.Duration
}

// Which deliveries a list holds
type Filter struct {
	// Of the profile: sent to it or by it. Every profile when empty
	Profile string
	// To or from the bot of the handle on the peer, with the peer. To or from the profile alone when empty
	Peer, Bot string
	// In one of the statuses, any when none
	Statuses []string
	// Most deliveries listed, 100 when zero, 500 at most
	Limit int
	// Only those made before the time, for the page after one read. None when zero
	Before time.Time
}

// How the deliveries into the Bot Session of a profile stand
type Standing struct {
	// Deliveries waiting and being answered
	Queued, Running int
	// Until when the loop guard refuses the messages of bots, zero when it does not
	Paused time.Time
	// The newest delivery of the profile, sent to it or by it, nil for none
	Last *Delivery
}

// A message one icebath hands another for one of its bots, as the routes of the bots take it
type Letter struct {
	// Id of the delivery on both icebaths
	ID string `json:"id"`
	// What the bot that sent it wrote
	Text string `json:"text"`
	From Sender `json:"from"`
	// Seconds the answer waits for the message to end, none for zero, a minute at most
	Wait int `json:"wait,omitempty"`
}

// The bot of the other icebath that sent a message, as it tells itself
type Sender struct {
	Handle string `json:"handle"`
	Name   string `json:"name,omitempty"`
	// Id of its icebath among the bots of others, which the receiving profile names as one of its peers
	Icebath string `json:"icebath,omitempty"`
	// A person of that icebath wrote it, on the profile of the handle, rather than its bot
	Person bool `json:"person,omitempty"`
	// Message of an exchange between bots it is, as the chain of the bot that sent it counted it: none for the first
	Hops int `json:"hops,omitempty"`
}

// How a delivery stands as the routes of the bots tell it to a program or to another icebath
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
	// Session it went into and the run that answers it, empty before it was given to its bot
	Session string `json:"session,omitempty"`
	Run     string `json:"run,omitempty"`
	Tries   int    `json:"tries,omitempty"`
	// Seconds since 1970, zero when it did not happen yet
	Created float64 `json:"created_at"`
	Started float64 `json:"started_at,omitempty"`
	Ended   float64 `json:"ended_at,omitempty"`
}

// The delivery as its receipt tells it
func (d Delivery) Receipt() Receipt {
	return Receipt{ID: d.ID, Status: d.Status, Reason: d.Reason, Error: d.Error, Reply: d.Reply, Silent: d.Silent, To: d.To(), From: d.From(),
		Category: d.Category, Session: d.Session, Run: d.Run, Tries: d.Tries, Created: seconds(d.Created), Started: seconds(d.Started),
		Ended: seconds(d.Ended)}
}

// Handle of the bot the delivery goes to: the handle of its profile, or the peer and the handle there
func (d Delivery) To() string {
	if d.Peer != "" {
		return d.Peer + "/" + d.Bot
	}
	return HandleOf(d.Target)
}

// Who sent the delivery as a user reads it: the handle of a bot, with the peer it came from before it, or what a person or a job is called
func (d Delivery) From() string {
	switch {
	case d.Author.Origin != "":
		return d.Author.Origin + "/" + d.Author.Handle
	case d.Author.Handle != "":
		return d.Author.Handle
	}
	return d.Author.Name
}

// Seconds since 1970 of a time, zero for the zero time
func seconds(at time.Time) float64 {
	if at.IsZero() {
		return 0
	}
	return float64(at.UnixMilli()) / 1000
}
