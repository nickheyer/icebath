package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The steps below decide which sessions one live execution holds against other work, and retire the executions an explicit reset leaves
// behind. A terminal transition itself runs endExecution or compactTerminal, which retire the descendants and shrink the read receipts.
// Each step runs on the transaction or the read connection of the verb that calls it

// lineageRounds is how many compression steps the runtime lineage walks out from its first sessions at most. A walk still finding new
// sessions after that many rounds is refused as storage_unavailable
const lineageRounds = 1000

// runtimeLineage returns the sessions that a live execution on the session with the id holds against other work: the session itself;
// the session its local conversation routes to now, when the id is the creation id of one; the local conversation whose lineage lists
// the session, with the session that conversation routes to now; and every session the compression steps reach from those, both ways,
// one step per round. A registration, the claim of an input and a settled handoff each look for live work across the whole set, so a
// worker on the session a local conversation moved to holds the inputs sent to the conversation, and a worker on a compressed session
// holds its continuation. A local receipt whose lineage does not validate, and a walk past lineageRounds, are storage_unavailable
func runtimeLineage(ctx context.Context, q querier, id string) (map[string]bool, error) {
	target, err := physicalTarget(ctx, q, id)
	if err != nil {
		return nil, err
	}
	lineage := map[string]bool{id: true, target: true}
	owner, err := lineageOwner(ctx, q, id)
	if err != nil {
		return nil, err
	}
	if owner != id {
		routed, err := physicalTarget(ctx, q, owner)
		if err != nil {
			return nil, err
		}
		lineage[owner], lineage[routed] = true, true
	}
	frontier := lineageIDs(lineage)
	for range lineageRounds {
		var reached []string
		for _, at := range frontier {
			edges, err := continuationEdges(ctx, q, at)
			if err != nil {
				return nil, err
			}
			for _, edge := range edges {
				if !lineage[edge] {
					lineage[edge] = true
					reached = append(reached, edge)
				}
			}
		}
		if len(reached) == 0 {
			return lineage, nil
		}
		frontier = reached
	}
	return nil, fault.Refuse(fault.ReasonStorageUnavailable, "session_id",
		"the compression chain of the session runs past the steps the store walks")
}

// lineageOwner returns the creation id of the local conversation that the runtime lineage of the session with the id joins: the chat id
// of the session when the receipt under that id lists the session in its lineage, and the session itself when it has no other chat id,
// when the chat id has no receipt and when the receipt does not list it. The receipt is read as storedReceipt reads it, so a receipt
// under the chat id whose stored lineage is not a list of session ids is storage_unavailable: an execution never passes the work of its
// own conversation because the receipt of that conversation is broken, while reads, ends and deletes of the session go through
// receiptOwner, which reads such a receipt as listing nothing
func lineageOwner(ctx context.Context, q querier, id string) (string, error) {
	var chat string
	err := q.QueryRowContext(ctx, `SELECT COALESCE(chat_id, '') FROM sessions WHERE id = ?`, id).Scan(&chat)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if chat == "" || chat == id {
		return id, nil
	}
	receipt, found, err := storedReceipt(ctx, q, chat)
	switch {
	case err != nil:
		return "", err
	case found && slices.Contains(receipt.Lineage, id):
		return chat, nil
	}
	return id, nil
}

// liveWorkers returns the statuses of the live executions across the runtime lineage of the session with the id: registered, running
// and unknown, each once. An empty set means no execution holds the lineage. A worker that is unknown blocks the inputs of the
// conversation until it is adopted or resolved, and any other live worker makes them wait
func liveWorkers(ctx context.Context, q querier, id string) (map[string]bool, error) {
	lineage, err := runtimeLineage(ctx, q, id)
	if err != nil {
		return nil, err
	}
	return workerStates(ctx, q, lineageIDs(lineage))
}

// lineageIDs returns the sessions of a runtime lineage in sorted order
func lineageIDs(lineage map[string]bool) []string {
	return slices.Sorted(maps.Keys(lineage))
}

// idList returns the sessions of a runtime lineage as one JSON list in sorted order, the form json_each reads, so a long lineage needs no
// more than one bound value
func idList(lineage map[string]bool) (string, error) {
	listed, err := json.Marshal(lineageIDs(lineage))
	return string(listed), err
}

// discardOrphans ends every unknown execution on the sessions that no admission reserved, inside the write of an explicit reset: such an
// execution ran work the process issued itself, which is issued again from its own record, so its side effects are never replayed. The
// execution becomes terminal with its descendants and its read receipts retired. An execution reserved for an admission stays unknown,
// because only the resolution of its input settles it, and a registered or running execution stays a refusal of the reset itself
func discardOrphans(ctx context.Context, tx *sql.Tx, ids []string) error {
	for _, id := range ids {
		rows, err := tx.QueryContext(ctx, `SELECT execution_id FROM worker_executions WHERE session_id = ? AND status = 'unknown'
			ORDER BY execution_id`, id)
		if err != nil {
			return err
		}
		orphans, err := collect(rows)
		if err != nil {
			return err
		}
		for _, execution := range orphans {
			if strings.HasPrefix(execution, workers.AdmissionPrefix) {
				continue
			}
			if err := endExecution(ctx, tx, execution); err != nil {
				return err
			}
		}
	}
	return nil
}

// isRetired reports whether a stored receipt result is the retired marker that compactReceipts leaves of a read receipt once its execution
// ended. The text is read back and compared as JSON, so the spacing it was stored with does not matter
func isRetired(result string) bool {
	value, err := jsonx.DecodeLoose([]byte(result))
	return err == nil && jsonx.Equal(value, jsonx.NewObject("retired", true))
}
