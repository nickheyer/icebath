package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Runtime lineage resolution and orphan execution retirement helpers. A terminal transition calls
// endExecution or compactTerminal directly inside the caller's transaction or read connection.

// lineageRounds caps BFS traversal depth across compression links before failing with storage_unavailable.
const lineageRounds = 1000

// runtimeLineage returns the full set of sessions constrained by a live execution on id: id itself,
// its current physical target, any owning conversation and its target, and all reachable compression
// ancestors and descendants within lineageRounds steps.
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
		"session compression chain exceeds the traversal limit")
}

// lineageOwner returns the owning local conversation ID for id if the session's chat_id receipt
// lists id in its lineage; otherwise it returns id. Propagates storage_unavailable if the receipt's lineage is invalid.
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

// liveWorkers returns the distinct live execution statuses (registered, running, unknown)
// across the runtime lineage of id. An empty map means no live execution blocks the lineage.
func liveWorkers(ctx context.Context, q querier, id string) (map[string]bool, error) {
	lineage, err := runtimeLineage(ctx, q, id)
	if err != nil {
		return nil, err
	}
	return workerStates(ctx, q, lineageIDs(lineage))
}

// lineageIDs returns the sorted session IDs in lineage.
func lineageIDs(lineage map[string]bool) []string {
	return slices.Sorted(maps.Keys(lineage))
}

// idList marshals the sorted session IDs of lineage as a JSON array for parameterized json_each queries.
func idList(lineage map[string]bool) (string, error) {
	listed, err := json.Marshal(lineageIDs(lineage))
	return string(listed), err
}

// discardOrphans terminates unknown non-admission executions on ids during an explicit reset.
// Admission-reserved executions remain unknown until resolved, and registered or running executions block reset.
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

// isRetired reports whether a stored receipt result is the {"retired": true} marker written by compactReceipts.
func isRetired(result string) bool {
	value, err := jsonx.DecodeLoose([]byte(result))
	return err == nil && jsonx.Equal(value, jsonx.NewObject("retired", true))
}
