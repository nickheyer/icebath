// The tools of memory: the memory tool, with which the model saves to the built-in notes of its profile, every change of one file in one
// batch of operations, held for the user where the profile asks first or an unattended review would delete, counting the calls of each
// session toward its reviews. And the tools of the outside services
package tools

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	review "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Name of the memory tool
const Name = "memory"

// Failures of making room a turn may meet before the tool tells the model to stop
const failuresPerTurn = 3

type notes struct {
	memory  *memory.Registry
	reviews *review.Reviews
	mu      sync.Mutex
	// Failures of making room in the current turn of each session
	failures map[string]int
}

func Register(registry *tools.Registry, host *memory.Registry, reviews *review.Reviews) {
	registry.Register(&notes{memory: host, reviews: reviews, failures: map[string]int{}})
	registry.Register(&services{memory: host, profiles: map[string]bool{}})
}

func (n *notes) Tools() []tools.Def {
	return []tools.Def{{
		Name: Name, Toolset: memory.Toolset, Title: "Memory", About: "Save what to remember across sessions", Group: memory.Group,
		Icon: tools.IconRecord, Subject: "target", Schema: schema([]string{memory.Notes, memory.User}),
		Dynamic: func(env *tools.Env) map[string]any {
			if on := memory.StoreOf(env.Config).On(); len(on) > 0 {
				return schema(on)
			}
			return nil
		},
		Check:   func(env *tools.Env) bool { return len(memory.StoreOf(env.Config).On()) > 0 },
		Lacks:   func(*tools.Env) string { return "Notes and About you are both off in the memory settings." },
		Handler: n.handle,
		Effect:  tools.Mutates,
		Search:  tools.Listed,
		// The agent's own notes
		Housekeeping: true,
	}}
}

// Counts each call toward the reviews of its session
func (n *notes) Dispatched(call *tools.Call) {
	n.reviews.Called(call.SessionID, call.Name)
}

// Forgets the failures of the turn that ended
func (n *notes) Ended(_ *tools.Env, session string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.failures, session)
}

// What a call of the memory tool came to: the reply the model reads, what the user is shown in its place, and whether it failed at
// making room or at picking an entry
type outcome struct {
	reply         Reply
	shown         string
	consolidating bool
}

// Runs one call of the memory tool, the user shown what became of it in their words while the model reads the reply
func (n *notes) handle(ctx context.Context, call *tools.Call) string {
	o := n.run(ctx, call)
	call.Display = o.shown
	n.mu.Lock()
	defer n.mu.Unlock()
	if !o.consolidating {
		if o.reply.OK() {
			delete(n.failures, call.SessionID)
		}
		return o.reply.JSON()
	}
	n.failures[call.SessionID]++
	if failed := n.failures[call.SessionID]; failed > failuresPerTurn {
		call.Display = "Making room in memory failed too often this turn, so memory was not changed."
		return Reply{"success": false, "done": true, "error": fmt.Sprintf("Making room in memory failed %d times this turn. Stop calling "+
			"the memory tool, leave memory unchanged and continue with your reply to the user. The fact can be saved in a later turn.", failed)}.JSON()
	}
	return o.reply.JSON()
}

func (n *notes) run(ctx context.Context, call *tools.Call) outcome {
	cfg := call.Env.Config
	store := memory.StoreOf(cfg)
	// A review writes for the session it reviews, whose turn it is not
	session := call.SessionID
	under, reviewing := n.reviews.Of(call.SessionID)
	if reviewing {
		session = under.Session
	}
	target, ops, refusal := parse(store, call.Args)
	if refusal != "" {
		shown := "Not saved because the change was incomplete."
		if named, _ := call.Args["target"].(string); (named == memory.Notes || named == memory.User) && !store.Enabled(named) {
			shown = memory.Title(named) + " is off in the memory settings, so nothing was saved."
		}
		return outcome{reply: refused(refusal), shown: shown}
	}
	resolved, err := store.Resolve(ctx, target, ops)
	if err != nil {
		return failed(err)
	}
	if !resolved.OK() {
		return outcome{reply: explain(store, target, resolved), shown: told(resolved), consolidating: resolved.Consolidating()}
	}
	for i := range ops {
		ops[i].Pinned = resolved.Picked[i]
	}
	if reviewing && !under.Attended && destructive(ops) {
		return n.stage(ctx, cfg, target, ops, session, memory.OriginReview, "A review nobody asked for may not change or remove entries, so "+
			"the change waits for the user on the Memory screen.")
	}
	if cfg.GetBool(memoryconfig.WriteApproval) {
		// Nobody watches the turn of a review, so its writes wait for the user on the Memory screen
		if reviewing {
			return n.stage(ctx, cfg, target, ops, session, memory.OriginReview, "Memory writes need approval, so this one waits for the user "+
				"on the Memory screen.")
		}
		if o, held := n.gate(ctx, call, target, ops); held {
			return o
		}
	}
	result, err := store.Apply(ctx, target, ops)
	if err != nil {
		return failed(err)
	}
	if !result.OK() {
		return outcome{reply: explain(store, target, result), shown: told(result), consolidating: result.Consolidating()}
	}
	n.memory.Host().Mirror(ctx, cfg, session, target, ops)
	return outcome{reply: success(target, result), shown: told(result)}
}

// What a call that could not reach the store came to
func failed(err error) outcome {
	return outcome{reply: refused(tools.BoundError(err.Error())), shown: "Not saved. " + strs.Full(err.Error())}
}

// The target and the operations of the call, or why it can't write
func parse(store *memory.Store, args map[string]any) (string, []memory.Op, string) {
	target, _ := args["target"].(string)
	switch target {
	case memory.Notes, memory.User:
	case "":
		return "", nil, "target is required: 'memory' or 'user'. Nothing was written."
	default:
		return "", nil, tools.BoundError(fmt.Sprintf("There is no target '%s'. Use 'memory' or 'user'. Nothing was written.", target))
	}
	if !store.Enabled(target) {
		return "", nil, fmt.Sprintf("Writes to %s are off in the memory settings. Nothing was written.", fileName(store, target))
	}
	list, _ := args["operations"].([]any)
	if len(list) == 0 {
		return "", nil, "operations is required: a list of {action, content, old_text} changes, with one item for a single change. Nothing " +
			"was written."
	}
	ops := make([]memory.Op, 0, len(list))
	for i, item := range list {
		fields, ok := item.(map[string]any)
		if !ok {
			return "", nil, fmt.Sprintf("Operation %d is not an object of action, content and old_text. Nothing was written.", i+1)
		}
		if named, ok := fields["target"]; ok && named != nil && named != target {
			return "", nil, fmt.Sprintf("Operation %d has another target. One call writes one store, so make a call for each. Nothing was "+
				"written.", i+1)
		}
		ops = append(ops, memory.Op{Action: text(fields["action"]), Content: text(fields["content"]), Old: text(fields["old_text"])})
	}
	return target, ops, ""
}

func text(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case nil:
		return ""
	}
	return fmt.Sprint(value)
}

func destructive(ops []memory.Op) bool {
	for _, op := range ops {
		if op.Destructive() {
			return true
		}
	}
	return false
}

// Asks the user to allow the write, showing each change as it would be made. Where nobody answers, holds it for them. held says the write
// must not go ahead, the outcome saying why
func (n *notes) gate(ctx context.Context, call *tools.Call, target string, ops []memory.Op) (outcome, bool) {
	cfg := call.Env.Config
	title := memory.Title(target)
	if call.Env.Gate == nil {
		return n.stage(ctx, cfg, target, ops, call.SessionID, memory.OriginAgent, "Memory writes need approval, so this one waits for the user "+
			"on the Memory screen."), true
	}
	err := call.Env.Gate(ctx, tools.Gate{Key: "memory write", Description: "save to " + title, Target: changes(target, ops),
		Unanswered: "Nobody answered, so the write waits for the user on the Memory screen."})
	if err == nil {
		return outcome{}, false
	}
	refusal, ok := errors.AsType[*tools.Refusal](err)
	if ok && (refusal.Outcome == "blocked" || refusal.Outcome == "timeout") {
		return n.stage(ctx, cfg, target, ops, call.SessionID, memory.OriginAgent, refusal.Message), true
	}
	shown := "Not saved."
	if ok && refusal.Summary != "" {
		shown += " " + strs.Full(refusal.Summary)
	}
	return outcome{reply: refused(tools.BoundError(err.Error())), shown: shown}, true
}

// The changes of the write as the user reads them before they allow it
func changes(target string, ops []memory.Op) string {
	lines := []string{memory.Title(target) + ":"}
	for _, op := range ops {
		before, after := op.Change()
		switch {
		case before == "":
			lines = append(lines, "Add “"+after+"”")
		case after == "":
			lines = append(lines, "Remove “"+before+"”")
		default:
			lines = append(lines, "Change “"+before+"”", "to “"+after+"”")
		}
	}
	return strings.Join(lines, "\n")
}

// Holds the write for the user, each destructive op pinned to the whole entry it picked
func (n *notes) stage(ctx context.Context, cfg *config.Config, target string, ops []memory.Op, session, origin, message string) outcome {
	staged, err := n.memory.Host().Hold(ctx, cfg, memory.Staged{Target: target, Ops: ops, Session: session, Origin: origin}, message)
	if err != nil {
		return outcome{reply: refused(tools.BoundError("The write could not be held for the user: " + err.Error())),
			shown: "The change could not be held for you. " + strs.Full(err.Error())}
	}
	return outcome{reply: Reply{"success": true, "staged": true, "pending_id": staged.ID, "message": message},
		shown: "The change waits for you on the Memory screen."}
}

func fileName(store *memory.Store, target string) string {
	return filepath.Base(store.Path(target))
}
