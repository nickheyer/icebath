package approvals

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cast"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Session a decision is for, and what it can reach
type Context struct {
	// Session the answers are remembered for and the prompts shown in
	Session string
	// Settings of its profile
	Config *config.Config
	// Surface the session came from, such as "tui", "cron" or a messaging platform
	Source string
	// The turn's client waits for it alone and leaves once it ends, as a query run of the command line: nobody answers its prompts
	Finite bool
	// A turn icebath started itself rather than a person, such as one a background process's notice started: one of the Started values,
	// empty for a person's turn. A person's message joining the turn clears it
	Started string
	// The single-question run was started by an icebath turn, such as a command of the terminal tool, a background process or a subagent,
	// not by a person who typed it
	Launched bool
	// The person whose message started the turn, empty once another sender's message joined it
	Asker Asker
	// The turn is one a window's user submitted while a window that can answer prompts is attached
	Viewer bool
	// Whether a window that can answer prompts is attached now, nil where the caller cannot tell, which leaves Viewer as it was set
	Viewing func() bool
	// Helper models of the session, which the smart reviewer runs on. nil where there are none
	Aux *auxiliary.Client
	// Says what the session is doing while a prompt waits, nil for nothing
	Activity func(text string)
	// Answers the prompts of the session in place of a user, once or deny, for a session nobody is asked in such as a subagent's. nil asks
	// the user
	Answer func(target, description string) string
	// A detached fork of the session nobody watches, such as a background review or a side question: what it is, empty for none
	Fork string
	// The background child whose prompt this is, held while it runs, nil for the session's own turns
	Lease *Lease
}

// Person whose message started a turn: their ID and name as the chat knows them, and the type of chat, such as dm, group or channel, which
// picks who administers it
type Asker struct{ ID, Name, Chat string }

// What started a turn icebath started itself: a Kanban notice waking its subscriber, a background process's notice, an async delegation's
// result
const (
	StartedWake       = "kanban_wake"
	StartedProcess    = "process_notification"
	StartedDelegation = "delegation_result"
)

// What each starter is, as a refusal names it
var starters = map[string]string{StartedWake: "a Kanban notification", StartedProcess: "a background process notification",
	StartedDelegation: "a background delegation's result"}

// Who may answer a prompt in a chat, pinned when it is raised: the person who asked, the approvers, and whether only the approvers may
type Authority struct {
	RequesterID, RequesterName, ChatType string
	// User IDs that may answer, "*" alone for anyone the chat admits when the profile names none
	Approvers []string
	// Only the approvers may answer, not the person who asked
	ApproversOnly bool
}

// Who may answer a prompt raised now: the person whose message started the turn, the approvers of the profile, anyone the chat admits when
// it names none, and whether only they may
func (c Context) Authority() Authority {
	out := Authority{RequesterID: c.Asker.ID, RequesterName: c.Asker.Name, ChatType: c.Asker.Chat}
	if c.Config != nil {
		for _, id := range c.Config.GetStringSlice(approvalsconfig.Approvers) {
			if id = strings.TrimSpace(id); id != "" && !slices.Contains(out.Approvers, id) {
				out.Approvers = append(out.Approvers, id)
			}
		}
		out.ApproversOnly = c.Config.GetBool(approvalsconfig.ApproversOnly)
	}
	if len(out.Approvers) == 0 {
		out.Approvers = []string{"*"}
	}
	return out
}

// Whether an answer to the leader may answer the follower too: the same people may give it, anyone the chat admits for both, or the same
// person who asked and the same approvers. Otherwise another person's answer would decide a prompt without its own asker's say
func sameAnswerers(leader, follower Authority) bool {
	if leader.ApproversOnly != follower.ApproversOnly {
		return false
	}
	if slices.Contains(leader.Approvers, "*") && slices.Contains(follower.Approvers, "*") {
		return true
	}
	return leader.RequesterID == follower.RequesterID && slices.Equal(leader.Approvers, follower.Approvers)
}

// What an unattended mode setting decides, as written in any case and spacing: approve for approve, off, allow and yes, the channel of
// approvals for channel, and deny for anything else, a typo or a true or false among them, so no setting nobody meant lets a command through
func Unattended(cfg *config.Config, key string) string {
	if cfg == nil {
		return approvalsconfig.Refuse
	}
	switch strings.ToLower(strings.TrimSpace(cast.ToString(cfg.Get(key)))) {
	case "approve", "off", "allow", "yes":
		return approvalsconfig.Allow
	case approvalsconfig.AskChannel:
		return approvalsconfig.AskChannel
	}
	return approvalsconfig.Refuse
}

// How long a prompt waited before it ran out of time, in words, and the longer wait to suggest: three times as long, within what the
// Timeout setting takes
func TimeoutNotice(cfg *config.Config) (waited string, suggested time.Duration) {
	limit := max(timeout(cfg), 0)
	return window(limit), min(limit*3, approvalsconfig.MaxWait)
}

// Surfaces where a window to show a prompt in still means nobody answers it
var blindPlatforms = strs.Set("webhook", "msgraph_webhook")

// Surfaces where the user drives the session directly on this machine. Code that the agent runs there does not need an approval when the
// user submitted the turn and ICEBATH_EXEC_ASK is not set
var localSurfaces = strs.Set("", "tui", "cli", "local", "desktop", "acp")

// Surface the session runs on: its own source, never what the server's environment says, which another window's session shares
func (c Context) platform() string {
	return c.Source
}

// Whether the session's profile asks to be asked even where nothing else would, as ICEBATH_EXEC_ASK in its own environment says
func (c Context) execAsk() bool {
	return c.Config != nil && config.Yes(c.Config.Getenv("ICEBATH_EXEC_ASK"))
}

func (c Context) singleQuery() bool {
	return c.Finite
}

func (c Context) cron() bool {
	return tools.Scheduled(c.Source)
}

func (c Context) unattendedPlatform() bool {
	return tools.Unattended(c.platform())
}

// Whether the turn is one a window's user submitted and a window that can answer prompts is still attached
func (c Context) viewing() bool {
	return c.Viewer && (c.Viewing == nil || c.Viewing())
}

// Whether icebath started the turn itself, so nobody is known to wait on its prompts
func (c Context) unattendedTurn() bool {
	return c.Started != ""
}

// Whether no user can answer a prompt of the session: a one-shot run, a scheduled job, a surface nobody answers
func (c Context) unanswerable() bool {
	return c.singleQuery() || c.cron() || c.unattendedPlatform()
}

// Whether someone can be asked: a window shows the session's prompts and it is no one-shot run, scheduled job or turn icebath started.
// On a surface nobody answers only when ICEBATH_EXEC_ASK says to ask anyway and the surface can show prompts. What answers in place of a
// user answers only where no such context decides first, as the modes of those contexts govern a subagent's commands there too. A
// background child's prompt is asked where its session's prompts are shown, and refused at once when nothing shows them
func (a *Approvals) present(c Context) bool {
	if c.singleQuery() || c.cron() || c.unattendedTurn() {
		return false
	}
	watched := a.watched(a.home(c))
	if c.unattendedPlatform() {
		return c.execAsk() && watched && !blindPlatforms[c.platform()]
	}
	return c.Answer != nil || watched || c.Lease != nil
}

// Surface a prompt of the session is asked on as the approval hooks name it: cli where the user works on this machine, gateway elsewhere
func (c Context) surface() string {
	if localSurfaces[c.platform()] {
		return "cli"
	}
	return "gateway"
}

// A context where nobody watches, and how its block messages name it
type unattended struct {
	name, key, clause, scope, trust string
	// A person typed the turn's request and only cannot answer a prompt, as in a single-question run they started. icebath started every
	// other context's turn, so only those refuse a remote repository write nobody asked for
	personAsked bool
}

// What the context's mode setting decides: approvalsconfig.Allow, AskChannel or Refuse
func (u unattended) mode(cfg *config.Config) string {
	return Unattended(cfg, u.key)
}

// BLOCKED sentence naming the context and the setting that would allow it
func (u unattended) block(subject, noun, advice string) string {
	return fmt.Sprintf("BLOCKED: %s but %s. %s To allow %s %s, set %s: approve in config.yaml.", subject, u.clause, advice, noun, u.scope, u.key)
}

// Sentence after a refused script naming the context and the setting that would let it run
func (u unattended) tail() string {
	return fmt.Sprintf("%s. Use normal tools instead, or set %s: approve only if %s.", strs.Capital(u.clause), u.key, u.trust)
}

// Contexts where nobody watches that apply: a one-shot run first, then a scheduled job, else a surface nobody answers, else a turn icebath
// started. Any of them that denies refuses, whatever the order; the order only picks the one a refusal names
func (c Context) unattended() []unattended {
	var out []unattended
	if c.singleQuery() {
		if c.Launched {
			out = append(out, unattended{name: "single_query", key: approvalsconfig.SingleQueryMode,
				clause: "this single-query run was started by an icebath turn, not by a user present to approve it", scope: "in single-query mode",
				trust: "this single-query run is intentionally trusted"})
		} else {
			out = append(out, unattended{name: "single_query", key: approvalsconfig.SingleQueryMode,
				clause: "single-query mode (-q) runs without a user present to approve it", scope: "in single-query mode",
				trust: "this single-query run is intentionally trusted", personAsked: true})
		}
	}
	switch {
	case c.cron():
		out = append(out, unattended{name: "cron", key: approvalsconfig.CronMode, clause: "cron jobs run without a user present to approve it",
			scope: "in cron jobs", trust: "this cron profile is intentionally trusted"})
	case c.unattendedPlatform():
		out = append(out, unattended{name: "unattended", key: approvalsconfig.UnattendedMode,
			clause: fmt.Sprintf("this session runs on an unattended platform (%s) with no user present to approve it", c.platform()),
			scope:  "on unattended platforms", trust: "sessions on this surface are intentionally trusted"})
	case c.unattendedTurn():
		out = append(out, unattended{name: "unattended", key: approvalsconfig.UnattendedMode,
			clause: fmt.Sprintf("this turn was started by %s, not by a user present to approve it", cmp.Or(starters[c.Started], "icebath itself")),
			scope:  "in unattended turns", trust: "turns icebath starts on this profile are intentionally trusted"})
	}
	return out
}

// The contexts nobody watches that apply, those only keeps when only is not nil, the first whose mode denies, and the first whose mode asks
// the channel of approvals. A deny decides whatever comes before it: an approve never waives it
func (c Context) unattendedScan(only func(unattended) bool) (contexts []unattended, deny, channel *unattended) {
	for _, u := range c.unattended() {
		if only == nil || only(u) {
			contexts = append(contexts, u)
		}
	}
	for i := range contexts {
		switch contexts[i].mode(c.Config) {
		case approvalsconfig.Refuse:
			if deny == nil {
				deny = &contexts[i]
			}
		case approvalsconfig.AskChannel:
			if channel == nil {
				channel = &contexts[i]
			}
		}
	}
	return contexts, deny, channel
}

// The context nobody watches whose mode asks the channel of approvals, when every such context of the session has it asked: nil when
// there is none, or when one of them denies or approves on its own
func (c Context) channelAlone() *unattended {
	contexts := c.unattended()
	if len(contexts) == 0 {
		return nil
	}
	for _, u := range contexts {
		if u.mode(c.Config) != approvalsconfig.AskChannel {
			return nil
		}
	}
	return &contexts[0]
}
