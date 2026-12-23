package sessions

import (
	"context"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Listing provides session queries for listings, counts, pickers, and rosters, along with view-scoped and empty-session deletions.
type Listing interface {
	// Count returns the number of sessions matching filter under List rules (ignoring limit and offset).
	Count(ctx context.Context, filter *sessionsv1.Filter) (int, error)
	// AtLeast reports whether profile (or all profiles if empty) has at least n sessions, including archived and hidden ones.
	AtLeast(ctx context.Context, profile string, n int) (bool, error)
	// BySource returns counts of sessions matching filter, grouped by source.
	BySource(ctx context.Context, filter *sessionsv1.Filter) (map[string]int, error)
	// Statuses maps each non-empty session ID to its TurnStatus based on its last stored message of any visibility (StatusEmpty if none
	// or missing).
	Statuses(ctx context.Context, ids []string) (map[string]string, error)
	// Descendants lists id and all continuation descendants (excluding branches, subagents, forks, and spawned sessions), starting with id.
	Descendants(ctx context.Context, id string) ([]Edge, error)
	// Targets lists all session IDs that Delete(id) would remove: the session's conversation IDs followed by its subagent conversations,
	// each in ID order.
	Targets(ctx context.Context, id string) ([]string, error)
	// EmptyCandidate reports whether id has no title, no messages, and no child sessions.
	EmptyCandidate(ctx context.Context, id string) (bool, error)
	// ByID lists conversations matching filter with session IDs matching text (exact match, then prefix, then substring, sorted newest
	// active first per group), projected to their tips. Limit defaults to 20.
	ByID(ctx context.Context, text string, filter *sessionsv1.Filter) ([]*sessionsv1.Session, error)
	// LastActive returns the latest trusted timestamp among the session's activity time and newest stored message (falling back to
	// trusted start time, or zero if none).
	LastActive(ctx context.Context, id string) (time.Time, error)
	// Recent lists recently active non-archived, non-hidden, non-subagent conversations within ask.Bounded limits, projected to their
	// active tips with Preview and Read populated. Fails with *RecentTimeout if ask.Timeout expires.
	Recent(ctx context.Context, ask RecentAsk) ([]*sessionsv1.Session, error)
	// Routed lists the latest-started sessions per chat key in profile (or all profiles if empty), ordered by LastActive descending.
	// Optional platform and active filters apply after selecting the newest sessions per key.
	Routed(ctx context.Context, profile, platform string, active bool) ([]*sessionsv1.Session, error)
	// Roster returns the session roster entries matching ask in a single read.
	Roster(ctx context.Context, ask RosterAsk) (Roster, error)
	// LiveFacts reads live session metadata and pending admissions for ids in a single read.
	LiveFacts(ctx context.Context, ids []string) (LiveFacts, error)
	// FirstStarted returns the earliest start time among sessions in profile (or all profiles if empty), or zero if none exist.
	FirstStarted(ctx context.Context, profile string) (time.Time, error)
	// Longest returns the session ID in profile (or all profiles if empty) with the most stored messages of any visibility, or empty if
	// none exist.
	Longest(ctx context.Context, profile string) (string, error)
	// InWorkspace filters ids (preserving order) to sessions with git repo root equal to workspace, or directory within workspace when no
	// repo root is set.
	InWorkspace(ctx context.Context, ids []string, workspace string) ([]string, error)
	// Picker reads root locations, segment metadata, and latest visible assistant replies for the given IDs in a single read.
	Picker(ctx context.Context, roots, segments, replies []string) (PickerFacts, error)
	// SubagentSessions lists session IDs for subagent, ordered newest started first (then greatest ID).
	SubagentSessions(ctx context.Context, subagent string) ([]string, error)
	// Unbound lists up to limit candidate sessions for user on chat app source in profile (most recently active, then latest started)
	// that are not bound to a topic, active route, or ended for compression.
	Unbound(ctx context.Context, profile, source, user string, limit int) ([]*sessionsv1.Session, error)

	// DeleteChecked deletes id only if Targets matches check.Targets and message marks match check.Seen. When check.Guarded is true,
	// returns fault.WriteGuarded if any target has an active turn lease or summary lock. Returns deleted IDs.
	DeleteChecked(ctx context.Context, id string, check DeleteCheck) ([]string, error)
	// DeleteIfEmpty deletes id if it is a standalone empty session (no title, messages, children, active owner, turn lease, or summary
	// lock) and returns the deleted ID.
	DeleteIfEmpty(ctx context.Context, id string) ([]string, error)
}

// Turn status values derived from the last stored message of a session.
const (
	// StatusEmpty indicates the session has no stored messages.
	StatusEmpty = "empty"
	// StatusComplete indicates the turn finished with a reply.
	StatusComplete = "complete"
	// StatusInterrupted indicates the turn stopped before completion (last message is from user, tool, tool-calling assistant, or
	// interrupted finish).
	StatusInterrupted = "interrupted"
	// StatusError indicates the turn ended with an error finish reason.
	StatusError = "error"
)

// ErrorFinishes lists finish_reason values that map to StatusError.
var ErrorFinishes = []string{"error", "agent_error", "content_filter"}

// TurnStatus computes the turn status from the last stored message's role, tool-call flag, and finish reason.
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

// Edge represents a session node in a continuation walk, with its parent ID and start time.
type Edge struct {
	Session, Parent string
	Started         time.Time
}

// DeleteCheck specifies optimistic concurrency checks for DeleteChecked.
type DeleteCheck struct {
	// Targets lists expected target IDs (empty skips this check).
	Targets []string
	// Seen maps session IDs to their previously observed TranscriptMark.
	Seen map[string]Seen
	// Guarded rejects deletion if any target has an active turn lease or summary lock.
	Guarded bool
}

// Seen captures a session's TranscriptMark (message count, highest ID, and edit revision).
type Seen struct {
	Count, Last, Revision int64
}

// Default and maximum bounds for Recent queries.
const (
	RecentLimit      = 20
	RecentTimeLimit  = 3 * time.Second
	RecentCandidates = 2048
	RecentLineage    = 8192
)

// RecentAsk configures a Recent query. Call Bounded to apply defaults and limits.
type RecentAsk struct {
	// Profile filters to one profile (all profiles if empty).
	Profile string
	// Limit caps returned conversations (0 defaults to RecentLimit, negative clamps to 1).
	Limit int
	// Exclude lists session sources to omit.
	Exclude []string
	// Timeout caps query duration (0 defaults to RecentTimeLimit, negative fails immediately with *RecentTimeout).
	Timeout time.Duration
	// Candidates caps recent candidate sessions scanned (default max(128, Limit*8), clamped to [Limit, RecentCandidates]).
	Candidates int
	// Lineage caps sessions traversed to find tips (default Candidates*8, clamped to [Candidates, RecentLineage]).
	Lineage int
}

// Bounded returns a copy of RecentAsk with defaults and limits applied idempotently.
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

// RecentTimeout is returned when a Recent query exceeds its timeout. It matches fault.ErrTransient.
type RecentTimeout struct {
	Timeout time.Duration
}

func (e *RecentTimeout) Error() string {
	return "Listing recent sessions took longer than " + max(e.Timeout, 0).String() + " and was stopped. Try again or narrow the filter."
}

// Is reports whether target is fault.ErrTransient or a parent kind.
func (e *RecentTimeout) Is(target error) bool { return fault.ErrTransient.Is(target) }

// Cause returns fault.CauseUnknown.
func (e *RecentTimeout) Cause() fault.Cause { return fault.CauseUnknown }

// Unwrap returns a Connect deadline-exceeded error.
func (e *RecentTimeout) Unwrap() error {
	return connect.NewError(connect.CodeDeadlineExceeded, e.Error())
}

// RosterAsk configures a Roster query.
type RosterAsk struct {
	// Profile filters to one profile (all profiles if empty).
	Profile string
	// User filters by owner (empty selects operator view across all owners).
	User string
	// Rule determines owner matching against User (nil requires exact equality).
	Rule *authority.OwnerRule
	// Workers lists worker sources excluded from Last and included in Worker.
	Workers []string
}

// Roster contains the session entries displayed in the bots roster.
type Roster struct {
	// Bot is the hidden Bot Session when unarchived and owned by User.
	Bot *RosterSession
	// Last is the newest local, non-archived, non-hidden, non-worker session owned by User.
	Last *RosterSession
	// Worker is the most recently active non-archived, non-hidden worker session across all owners.
	Worker *sessionsv1.Session
}

// RosterSession pairs a matched session with its compression tip, root title, and an 80-character preview of the tip's latest dialogue.
type RosterSession struct {
	Session, Tip *sessionsv1.Session
	RootTitle    string
	Preview      string
}

// PickerFacts contains root, segment, and reply metadata returned by Picker.
type PickerFacts struct {
	// Roots maps conversation root IDs to their opening workspace locations.
	Roots map[string]PickerRoot
	// Segments maps segment IDs to their picker column metadata.
	Segments map[string]PickerSegment
	// Replies maps session IDs to their newest visible non-error assistant reply preview.
	Replies map[string]string
}

// PickerRoot records the working directory and git repository root of a conversation's first session.
type PickerRoot struct {
	Directory, GitRoot string
}

// Workspace returns the trimmed git repo root, or the trimmed working directory if unset.
func (r PickerRoot) Workspace() string {
	if root := strings.TrimSpace(r.GitRoot); root != "" {
		return root
	}
	return strings.TrimSpace(r.Directory)
}

// PickerSegment contains picker display metadata for a session segment: prompt preview, git branch, pinned flag, and LastActive timestamp.
type PickerSegment struct {
	Preview, Branch string
	Pinned          bool
	Active          time.Time
}

// LiveFacts contains live session rows, ended timestamps, and pending admissions returned by LiveFacts.
type LiveFacts struct {
	// Rows maps session IDs to their records with runtime revision and generation.
	Rows map[string]*sessionsv1.Session
	// Ended maps session IDs to the end time of their active local receipt session.
	Ended map[string]time.Time
	// Pending maps session IDs to queued, started, and unknown admissions in admission order.
	Pending map[string][]*sessionsv1.Admission
}
