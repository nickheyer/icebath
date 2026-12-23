package server

import (
	"context"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// editPolicies are the edit approval policies a session can be given: confirm every edit, confirm edits outside the session's
// writable folders, or confirm none for the rest of the session.
var editPolicies = []string{toolsconfig.EditsAsk, toolsconfig.EditsWorkspace, toolsconfig.EditsSession}

// editReceiptsKept is how many answers to keyed edit policy changes a run remembers.
const editReceiptsKept = 64

// policyEdits serializes the edit approval policy changes of one session and remembers what keyed changes answered.
type policyEdits struct {
	mu sync.Mutex
	// Answers to the last keyed changes, oldest first, guarded by mu.
	receipts []editReceipt
}

// editReceipt is the answer a keyed change gave.
type editReceipt struct {
	key    string
	answer *agentv1.SetEditsResponse
}

// answered returns a copy of the answer the change with key gave, marked as replayed, or nil when no change carried key. Requires mu.
func (p *policyEdits) answered(key string) *agentv1.SetEditsResponse {
	at := slices.IndexFunc(p.receipts, func(receipt editReceipt) bool { return receipt.key == key })
	if at < 0 {
		return nil
	}
	answer := proto.CloneOf(p.receipts[at].answer)
	answer.Replayed = true
	return answer
}

// keep remembers the answer the change with key gave, forgetting the oldest beyond editReceiptsKept. Requires mu.
func (p *policyEdits) keep(key string, answer *agentv1.SetEditsResponse) {
	p.receipts = append(p.receipts, editReceipt{key: key, answer: proto.CloneOf(answer)})
	if over := len(p.receipts) - editReceiptsKept; over > 0 {
		p.receipts = slices.Delete(p.receipts, 0, over)
	}
}

// SetEdits sets the file edit approval policy of r's session, or clears it so the profile's setting applies again. A change made
// against a session revision other than expected is refused, so a client never overwrites a change it has not seen. Only the
// process that runs the session writes its settings, so holding the session's own lock across the check and the write makes the
// two one step. A request that repeats an earlier key gets the answer the first one gave and applies nothing twice.
func (a *Agent) SetEdits(ctx context.Context, r *run, policy string, clear bool, request string, expected *int64) (*agentv1.SetEditsResponse, error) {
	policy = strings.ToLower(strings.TrimSpace(policy))
	switch {
	case clear && policy != "":
		return nil, connect.NewError(connect.CodeInvalidArgument, "Send either a policy or clear, not both.")
	case !clear && !slices.Contains(editPolicies, policy):
		return nil, connect.NewError(connect.CodeInvalidArgument, "The edit approval policy must be ask, workspace_session, or session.")
	}
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	r.editing.mu.Lock()
	defer r.editing.mu.Unlock()
	request = strings.TrimSpace(request)
	if request != "" {
		if answer := r.editing.answered(request); answer != nil {
			return answer, nil
		}
	}
	id := r.sessionID()
	session, err := store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if expected != nil && *expected != session.GetRuntimeRevision() {
		return nil, server.Refuse(connect.CodeAborted, fault.Refuse(fault.ReasonRevisionConflict, "expected_revision",
			"the session changed since that revision"))
	}
	value := any(policy)
	if clear {
		value = nil
	}
	if err := a.keepOwn(ctx, r, map[string]any{toolsconfig.EditApproval: value}); err != nil {
		return nil, err
	}
	if session, err = store.Get(ctx, id); err != nil {
		return nil, err
	}
	out := &agentv1.SetEditsResponse{Policy: a.settings(r).GetString(toolsconfig.EditApproval), Revision: session.GetRuntimeRevision()}
	r.mu.Lock()
	if r.overrides != nil {
		_, out.Own = r.overrides.Values[toolsconfig.EditApproval]
	}
	r.mu.Unlock()
	switch {
	case out.Own:
		out.Said = "Edit approval for this session is " + out.Policy + "."
	default:
		out.Said = "This session uses the profile's edit approval again: " + out.Policy + "."
	}
	if request != "" {
		r.editing.keep(request, out)
	}
	return out, nil
}
