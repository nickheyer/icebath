package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// A message a client sent is recorded in the session store's admission ledger before it queues, so a restart runs it. When the store
// could not take it (it was briefly unavailable), the message waits only in memory. A stopping server writes each such message to a
// file of its own under the settings folder, and the next start records them in the ledger before it resumes queued work, so they
// run, or wait held, like any message queued before the restart.

// inputsFolder is the folder under the settings folder that holds those files.
const inputsFolder = "pending-inputs"

// Suffixes of input files taken out of the replay and kept for manual recovery: one that does not parse, and one the store refuses
// for good.
const (
	inputUnreadable = ".unreadable"
	inputRejected   = ".rejected"
)

// spooledInput is one message the session store never took, as written to its file.
type spooledInput struct {
	Session   string         `json:"session"`
	Principal string         `json:"principal"`
	Request   string         `json:"request"`
	Payload   map[string]any `json:"payload"`
}

// inputsDir returns the folder holding the messages a stopping server could not record.
func (a *Agent) inputsDir() string {
	return filepath.Join(a.config.Dir(), inputsFolder)
}

// admittedText returns the model text q was admitted with: the barge-in note and the live voice note are added to the queued copy
// only (turnsurface.go, voice.go).
func (q queued) admittedText() string {
	text := q.text
	if q.cut {
		text = strings.TrimPrefix(text, speechInterrupted+"\n\n")
	}
	if q.live {
		text = strings.TrimPrefix(text, speech.LiveTurnNote(q.spoken)+"\n\n")
	}
	return text
}

// spoolInputs writes to files, as the server stops, every message a client sent that waits in a queue but that the session store
// never recorded, so the next start runs it instead of losing it. A message the store holds is left to the store.
func (a *Agent) spoolInputs(held []*run) {
	type waiting struct {
		session string
		q       queued
	}
	var found []waiting
	for _, r := range held {
		r.mu.Lock()
		id := r.sessionID()
		for _, q := range r.queue {
			if q.mine() && q.admission != "" {
				found = append(found, waiting{session: id, q: q})
			}
		}
		r.mu.Unlock()
	}
	a.mu.Lock()
	for id, kept := range a.left {
		for _, q := range kept {
			if q.mine() && q.admission != "" {
				found = append(found, waiting{session: id, q: q})
			}
		}
	}
	a.mu.Unlock()
	if len(found) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), leftSweep)
	defer cancel()
	store, _ := a.store()
	written := 0
	for i, w := range found {
		principal, request, ok := keyed(w.q.admission)
		if !ok {
			continue
		}
		// A message the store recorded runs from the ledger after the restart.
		if store != nil {
			if row, err := store.Ledger().Find(ctx, principal, w.session, request); err == nil && row != nil {
				continue
			}
		}
		input := spooledInput{Session: w.session, Principal: string(principal), Request: request,
			Payload: payloadOf(w.q.admittedText(), w.q.wants, w.q.byline)}
		if err := a.spoolInput(input, i); err != nil {
			log.Error().Str("session", w.session).Err(err).Msg("A queued message the session store never recorded could not be kept, " +
				"so it is lost when the server stops")
			continue
		}
		written++
	}
	if written > 0 {
		log.Info().Int("messages", written).Str("folder", a.inputsDir()).
			Msg("Kept queued messages the session store never recorded, to record them at the next start")
	}
}

// spoolInput writes input, the seq-th message kept by this stop, to a file of its own, private to the user, named so files sort in the
// order they were written.
func (a *Agent) spoolInput(input spooledInput, seq int) error {
	name, ok := sessions.Filename{Before: "input-", After: ""}.For(input.Session)
	if !ok {
		return errors.New("This session ID would place its file outside the folder for queued messages.")
	}
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	// The folder holds the words people sent, so only the user reads it, also when it was made earlier with wider permissions.
	if err := fsx.MakeUserDir(a.inputsDir(), 0o700); err != nil {
		return err
	}
	if err := os.Chmod(a.inputsDir(), 0o700); err != nil {
		return err
	}
	file := filepath.Join(a.inputsDir(), fmt.Sprintf("%020d.%06d.%s.json", time.Now().UnixNano(), seq, name))
	return fsx.Replace(file, data, 0o600)
}

// replayInputs records in the admission ledger, at start and before queued work resumes, the messages an earlier server kept in files,
// oldest first. A file is removed once its message is recorded; recording one twice is harmless, as the ledger takes a request once.
// The first failure for a session keeps that file and every later one of the session for the next start, so its messages keep their
// order. A file that does not parse, and a message the store refuses for good, are set aside for manual recovery and do not hold their
// session back.
func (a *Agent) replayInputs(ctx context.Context, store sessions.Store) {
	files, err := filepath.Glob(filepath.Join(a.inputsDir(), "*.json"))
	if err != nil || len(files) == 0 {
		return
	}
	// Names start with the write time and sequence, so sorting by name replays them in the order they were kept.
	slices.Sort(files)
	blocked := map[string]bool{}
	recorded := 0
	for _, file := range files {
		var input spooledInput
		data, err := os.ReadFile(file)
		if err == nil {
			err = json.Unmarshal(data, &input)
		}
		if err != nil || input.Session == "" || input.Principal == "" || input.Request == "" || input.Payload == nil {
			setAsideInput(file, inputUnreadable, err)
			continue
		}
		if blocked[input.Session] {
			continue
		}
		tip, err := store.Tip(ctx, input.Session)
		if err != nil || tip == "" {
			tip = input.Session
		}
		if _, err := store.Get(ctx, tip); err != nil {
			if errors.Is(err, sessions.ErrNotFound) {
				setAsideInput(file, inputRejected, err)
				continue
			}
			blocked[input.Session] = true
			continue
		}
		_, err = fenced(ctx, store, func(epoch authority.Epoch) (authority.Admission, error) {
			row, _, err := store.Ledger().Admit(ctx, authority.Input{Epoch: epoch, Principal: authority.Principal(input.Principal), Session: tip,
				Request: input.Request, Payload: input.Payload})
			return row, err
		})
		switch {
		case err != nil && refusedFor(err):
			setAsideInput(file, inputRejected, err)
			continue
		case err != nil:
			log.Warn().Str("session", tip).Err(err).Msg("A queued message kept when the server stopped waits for the next start")
			blocked[input.Session] = true
			continue
		}
		recorded++
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warn().Str("file", file).Err(err).Msg("A queued message was recorded, but its file could not be removed. Remove it by hand.")
		}
	}
	if recorded > 0 {
		log.Info().Int("messages", recorded).Msg("Recorded queued messages an earlier server kept when it stopped")
	}
}

// setAsideInput moves an input file out of the replay with suffix, keeping it for manual recovery.
func setAsideInput(file, suffix string, cause error) {
	if err := os.Rename(file, file+suffix); err != nil {
		log.Error().Str("file", file).Err(err).Msg("A kept queued message could not be set aside, so it is tried again at the next start")
		return
	}
	log.Warn().Str("file", file+suffix).Err(cmp.Or(cause, errors.New("the file holds no message"))).
		Msg("A kept queued message could not be recorded and was set aside. Its text is in the file.")
}
