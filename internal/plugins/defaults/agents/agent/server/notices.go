package server

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Notice kinds matching tools.Notice values for transcript display.
const (
	// Background process heartbeat, hidden from transcripts.
	noticeBeat = "heartbeat"
	// Completion of one or more background processes; the key names them as "process_complete:<id>,<id>".
	noticeCompletion = "process_complete"
	// Completion or early failure of a background delegation.
	noticeDelegation = "async_delegation_complete"
	// Internal background status notice (e.g., disabled watch).
	noticeInternal = "internal_notification"
)

// foldHead opens a notice that holds every background process result that arrived while the session was busy.
const foldHead = "[IMPORTANT: %d background process results arrived while this session was busy. Treat them as one batch and give one " +
	"consolidated response; preserve failures and actionable results.]"

// foldMark matches the head of a notice folded earlier, so folding again keeps one head.
var foldMark = regexp.MustCompile(`^\[IMPORTANT: \d+ background process results arrived while this session was busy\.[^\]]*\]\n\n`)

// noticeDisplay returns the transcript display mode of a notice row: a process or delegation result shows as its card when its
// producer gave the card a line, any other notice as a plain machinery notice, and a process heartbeat not at all.
func noticeDisplay(kind, title string) string {
	switch {
	case kind == noticeBeat:
		return "hidden"
	case (kind == noticeCompletion || kind == noticeDelegation) && strings.TrimSpace(title) != "":
		return kind
	}
	return noticeInternal
}

// pushNotice appends a notice to r.queue (r.mu held), coalescing or replacing any matching queued notice with the same key. A
// heartbeat of a process whose completion already waits is dropped, because it would run after it as a stale "still running" turn;
// a completion withdraws the waiting heartbeats of its processes and joins a completion waiting at the end of the queue, so a busy
// session answers every result that piled up in one turn. A notice keeps the kind its producer gave it, none when the producer named
// none: whether an unwatched session keeps it as a note is decided by that kind (notes.go), and noticeDisplay draws a notice without
// one as a machinery notice.
func (r *run) pushNotice(q queued) {
	if q.diagnostic {
		q.wakes, q.resumes = false, false
	}
	switch q.kind {
	case noticeBeat:
		if process, ok := strings.CutPrefix(q.key, noticeBeat+":"); ok && r.completing(process) {
			return
		}
	case noticeCompletion:
		finished := completed(q.key)
		r.queue = slices.DeleteFunc(r.queue, func(waiting queued) bool {
			process, ok := strings.CutPrefix(waiting.key, noticeBeat+":")
			return ok && waiting.kind == noticeBeat && unclaimed(waiting) && slices.Contains(finished, process)
		})
		if n := len(r.queue); n > 0 && r.queue[n-1].kind == noticeCompletion && unclaimed(r.queue[n-1]) &&
			r.queue[n-1].diagnostic == q.diagnostic {
			waiting := r.queue[n-1]
			r.queue = r.queue[:n-1]
			q = q.folded(waiting)
		}
	}
	if q.key != "" {
		at := slices.IndexFunc(r.queue, func(waiting queued) bool {
			return waiting.notice && waiting.key == q.key && unclaimed(waiting)
		})
		if at >= 0 {
			waiting := r.queue[at]
			r.queue = slices.Delete(r.queue, at, at+1)
			q = q.over(waiting)
		}
	}
	r.push(q)
}

// unclaimed reports whether a queued notice still only waits: not held back as late, not tied to an admission, a background result
// or a runner request.
func unclaimed(waiting queued) bool {
	return waiting.notice && !waiting.late && waiting.admission == "" && waiting.owed == "" && waiting.ticket == nil
}

// completing reports whether a queued completion names process (r.mu held).
func (r *run) completing(process string) bool {
	return slices.ContainsFunc(r.queue, func(waiting queued) bool {
		return waiting.kind == noticeCompletion && slices.Contains(completed(waiting.key), process)
	})
}

// completed returns the process IDs a completion notice key names.
func completed(key string) []string {
	ids, ok := strings.CutPrefix(key, noticeCompletion+":")
	if !ok || ids == "" {
		return nil
	}
	return strings.Split(ids, ",")
}

// folded joins q with a completion waiting at the end of the queue into one notice that names every process of both, keeping the
// waiting one's place.
func (q queued) folded(waiting queued) queued {
	ids := slices.Compact(slices.Sorted(slices.Values(append(completed(waiting.key), completed(q.key)...))))
	body := func(text string) string {
		text = strings.TrimSpace(text)
		if mark := foldMark.FindStringIndex(text); mark != nil {
			return text[mark[1]:]
		}
		return text
	}
	q.text = fmt.Sprintf(foldHead, len(ids)) + "\n\n" + body(waiting.text) + "\n\n" + body(q.text)
	q.key = noticeCompletion + ":" + strings.Join(ids, ",")
	// The folded turn reads both reports, so it runs as a chat sender behind either one rather than as the local user.
	q.author = cmp.Or(q.author, waiting.author)
	switch {
	case waiting.title == "":
	case q.title == "":
		q.title = waiting.title
	default:
		q.title = waiting.title + "\n" + q.title
	}
	q.seq = waiting.seq
	q.wakes, q.resumes = q.wakes || waiting.wakes, q.resumes || waiting.resumes
	q.idle = q.idle || waiting.idle
	q.dataUse = dataUse(q.dataUse, waiting.dataUse)
	return q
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
