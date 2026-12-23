package approvals

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cast"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Context supplies session state and environment hooks for an approval decision.
type Context struct {
	// Session is the session ID used for prompt routing and session-scoped grants.
	Session string
	// Config is the active profile configuration.
	Config *config.Config
	// Source identifies the surface the turn came from, such as a client kind ("desktop", "tui"), "cron", or a messaging platform.
	Source string
	// Finite indicates a single-query run that exits after completion with no interactive prompt handler.
	Finite bool
	// Started identifies an automated turn trigger (one of the Started* constants), or empty for user-initiated turns.
	Started string
	// Launched indicates a single-query run spawned by an icebath turn rather than directly by a user.
	Launched bool
	// Asker identifies the user who initiated the turn, cleared if another sender joins.
	Asker Asker
	// Viewer indicates whether the user submitted the turn from an attached interactive client.
	Viewer bool
	// Viewing reports whether an interactive prompt-capable client is currently attached, or nil to use Viewer.
	Viewing func() bool
	// Aux is the auxiliary model client used by smart approval, or nil if unavailable.
	Aux *auxiliary.Client
	// Activity reports progress text while waiting for a prompt response, or nil.
	Activity func(text string)
	// Answer supplies automated prompt decisions ("once" or "deny") for non-interactive callers such as subagents.
	Answer func(target, description string) string
	// Fork identifies a detached background fork (such as a review or side question) that cannot prompt the user.
	Fork string
	// Lease links a background child task to its parent session for prompt delivery.
	Lease *Lease
	// Carried holds the saved shell state restored before the command (exported variables, functions, and aliases from earlier commands),
	// or nil when running in a fresh shell. Every approval floor treats this state as active before the command executes.
	Carried *shell.Carried
}

// Asker identifies the user and chat context that originated a turn.
type Asker struct{ ID, Name, Chat string }

// Automated turn triggers.
const (
	StartedWake       = "kanban_wake"
	StartedProcess    = "process_notification"
	StartedDelegation = "delegation_result"
)

// Human-readable labels for automated turn triggers used in refusal messages.
var starters = map[string]string{StartedWake: "a Kanban notification", StartedProcess: "a background process notification",
	StartedDelegation: "a background delegation result"}

// Authority records who may answer an approval prompt in chat contexts.
type Authority struct {
	RequesterID, RequesterName, ChatType string
	// Approvers lists authorized user IDs, ["*"] when any chat member may approve, or none when only the requester and admins may.
	Approvers []string
	// ApproversOnly restricts approval to configured approvers, excluding the requester.
	ApproversOnly bool
}

// Authority resolves the requester and configured approvers for prompts raised in this context. The approvers setting defaults to the
// wildcard (any chat member answers); a list without it narrows answers to the requester, the listed approvers and the chat's admins, and
// an empty list to the requester and the admins alone. A context with no configuration keeps the wildcard.
func (c Context) Authority() Authority {
	out := Authority{RequesterID: c.Asker.ID, RequesterName: c.Asker.Name, ChatType: c.Asker.Chat, Approvers: []string{"*"}}
	if c.Config != nil {
		out.Approvers = []string{}
		for _, id := range c.Config.GetStringSlice(approvalsconfig.Approvers) {
			if id = strings.TrimSpace(id); id != "" && !slices.Contains(out.Approvers, id) {
				out.Approvers = append(out.Approvers, id)
			}
		}
		out.ApproversOnly = c.Config.GetBool(approvalsconfig.ApproversOnly)
	}
	return out
}

// sameAnswerers reports whether two prompts share the same set of authorized approvers for coalescing.
func sameAnswerers(leader, follower Authority) bool {
	if leader.ApproversOnly != follower.ApproversOnly {
		return false
	}
	if slices.Contains(leader.Approvers, "*") && slices.Contains(follower.Approvers, "*") {
		return true
	}
	return leader.RequesterID == follower.RequesterID && slices.Equal(leader.Approvers, follower.Approvers)
}

// Unattended resolves an unattended policy setting to Allow, AskChannel, or Refuse (failing closed on unknown values).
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

// TimeoutNotice returns the formatted prompt timeout and a suggested longer duration (3x, capped at MaxWait).
func TimeoutNotice(cfg *config.Config) (waited string, suggested time.Duration) {
	limit := max(timeout(cfg), 0)
	return window(limit), min(limit*3, approvalsconfig.MaxWait)
}

// platform returns the context's source surface.
func (c Context) platform() string {
	return c.Source
}

// execAsk reports whether ICEBATH_EXEC_ASK is enabled in the profile environment.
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

// direct reports whether the person reaches the session directly, through a client of the server or a code editor. A turn they
// submit there skips code-execution prompts unless ICEBATH_EXEC_ASK is set.
func (c Context) direct() bool {
	return surface.IsDirect(c.platform())
}

// viewing reports whether the turn was submitted by an active interactive viewer.
func (c Context) viewing() bool {
	return c.Viewer && (c.Viewing == nil || c.Viewing())
}

// unattendedTurn reports whether icebath started this turn automatically.
func (c Context) unattendedTurn() bool {
	return c.Started != ""
}

// unanswerable reports whether the context is inherently non-interactive (single-query, cron, or unattended platform).
func (c Context) unanswerable() bool {
	return c.singleQuery() || c.cron() || c.unattendedPlatform()
}

// present reports whether an approval prompt can be answered in this context.
func (a *Approvals) present(c Context) bool {
	if c.singleQuery() || c.cron() || c.unattendedTurn() {
		return false
	}
	watched := a.watched(a.home(c))
	if c.unattendedPlatform() {
		return c.execAsk() && watched && !surface.IsBlind(c.platform())
	}
	return c.Answer != nil || watched || c.Lease != nil
}

// surface returns the approval hook surface of the context: a client of the server (or a code editor) when the person reaches the
// session directly, else the chat apps.
func (c Context) surface() string {
	if c.direct() {
		return hooks.SurfaceClient
	}
	return hooks.SurfaceChats
}

// unattended describes a non-interactive execution context and its block messaging.
type unattended struct {
	name, key, clause, scope, trust string
	// personAsked is true when a user invoked the command directly (e.g. -q) and only misses an interactive prompt channel.
	personAsked bool
}

// mode returns the configured policy for this unattended context.
func (u unattended) mode(cfg *config.Config) string {
	return Unattended(cfg, u.key)
}

// block formats a refusal message naming the context and the config key that permits it.
func (u unattended) block(subject, noun, advice string) string {
	return fmt.Sprintf("BLOCKED: %s but %s. %s To allow %s %s, set %s: approve in config.yaml.", subject, u.clause, advice, noun, u.scope, u.key)
}

// tail formats the trailing explanation for a blocked code-execution gate.
func (u unattended) tail() string {
	return fmt.Sprintf("%s. Use normal tools instead, or set %s: approve only if %s.", strs.Capital(u.clause), u.key, u.trust)
}

// unattended returns all applicable non-interactive contexts in priority order (single-query, then cron/platform/automated turn).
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
		out = append(out, unattended{name: "cron", key: approvalsconfig.CronMode, clause: "cron jobs run without a user present to approve them",
			scope: "in cron jobs", trust: "this cron profile is intentionally trusted"})
	case c.unattendedPlatform():
		out = append(out, unattended{name: "unattended", key: approvalsconfig.UnattendedMode,
			clause: fmt.Sprintf("this session runs on an unattended platform (%s) with no user present to approve it", c.platform()),
			scope:  "on unattended platforms", trust: "sessions on this surface are intentionally trusted"})
	case c.unattendedTurn():
		out = append(out, unattended{name: "unattended", key: approvalsconfig.UnattendedMode,
			clause: fmt.Sprintf("this turn was started by %s, not by a user present to approve it", cmp.Or(starters[c.Started], "icebath itself")),
			scope:  "in unattended turns", trust: "automated turns on this profile are intentionally trusted"})
	}
	return out
}

// unattendedScan filters applicable unattended contexts and returns the first denying context and first channel-delegating context.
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

// channelAlone returns the first unattended context when all applicable unattended contexts delegate to the approval channel.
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
