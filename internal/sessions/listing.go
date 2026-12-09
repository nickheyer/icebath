package sessions

import (
	"context"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Listing reads session records the way listings, counts, pickers and the bots roster need them, and holds the deletes those views drive:
// a delete of exactly what a view showed, and the delete of a session left empty.
type Listing interface {
	// Count returns how many sessions the filter matches by the rules of List, without its limit and offset, so the total of a listing
	// matches its pages.
	Count(ctx context.Context, filter *sessionsv1.Filter) (int, error)
	// AtLeast reports whether the profile, or every profile when profile is empty, has at least n sessions, archived and hidden ones
	// included.
	AtLeast(ctx context.Context, profile string, n int) (bool, error)
	// BySource counts the sessions the filter matches by the rules of Count, keyed by source.
	BySource(ctx context.Context, filter *sessionsv1.Filter) (map[string]int, error)
	// Statuses returns, for each non-empty id, the status its last stored message of any visibility gives by TurnStatus, in one read. An
	// id without messages, a session the store does not have included, reads StatusEmpty.
	Statuses(ctx context.Context, ids []string) (map[string]string, error)
	// Descendants lists the session and every session below it over continuations, never through a branch, a subagent, a fork or a
	// spawned session, each with its parent and its start, the session first. A session the store does not have gives an empty list.
	Descendants(ctx context.Context, id string) ([]Edge, error)
	// Targets lists what Delete would remove for the session: the session, the other sessions of its conversation in id order, then the
	// sessions of its subagent conversations in id order. A session the store does not have gives an empty list.
	Targets(ctx context.Context, id string) ([]string, error)
	// EmptyCandidate reports whether the session has no title, no messages and no child sessions.
	EmptyCandidate(ctx context.Context, id string) (bool, error)
	// ByID lists the conversations the filter lists whose session ids match text, each at its tip: those with a session whose id is
	// text first, then those with an id that starts with it, then those with an id that contains it, each group by last activity,
	// newest first. Every session of a conversation counts toward its match. The filter limit caps the list, 20 when it is not set, and
	// blank text or a negative limit gives an empty list.
	ByID(ctx context.Context, text string, filter *sessionsv1.Filter) ([]*sessionsv1.Session, error)
	// LastActive returns how recent the session is, without the usage the store has not written yet: the later of its activity time
	// and its newest stored message, each counted only when Trusted, otherwise its start when that is trusted. It returns the zero time
	// when the store does not have the session or no time is trusted.
	LastActive(ctx context.Context, id string) (time.Time, error)
	// Recent lists the most recently active conversations within the bounds of ask.Bounded, each projected to its freshest tip that did
	// not end. It leaves out archived and hidden sessions, subagents and the sources ask excludes. Each record is its tip's, with the
	// title of the conversation's first session when the tip has none, the start of the first session as Created, ConversationId naming
	// the first session, and Preview and Read filled. A read that runs past ask.Timeout stops and fails with a *RecentTimeout.
	Recent(ctx context.Context, ask RecentAsk) ([]*sessionsv1.Session, error)
	// Routed lists the sessions that started last on each chat key of the profile, or of every profile when profile is empty, every one
	// of them when two started at once, most recently active by the rule of LastActive first, each with that time as Updated. A platform
	// keeps only the sessions whose surface is that platform, compared in ASCII without case, and active keeps only the sessions that did
	// not end. Both apply after the newest sessions of each key are picked, so a key whose newest session ended or is on another platform
	// lists none of its older sessions.
	Routed(ctx context.Context, profile, platform string, active bool) ([]*sessionsv1.Session, error)
	// Roster reads the sessions the bots roster shows for ask, in one read.
	Roster(ctx context.Context, ask RosterAsk) (Roster, error)
	// LiveFacts reads what the live listing shows of the sessions with the given ids, and their unsettled admissions, in one read.
	LiveFacts(ctx context.Context, ids []string) (LiveFacts, error)
	// FirstStarted returns the earliest start among the sessions of the profile, or of every profile when profile is empty, or the zero
	// time when there is no session.
	FirstStarted(ctx context.Context, profile string) (time.Time, error)
	// Longest returns the session of the profile, or of every profile when profile is empty, that stores the most messages of any
	// visibility. A profile whose sessions store no messages names one of its sessions, and a profile without sessions gives an empty
	// string.
	Longest(ctx context.Context, profile string) (string, error)
	// InWorkspace returns the ids among ids, in their order, whose session is in workspace: its git repo root is workspace, or it has no
	// repo root and its directory is workspace or a folder under it, with either path separator.
	InWorkspace(ctx context.Context, ids []string, workspace string) ([]string, error)
	// Picker reads the facts of the session picker in one read: where the conversation of each of roots was opened, the picker columns
	// of each of segments and the latest reply of each of replies. An id the store does not have is left out of its map.
	Picker(ctx context.Context, roots, segments, replies []string) (PickerFacts, error)
	// SubagentSessions lists the subagent sessions whose subagent id is subagent, newest started first and by id from the greatest when
	// two started at once. It proves nothing about who owns them.
	SubagentSessions(ctx context.Context, subagent string) ([]string, error)
	// Unbound lists the sessions of user on the chat app source in the profile that a topic can take up, most recently active first and
	// then latest started, at most limit, with Preview filled: none that a topic binding of the app names, none that a route of the app's
	// own scope names, which is a chat of the app talking to it now, and none that ended for compression, because it resumes at its tip.
	// The chat app of a session is its surface. A limit of 0 gives an empty list, and a negative limit lists every such session.
	Unbound(ctx context.Context, profile, source, user string, limit int) ([]*sessionsv1.Session, error)

	// DeleteChecked deletes the session as Delete does, while the store still matches what the caller saw. It deletes nothing and
	// returns an empty list when the ids Targets gives differ from check.Targets, or when a session in check.Seen no longer has the
	// TranscriptMark the caller read. With check.Guarded, a session to delete that holds a live turn lease or summary lock refuses the
	// delete with fault.WriteGuarded. It returns every id it removed.
	DeleteChecked(ctx context.Context, id string, check DeleteCheck) ([]string, error)
	// DeleteIfEmpty deletes the session when it has no title, no messages and no children, its conversation is the session alone, and
	// no live process runs it and no live turn lease or summary lock holds it. The retirement of its id ages out after the retry horizon,
	// so the id can be created again. It returns the removed id, or an empty list when it deleted nothing.
	DeleteIfEmpty(ctx context.Context, id string) ([]string, error)
}

// The Status constants say what the last stored message of a session says about its turn.
const (
	// The session stores no message
	StatusEmpty = "empty"
	// The turn finished with a reply
	StatusComplete = "complete"
	// The turn stopped before its reply: the last message is from the user or a tool, an assistant message that calls tools, or a
	// message that finished as interrupted
	StatusInterrupted = "interrupted"
	// The turn ended in an error
	StatusError = "error"
)

// ErrorFinishes lists the finish reasons of a last message that make the status StatusError.
var ErrorFinishes = []string{"error", "agent_error", "content_filter"}

// TurnStatus returns the status that a session's last stored message gives, from its role, whether it calls tools and its finish reason.
// The finish reason is compared trimmed and in lower case: one in ErrorFinishes gives StatusError, and an interrupted one gives
// StatusInterrupted. Otherwise a message from the user or a tool, or an assistant message that calls tools, gives StatusInterrupted, and
// every other message StatusComplete.
func TurnStatus(role sessionsv1.Role, calls bool, finish string) string {
	finish = strings.ToLower(strings.TrimSpace(finish))
	for _, failed := range ErrorFinishes {
		if finish == failed {
			return StatusError
		}
	}
	switch {
	case finish == StatusInterrupted, role == sessionsv1.Role_ROLE_USER, role == sessionsv1.Role_ROLE_TOOL,
		role == sessionsv1.Role_ROLE_ASSISTANT && calls:
		return StatusInterrupted
	}
	return StatusComplete
}

// Edge is one session of a walk over continuations, with its stored parent, empty when it has none, and its start.
type Edge struct {
	Session, Parent string
	Started         time.Time
}

// DeleteCheck is what a caller saw of a session before it asked DeleteChecked to delete it.
type DeleteCheck struct {
	// Targets are the ids that Targets returned. Empty skips the check of the ids
	Targets []string
	// Seen has, by session id, the TranscriptMark the caller read of each session it showed. A session missing from it is not checked
	Seen map[string]Seen
	// Guarded refuses the delete when a session it would remove holds a live turn lease or summary lock
	Guarded bool
}

// Seen is the TranscriptMark of a session: how many messages it stores, its highest message id and the revision of its in-place edits.
// Within one database the three stay the same only while the messages stay the same.
type Seen struct {
	Count, Last, Revision int64
}

// The defaults and ceilings of the bounds of Recent.
const (
	RecentLimit      = 20
	RecentTimeLimit  = 3 * time.Second
	RecentCandidates = 2048
	RecentLineage    = 8192
)

// RecentAsk bounds a Recent read. Bounded applies the defaults and ceilings, and Recent reads within them. A zero field takes its
// default.
type RecentAsk struct {
	// Profile selects the profile, every profile when it is empty
	Profile string
	// Limit is how many conversations to list: RecentLimit when it is 0, and 1 when it is negative
	Limit int
	// Exclude lists sources left out
	Exclude []string
	// Timeout is how long the read may run: RecentTimeLimit when it is 0. A negative Timeout leaves no time, so the read fails with a
	// *RecentTimeout
	Timeout time.Duration
	// Candidates is how many recently active sessions the read considers: when it is 0 or less, 8 for each conversation listed and at
	// least 128. It is kept between Limit and RecentCandidates
	Candidates int
	// Lineage is how many sessions the read walks to find the tips of the candidates: when it is 0 or less, 8 for each candidate. It is
	// kept between Candidates and RecentLineage
	Lineage int
}

// Bounded returns the ask with its defaults and ceilings applied. Bounding a bounded ask again changes nothing.
func (a RecentAsk) Bounded() RecentAsk {
	switch {
	case a.Limit == 0:
		a.Limit = RecentLimit
	case a.Limit < 0:
		a.Limit = 1
	}
	if a.Timeout == 0 {
		a.Timeout = RecentTimeLimit
	}
	if a.Candidates <= 0 {
		a.Candidates = max(128, a.Limit*8)
	}
	a.Candidates = max(a.Limit, min(a.Candidates, RecentCandidates))
	if a.Lineage <= 0 {
		a.Lineage = min(RecentLineage, a.Candidates*8)
	}
	a.Lineage = max(a.Candidates, min(a.Lineage, RecentLineage))
	return a
}

// RecentTimeout refuses a Recent read that ran past its time, so it lists nothing. errors.Is matches it against fault.ErrTransient and
// the kinds above it, so the caller can try again.
type RecentTimeout struct {
	Timeout time.Duration
}

func (e *RecentTimeout) Error() string {
	return "Listing the recent sessions took longer than " + max(e.Timeout, 0).String() + ", so it stopped. Try again, or narrow the list."
}

// Is reports whether target is fault.ErrTransient or a kind above it.
func (e *RecentTimeout) Is(target error) bool { return fault.ErrTransient.Is(target) }

// Cause returns the unknown bucket, because a slow read is no fault of the disk.
func (e *RecentTimeout) Cause() fault.Cause { return fault.CauseUnknown }

// Unwrap returns the refusal as a connect error with the deadline exceeded code.
func (e *RecentTimeout) Unwrap() error {
	return connect.NewError(connect.CodeDeadlineExceeded, e.Error())
}

// RosterAsk selects the sessions the bots roster shows.
type RosterAsk struct {
	// Profile selects the profile, every profile when it is empty
	Profile string
	// User is the owner the roster is for. Empty reads as the operator, who sees the sessions of every owner
	User string
	// Rule decides whether a stored owner belongs to User. Nil keeps only an owner equal to User
	Rule *authority.OwnerRule
	// Workers lists the sources of worker sessions, which the roster's last session leaves out and its worker session comes from
	Workers []string
}

// Roster is what the bots roster shows of a profile's sessions.
type Roster struct {
	// Bot is the bot's hidden Bot Session, when it is not archived and belongs to the user
	Bot *RosterSession
	// Last is the newest session at this computer that belongs to the user and is neither archived, hidden nor a worker session
	Last *RosterSession
	// Worker is the most recently active worker session that is neither archived nor hidden, whoever it belongs to
	Worker *sessionsv1.Session
}

// RosterSession is a conversation the bots roster shows: the session found, its compression tip, which the roster opens and whose stamps
// and message count it shows, the title of the conversation's first session, and the latest line of the tip's dialogue, cut after 80
// characters and marked "..."
type RosterSession struct {
	Session, Tip *sessionsv1.Session
	RootTitle    string
	Preview      string
}

// PickerFacts is what Picker reads in one read.
type PickerFacts struct {
	// Roots has, by id, where the conversation's first session was opened
	Roots map[string]PickerRoot
	// Segments has, by id, the picker columns of the session
	Segments map[string]PickerSegment
	// Replies has, by id, the newest assistant reply of the session that shows text the way a display read shows it, live or folded by
	// a compaction in place, never hidden and never the notice of a failed turn, shaped as a preview. A reply that calls tools counts with
	// the text it shows, also when that text opens the way a summary does. A session without such a reply is left out
	Replies map[string]string
}

// PickerRoot is where a conversation's first session was opened: its working directory and git repo root, as stored.
type PickerRoot struct {
	Directory, GitRoot string
}

// Workspace returns the workspace key of the conversation: its git repo root, else its working directory, each without the spaces around
// it, or an empty string when it has neither. InWorkspace and the workspace key of a Filter keep the sessions of one such key.
func (r PickerRoot) Workspace() string {
	if root := strings.TrimSpace(r.GitRoot); root != "" {
		return root
	}
	return strings.TrimSpace(r.Directory)
}

// PickerSegment is what the session picker shows of a session: the preview of its first prompt, empty when it has none, its git branch,
// whether it is pinned, and how recently it was active by the rule of LastActive, the zero time when no time is trusted.
type PickerSegment struct {
	Preview, Branch string
	Pinned          bool
	Active          time.Time
}

// LiveFacts is what the live listing reads of its sessions in one read.
type LiveFacts struct {
	// Rows has the record of each session the store has, by id, with its runtime revision and generation
	Rows map[string]*sessionsv1.Session
	// Ended has, by session id, when the session that the session's local receipt names now ended, for each such session that ended
	Ended map[string]time.Time
	// Pending has, by session id, the queued, started and unknown admissions of the session, in the order they were admitted
	Pending map[string][]*sessionsv1.Admission
}
