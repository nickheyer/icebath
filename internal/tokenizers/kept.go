package tokenizers

import (
	"cmp"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Kept describes a tokenizer cached in icebath's local directory.
type Kept struct {
	// Name is the encoding name or owner/name repository ID.
	Name string
	// Encoding is true when the source is a tiktoken encoding rather than a hub repository.
	Encoding bool
	// Revision and Commit identify the cached repository branch/tag and resolved commit SHA.
	Revision, Commit string
	// Files and Size give the cached file count and total byte size.
	Files int
	Size  int64
	// Fetched records when the tokenizer was downloaded.
	Fetched time.Time
	// Folder is the local cache directory path.
	Folder string
}

// Title returns the display name, appending @revision for non-main repository revisions.
func (k Kept) Title() string {
	if k.Revision != "" && k.Revision != "main" {
		return k.Name + "@" + k.Revision
	}
	return k.Name
}

// Kept returns all locally cached tokenizers sorted by name and revision.
func (t *Tokenizers) Kept() []Kept {
	var out []Kept
	_ = filepath.WalkDir(t.Folder(), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != recordName {
			return nil
		}
		folder := filepath.Dir(path)
		r, err := readRecord(folder)
		if err != nil {
			return nil
		}
		k := Kept{Name: r.Name, Encoding: r.Kind == kindEncoding, Revision: r.Revision, Commit: r.Commit, Files: len(r.Files), Fetched: r.Fetched,
			Folder: folder}
		for _, f := range r.Files {
			k.Size += f.Size
		}
		out = append(out, k)
		return nil
	})
	slices.SortFunc(out, func(a, b Kept) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), strings.Compare(a.Revision, b.Revision))
	})
	return out
}

// Size returns the total byte size of all cached tokenizers.
func (t *Tokenizers) Size() int64 {
	var total int64
	for _, k := range t.Kept() {
		total += k.Size
	}
	return total
}

// Problems verifies a cached tokenizer's files against its metadata record and returns any errors.
func (t *Tokenizers) Problems(k Kept) []string {
	r, err := readRecord(k.Folder)
	if err != nil {
		return []string{fmt.Sprintf("Cannot read download record: %s.", strings.TrimSuffix(err.Error(), "."))}
	}
	return r.problems(k.Folder)
}

// Remove deletes a cached tokenizer's directory and evicts it from the in-memory cache.
func (t *Tokenizers) Remove(k Kept) error {
	within, err := filepath.Rel(t.Folder(), k.Folder)
	if err != nil || within == "." || strings.HasPrefix(within, "..") {
		return fmt.Errorf("%s is not inside the icebath tokenizer cache and was not removed.", k.Folder)
	}
	if err := os.RemoveAll(k.Folder); err != nil {
		return fmt.Errorf("Failed to remove files for %s: %w", k.Title(), err)
	}
	// Pre-tokenizers for GGUF files are learned from a repository's main revision, and go with it.
	var unlearned error
	if !k.Encoding && cmp.Or(k.Revision, "main") == "main" {
		unlearned = t.unlearn(k.Name)
	}
	t.mu.Lock()
	for key, m := range t.loaded {
		if strings.EqualFold(m.Name(), k.Name) || strings.EqualFold(m.Name(), k.Title()) {
			delete(t.loaded, key)
		}
	}
	clear(t.failed)
	t.mu.Unlock()
	t.checks.mu.Lock()
	clear(t.checks.looked)
	t.checks.mu.Unlock()
	if unlearned != nil {
		return fmt.Errorf("Removed %s, but failed to remove the GGUF pre-tokenizers learned from it: %w", k.Title(), unlearned)
	}
	return nil
}
