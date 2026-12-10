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

// journal records an in-progress binary swap so interrupted updates can be recovered on startup.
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

// swap replaces program with staged under the swap journal, reverting on failure.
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
		return "", fmt.Errorf("Failed to replace %s with new binary: %w", program, err)
	}
	os.Remove(journalPath(id))
	return aside, nil
}

// settleSwap completes or reverts an interrupted binary swap recorded in the journal.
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
			said = "Update " + j.Update + " already installed the new binary before stopping."
		} else {
			said = "Update " + j.Update + " stopped before replacing the binary, so the installation is unchanged."
		}
		os.Remove(j.Staged)
	case fsx.Lexists(j.Staged):
		if _, err := install.Replace(j.Staged, j.Program); err != nil {
			return "", fmt.Errorf("Update %s left no binary at %s and failed to install the new binary: %w", j.Update,
				j.Program, err)
		}
		said = "Update " + j.Update + " left no binary in place and completed installing the new binary."
	default:
		aside := install.Aside(j.Program)
		if len(aside) == 0 {
			return "", fmt.Errorf("Update %s left no binary at %s and no backup to restore. Reinstall icebath using the install "+
				"script: %s", j.Update, j.Program, install.Installer())
		}
		if err := os.Rename(aside[len(aside)-1], j.Program); err != nil {
			return "", fmt.Errorf("Update %s left no binary at %s and failed to restore the previous binary: %w", j.Update, j.Program,
				err)
		}
		said = "Update " + j.Update + " left no binary in place and restored the previous binary."
	}
	os.Remove(journalPath(id))
	return said, nil
}
