// Package tools implements the built-in memory tool and registers external memory service tools.
package tools

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/memory"
	review "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/notes/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Name is the built-in memory tool name.
const Name = "memory"

// Maximum consolidation failures allowed per turn before stopping further calls.
const failuresPerTurn = 3

type notes struct {
	memory  *memory.Registry
	reviews *review.Reviews
	mu      sync.Mutex
	// Consolidation failures in the current turn, keyed by session ID.
	failures map[string]int
}

func Register(registry *tools.Registry, host *memory.Registry, reviews *review.Reviews) {
	registry.Register(&notes{memory: host, reviews: reviews, failures: map[string]int{}})
	registry.Register(&services{memory: host, profiles: map[string]bool{}})
}

func (n *notes) Tools() []tools.Def {
	return []tools.Def{{
		Name: Name, Toolset: memory.Toolset, Title: "Memory", About: "Save facts to remember across sessions", Group: memory.Group,
		Icon: tools.IconRecord, Subject: "target", Schema: schema([]string{memory.Notes, memory.User}), Returns: returns(),
		Dynamic: func(env *tools.Env) map[string]any {
			if on := n.memory.StoreOf(env.Config).On(); len(on) > 0 {
				return schema(on)
			}
			return nil
		},
		Check: func(env *tools.Env) bool {
			return !memory.Hosted(env.Config) && len(n.memory.StoreOf(env.Config).On()) > 0
		},
		Lacks: func(env *tools.Env) string {
			if memory.Hosted(env.Config) {
				return memory.HostedRefusal
			}
			return "Notes and About you are both disabled in memory settings."
		},
		// The handler answers a missing target or operations list itself, saying what each must hold and that nothing was written.
		Guides:  []string{"target", "operations"},
		Handler: n.handle,
		Effect:  tools.Mutates,
		Search:  tools.Listed,
		// Agent's persistent notes.
		Housekeeping: true,
		// A change can wait for the user to approve it, so the handler reports when the change starts.
		Starts: true,
		Summary: func(args map[string]any, content string, _, _ int) string {
			return fmt.Sprintf("[%s] %s on %s", Name, tools.SummaryText(args, "action", "?"), tools.SummaryText(args, "target", "?")) +
				tools.SummaryFailure(content)
		},
	}}
}

// Dispatched notifies the review tracker when memory or skill_manage runs.
func (n *notes) Dispatched(_ context.Context, call *tools.Call) {
	n.reviews.Called(call.SessionID, call.Name)
}

// Ended clears per-turn failure counts when the turn ends.
func (n *notes) Ended(_ *tools.Env, session string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.failures, session)
}

// outcome stores the model reply, user-facing display text, and whether the error was a consolidation failure.
type outcome struct {
	reply         Reply
	shown         string
	consolidating bool
}

// handle runs a memory tool call and tracks repeated consolidation failures per turn.
func (n *notes) handle(ctx context.Context, call *tools.Call) string {
	if memory.Hosted(call.Env.Config) {
		call.Display = memory.HostedRefusal
		return Reply{"success": false, "error": memory.HostedRefusal}.JSON()
	}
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
	store := n.memory.StoreOf(cfg)
	// Reviews write to the reviewed session rather than the review runner session.
	session := call.SessionID
	if under, reviewing := n.reviews.Of(call.SessionID); reviewing {
		session = under.Session
	}
	target, ops, refusal := parse(store, call.Args)
	if refusal != "" {
		shown := "Not saved because the request was incomplete."
		if named, _ := call.Args["target"].(string); (named == memory.Notes || named == memory.User) && !store.Enabled(named) {
			shown = memory.Title(named) + " is disabled in memory settings, so nothing was saved."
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
			shown: "Waiting for approval in /memory pending."}
	case gated.Refused != "":
		return outcome{reply: refused(tools.BoundError(gated.Refused)), shown: gated.Message}
	}
	call.Starting(ctx)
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

// failed builds an outcome for a store access error.
func failed(err error) outcome {
	return outcome{reply: refused(tools.BoundError(err.Error())), shown: "Not saved. " + strs.Full(err.Error())}
}

// parse validates and extracts the target store and operations from call arguments.
func parse(store *memory.Store, args map[string]any) (string, []memory.Op, string) {
	target, _ := args["target"].(string)
	switch target {
	case memory.Notes, memory.User:
	case "":
		return "", nil, "target is required: 'memory' or 'user'. Nothing was written."
	default:
		return "", nil, tools.BoundError(fmt.Sprintf("Unknown target '%s'. Use 'memory' or 'user'. Nothing was written.", target))
	}
	if !store.Enabled(target) {
		return "", nil, fmt.Sprintf("Writes to %s are disabled in memory settings. Nothing was written.", fileName(store, target))
	}
	list, _ := args["operations"].([]any)
	if len(list) == 0 {
		return "", nil, "operations is required: a list of {action, content, old_text} operations. Nothing was written."
	}
	ops := make([]memory.Op, 0, len(list))
	for i, item := range list {
		fields, ok := item.(map[string]any)
		if !ok {
			return "", nil, fmt.Sprintf("Operation %d must be an object with action, content, and old_text. Nothing was written.", i+1)
		}
		if named, ok := fields["target"]; ok && named != nil && named != target {
			return "", nil, fmt.Sprintf("Operation %d specifies a different target. All operations in a call must use the same target. "+
				"Nothing was written.", i+1)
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
