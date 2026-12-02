package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// What a swap of the program is about to do, written before it starts and removed once it is over, so a swap a kill cut short is finished
// or put back at the next start of any icebath of the install
type journal struct {
	Update  string    `json:"update"`
	Program string    `json:"program"`
	Staged  string    `json:"staged"`
	Digest  string    `json:"digest"`
	At      time.Time `json:"at"`
}

func journalPath(id string) string {
	return filepath.Join(shared(id), "swap.json")
}

// Puts the staged program in place of the program under the journal; where the old one went on Windows, empty elsewhere. A program left
// missing by a failure is put back at once
func swap(id, update, staged, program string) (string, error) {
	digest, err := fsx.Digest(staged)
	if err != nil {
		return "", err
	}
	j := journal{Update: update, Program: program, Staged: staged, Digest: digest, At: time.Now()}
	data, err := json.Marshal(j)
	if err != nil {
		return "", err
	}
	if err := fsx.Write(journalPath(id), data, 0o600); err != nil {
		return "", err
	}
	aside, err := install.Replace(staged, program)
	if err != nil {
		if _, settled := settleSwap(id); settled != nil {
			err = errors.Join(err, settled)
		}
		return "", fmt.Errorf("The new program could not be put in place of %s: %w", program, err)
	}
	os.Remove(journalPath(id))
	return aside, nil
}

// Finishes or puts back a swap the journal says was under way: a missing program is the staged one when that is still there, else the
// one moved aside; a program in place is kept, whichever it is, and what is left of the staged one removed. What it did in a sentence,
// empty when there was no journal
func settleSwap(id string) (string, error) {
	data, err := os.ReadFile(journalPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	var j journal
	if err != nil || json.Unmarshal(data, &j) != nil {
		os.Remove(journalPath(id))
		return "", err
	}
	said := ""
	switch {
	case fsx.Lexists(j.Program):
		if digest, err := fsx.Digest(j.Program); err == nil && digest == j.Digest {
			said = "The update " + j.Update + " had put its new program in place before it ended."
		} else {
			said = "The update " + j.Update + " ended before it put its new program in place, so the program was left as it was."
		}
		os.Remove(j.Staged)
	case fsx.Lexists(j.Staged):
		if _, err := install.Replace(j.Staged, j.Program); err != nil {
			return "", fmt.Errorf("The update %s ended with no program at %s, and its new program could not be put there: %w", j.Update,
				j.Program, err)
		}
		said = "The update " + j.Update + " ended with no program in place, so its new program was put there."
	default:
		aside := install.Aside(j.Program)
		if len(aside) == 0 {
			return "", fmt.Errorf("The update %s ended with no program at %s and none to put there. Install icebath again with the install "+
				"script: %s", j.Update, j.Program, install.Installer())
		}
		if err := os.Rename(aside[len(aside)-1], j.Program); err != nil {
			return "", fmt.Errorf("The update %s ended with no program at %s, and the old one could not be put back: %w", j.Update, j.Program,
				err)
		}
		said = "The update " + j.Update + " ended with no program in place, so the old one was put back."
	}
	os.Remove(journalPath(id))
	return said, nil
}
