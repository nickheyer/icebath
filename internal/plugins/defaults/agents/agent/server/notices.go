package server

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Notice kinds matching tools.Notice values for transcript display.
const (
	// Background process heartbeat, hidden from transcripts.
	noticeBeat = "heartbeat"
	// Completion or early failure of a background delegation.
	noticeDelegation = "async_delegation_complete"
	// Internal background status notice (e.g., disabled watch).
	noticeInternal = "internal_notification"
)

// noticeDisplay returns the transcript display mode for a notice kind.
func noticeDisplay(kind string) string {
	if kind == noticeBeat {
		return "hidden"
	}
	return kind
}

// pushNotice appends a notice to r.queue (r.mu held), coalescing or replacing any matching queued notice with the same key.
func (r *run) pushNotice(q queued) {
	if q.notice && q.kind == "" {
		q.kind = noticeInternal
	}
	if q.diagnostic {
		q.wakes, q.resumes = false, false
	}
	if q.key != "" {
		at := slices.IndexFunc(r.queue, func(waiting queued) bool {
			return waiting.notice && waiting.key == q.key && !waiting.late && waiting.admission == "" && waiting.owed == "" && waiting.ticket == nil
		})
		if at >= 0 {
			waiting := r.queue[at]
			r.queue = slices.Delete(r.queue, at, at+1)
			q = q.over(waiting)
		}
	}
	r.push(q)
}

// over merges or replaces a waiting queued notice with q, preserving wakeup flags.
func (q queued) over(waiting queued) queued {
	idle := q.idle || waiting.idle
	uses := dataUse(q.dataUse, waiting.dataUse)
	if q.beat != nil && waiting.beat != nil {
		if waiting.beat.Seq > q.beat.Seq {
			// Keep the newer heartbeat sequence as the base when merging.
			q, waiting = waiting, q
			q.seq = 0
		}
		joined := tools.JoinBeats(*waiting.beat, *q.beat)
		q.beat, q.text = &joined, joined.Text(joined.Attribution)
		q.wakes, q.resumes, q.diagnostic = q.wakes || waiting.wakes, q.resumes || waiting.resumes, q.diagnostic && waiting.diagnostic
	}
	q.idle, q.dataUse = idle, uses
	return q
}
