// The tools of memory: the memory tool, with which the model saves to the built-in notes of its profile, every change of one file in one
// batch of operations, behind the gate of memory that asks the user or holds the change for them where the profile asks first or an
// unattended review would delete, counting the calls of each session toward its reviews. And the tools of the outside services
package tools

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/memory"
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
		Summary: func(args map[string]any, content string, _, _ int) string {
			return fmt.Sprintf("[%s] %s on %s", Name, tools.SummaryText(args, "action", "?"), tools.SummaryText(args, "target", "?")) +
				tools.SummaryFailure(content)
		},
	}}
}

// A call of the memory tool or of skill_manage starts again what the reviews of its session wait for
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
	if under, reviewing := n.reviews.Of(call.SessionID); reviewing {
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
	gated, err := n.memory.Host().Gate(ctx, cfg, call.Env, session, target, ops)
	switch {
	case err != nil:
		return failed(err)
	case gated.Held != nil:
		return outcome{reply: Reply{"success": true, "staged": true, "pending_id": gated.Held.ID, "message": gated.Message},
			shown: "The change waits for you on the Memory screen."}
	case gated.Refused != "":
		return outcome{reply: refused(tools.BoundError(gated.Refused)), shown: gated.Message}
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

func fileName(store *memory.Store, target string) string {
	return filepath.Base(store.Path(target))
}
