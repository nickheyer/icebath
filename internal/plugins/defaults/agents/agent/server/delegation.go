package server

import (
	"fmt"
	"slices"
	"strings"
)

// delegationBatch heads one turn that carries several background delegation results for a session.
const delegationBatch = "[IMPORTANT: %d background subagent delegations completed for this session. Treat these results as one " +
	"completion batch and send at most one consolidated user-facing response. If a result does not change the current conclusion, " +
	"absorb it silently.]"

// delegations returns every background delegation ID whose result q carries, the first one first, or nil for an item that carries
// none. Acknowledging or giving back q covers all of them.
func (q queued) delegations() []string {
	if q.owed == "" {
		return nil
	}
	return append([]string{q.owed}, q.siblings...)
}

// results returns the background delegation results q carries, oldest first.
func (q queued) results() []string {
	if len(q.blocks) > 0 {
		return q.blocks
	}
	return []string{q.text}
}

// deliveryNote returns the suffix of q's single-delivery key: empty for one result, and the joined results' IDs for a batch, so a
// batch never matches a row an earlier delivery stored for its first result alone.
func (q queued) deliveryNote() string {
	return strings.Join(q.siblings, ",")
}

// batched joins q, a background delegation result, into a result that still waits to start a turn of the session, so results that
// arrive together make one turn headed by delegationBatch, and reports whether it did. The joined item keeps its place in the queue.
// Requires r.mu.
func (r *run) batched(q queued) bool {
	at := slices.IndexFunc(r.queue, func(waiting queued) bool {
		return waiting.kind == noticeDelegation && waiting.owed != "" && !waiting.late && waiting.admission == "" && waiting.ticket == nil
	})
	if at < 0 {
		return false
	}
	waiting := r.queue[at]
	blocks := append(slices.Clone(waiting.results()), q.text)
	waiting.text = fmt.Sprintf(delegationBatch, len(blocks)) + "\n\n" + strings.Join(blocks, "\n\n")
	waiting.blocks = blocks
	waiting.siblings = append(slices.Clone(waiting.siblings), q.delegations()...)
	switch {
	case q.title == "":
	case waiting.title == "":
		waiting.title = q.title
	default:
		waiting.title += "\n" + q.title
	}
	waiting.resumes, waiting.wakes = waiting.resumes || q.resumes, waiting.wakes || q.wakes
	waiting.dataUse = dataUse(waiting.dataUse, q.dataUse)
	r.queue[at] = waiting
	return true
}
