package terminal

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// How long Follow holds back a line still being written before sending it anyway.
	heldQuiet = 200 * time.Millisecond
	// Longest unfinished line Follow holds back.
	heldMax = 4096
	// How often Follow checks on a recovered job that has no reader to notice its exit.
	detachedCheck = 2 * time.Second
)

// Streamed is one event of a Follow stream.
type Streamed struct {
	// Output with secrets masked, in the order the job wrote it.
	Output string
	// Character offset after this event, and whether output between the requested offset and this event was no longer retained.
	Offset    int64
	Truncated bool
	// Final event: the job ended (Closed) or the agent asked clients to stop showing it (Hidden).
	Closed, Hidden *View
}

// NoProcessError reports that no background process the caller may see has the requested ID.
type NoProcessError struct {
	ID string
}

func (e *NoProcessError) Error() string {
	return "No background process found with ID " + e.ID + "."
}

// sinceLocked returns j's output from character offset from on, the offset that output starts at (later than from when older output is
// no longer retained) and the offset after it. Called under j.mu.
func (j *Job) sinceLocked(from int64) (string, int64, int64) {
	end := int64(j.total)
	if from >= end {
		return "", end, end
	}
	start := max(from, end-int64(utf8.RuneCountInString(j.output)), 0)
	return strs.Tail(j.output, int(end-start)), start, end
}

// Follow streams job id's output from offset on to emit until the job ends, the agent hides it, ctx ends, or emit fails. Offsets count the
// characters of everything the job wrote, and an offset past the end starts at the end. A line still being written is held back until it
// ends, grows past heldMax, or the job stays quiet for heldQuiet, so secret redaction always sees whole lines. The stream waits on the
// job's own change notifications, never on a polling timer.
func (r *Jobs) Follow(ctx context.Context, cfg *config.Config, id string, offset int64, emit func(Streamed) error) error {
	j := r.Get(cfg, "", id)
	if j == nil {
		return &NoProcessError{ID: id}
	}
	j.mu.Lock()
	j.viewers++
	hidden := j.hidden
	j.mu.Unlock()
	defer func() {
		j.mu.Lock()
		j.viewers--
		j.mu.Unlock()
	}()
	var check <-chan time.Time
	if j.Detached && j.outputLog == "" {
		tick := time.NewTicker(detachedCheck)
		defer tick.Stop()
		check = tick.C
	}
	quiet := time.NewTimer(heldQuiet)
	quiet.Stop()
	defer quiet.Stop()
	var waiting <-chan time.Time
	pending, fetched, sent, truncated := "", max(offset, 0), max(offset, 0), false
	send := func(text string) error {
		if text == "" {
			return nil
		}
		sent += int64(utf8.RuneCountInString(text))
		event := Streamed{Output: Redact(cfg, safetext.StripANSI(text), j.Command, false), Offset: sent, Truncated: truncated}
		truncated = false
		return emit(event)
	}
	for {
		// Read whether the job ended before its output, so a final read carries everything it wrote.
		ended := j.completed.isSet()
		j.mu.Lock()
		text, start, end := j.sinceLocked(fetched)
		woken := j.wokenLocked()
		hide := j.hidden != hidden
		j.mu.Unlock()
		switch {
		case start > fetched:
			// Output between what was read and the oldest output still retained is gone.
			if err := send(pending); err != nil {
				return err
			}
			pending, sent, truncated = "", start, true
		case start < fetched:
			// The requested offset lies past everything the job wrote, so the stream starts at the end.
			sent = start
		}
		pending, fetched = pending+text, end
		if ended || hide {
			if err := send(pending); err != nil {
				return err
			}
			final := Streamed{Offset: sent, Truncated: truncated}
			view := r.view(j)
			if hide {
				final.Hidden = &view
			} else {
				final.Closed = &view
			}
			return emit(final)
		}
		if cut := strings.LastIndexByte(pending, '\n'); cut >= 0 {
			if err := send(pending[:cut+1]); err != nil {
				return err
			}
			pending = pending[cut+1:]
		}
		if utf8.RuneCountInString(pending) > heldMax {
			if err := send(pending); err != nil {
				return err
			}
			pending = ""
		}
		switch {
		case pending == "" && waiting != nil:
			quiet.Stop()
			waiting = nil
		case pending != "" && waiting == nil:
			quiet.Reset(heldQuiet)
			waiting = quiet.C
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-woken:
		case <-j.completed.ch:
		case <-check:
			r.refresh(j)
		case <-waiting:
			waiting = nil
			if err := send(pending); err != nil {
				return err
			}
			pending = ""
		}
	}
}

// Hide asks every client following job id to stop showing it, as a tidy-up when its live output is no longer worth showing. The job
// keeps running and buffering output, and a client can follow it again.
func (r *Jobs) Hide(cfg *config.Config, session, id string) *Report {
	j := r.Get(cfg, session, id)
	if j == nil {
		return notFound(id)
	}
	j.mu.Lock()
	viewers := j.viewers
	if viewers > 0 {
		j.hidden++
		j.stirLocked()
	}
	j.mu.Unlock()
	if viewers > 0 {
		r.changed()
	}
	if viewers == 0 {
		return &Report{Status: "error", SessionID: j.ID, Error: "No client is showing the output of " + j.ID + ", so there is no view to close."}
	}
	return &Report{Status: "ok", Closed: j.ID, Note: "Closed the live view of this process in every client showing it. The process was not " +
		"killed: its output is still buffered, and the user can open the view again."}
}

// Shown reports whether a client follows any background process of cfg's profile.
func (r *Jobs) Shown(cfg *config.Config) bool {
	r.mu.Lock()
	jobs := make([]*Job, 0, len(r.running)+len(r.finished))
	for _, table := range []map[string]*Job{r.running, r.finished} {
		for _, j := range table {
			jobs = append(jobs, j)
		}
	}
	r.mu.Unlock()
	for _, j := range jobs {
		if !j.visible(cfg) {
			continue
		}
		j.mu.Lock()
		viewers := j.viewers
		j.mu.Unlock()
		if viewers > 0 {
			return true
		}
	}
	return false
}
