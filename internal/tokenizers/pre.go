package tokenizers

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	tokenize "github.com/lotekrelay/icebath/v2/pkg/tokenizers"
)

// learnedPre is a pre-tokenizer read from the tokenizer.json of a GGUF file's source repository, kept for any GGUF file that states the
// same tokenizer.ggml.pre identifier when no source repository of its own is at hand.
type learnedPre struct {
	// Repo is the repository whose tokenizer.json the pre-tokenizer was read from.
	Repo string       `json:"repo"`
	Pre  tokenize.Pre `json:"pre"`
}

// preFolder returns the cache folder holding learned pre-tokenizers, one file per tokenizer.ggml.pre identifier.
func (t *Tokenizers) preFolder() string {
	return filepath.Join(t.Folder(), "pre")
}

// prePath returns the file holding the pre-tokenizer learned for stated, named by its digest so any identifier makes a safe file name.
func (t *Tokenizers) prePath(stated string) string {
	return filepath.Join(t.preFolder(), digest([]byte(stated))[:32]+".json")
}

// learned returns the pre-tokenizer learned for GGUF files stating stated, if one was.
func (t *Tokenizers) learned(stated string) (tokenize.Pre, bool) {
	data, err := os.ReadFile(t.prePath(stated))
	if err != nil {
		return tokenize.Pre{}, false
	}
	var kept learnedPre
	if json.Unmarshal(data, &kept) != nil || kept.Pre.Stated != stated {
		return tokenize.Pre{}, false
	}
	return kept.Pre, true
}

// learn keeps pre, read from the tokenizer.json of repo, for GGUF files that state the same identifier.
func (t *Tokenizers) learn(repo string, pre tokenize.Pre) {
	data, err := json.MarshalIndent(learnedPre{Repo: repo, Pre: pre}, "", "  ")
	if err == nil {
		err = fsx.Write(t.prePath(pre.Stated), data, 0o644)
	}
	if err != nil {
		log.Debug().Err(err).Str("tokenizer", repo).Msg("failed to keep the pre-tokenizer read from tokenizer.json")
	}
}

// unlearn removes the pre-tokenizers learned from the tokenizer.json of repo.
func (t *Tokenizers) unlearn(repo string) error {
	entries, err := os.ReadDir(t.preFolder())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		path := filepath.Join(t.preFolder(), entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var kept learnedPre
		if json.Unmarshal(data, &kept) != nil || !strings.EqualFold(kept.Repo, repo) {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
