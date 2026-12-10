package server

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Kinds of notice as tools.Notice names them, which say how the transcript shows the row of each
const (
	// A heartbeat of a background process that still runs, a wake that no transcript shows
	noticeBeat = "heartbeat"
	// The end of a background delegation, and the early failure of one of its subagents
	noticeDelegation = "async_delegation_complete"
	// Any other word of the machinery about background work, such as a watch turned off
	noticeInternal = "internal_notification"
)

// noticeDisplay returns how the transcript shows the row of a notice of the kind: not at all for a heartbeat, otherwise by the kind, which a
// window draws with the notice's title.
func noticeDisplay(kind string) string {
	if kind == noticeBeat {
		return "hidden"
	}
	return kind
}

// pushNotice puts the notice at the end of the session's queue, r.mu held. A notice of the same key that still waits there gives way to
// it: two heartbeats of one process become one with the output of both, told again with the line that says who started the process, and
// any other notice of the key is replaced. A notice of no kind is the machinery's, and a warning about background work never wakes the
// session's agent nor resumes it.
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

// The notice that takes the place of the waiting one of its key. Of two heartbeats it is the later one with the output of both, and it
// wakes or resumes the agent when either would
func (q queued) over(waiting queued) queued {
	idle := q.idle || waiting.idle
	uses := dataUse(q.dataUse, waiting.dataUse)
	if q.beat != nil && waiting.beat != nil {
		if waiting.beat.Seq > q.beat.Seq {
			// The one that waited is the later heartbeat, as when what a run left behind is queued again, so it goes on with the output of both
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
