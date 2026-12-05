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

// A tokenizer kept in icebath's folder: an encoding of OpenAI's or the tokenizer files of a repository of the hub at a revision
type Kept struct {
	// Name is an encoding's name, or a repository as owner/name.
	Name string
	// An encoding or a repository of the hub
	Encoding bool
	// The revision of a repository, such as main, and the commit it was at when its files were fetched
	Revision, Commit string
	// Its files and their bytes
	Files int
	Size  int64
	// When its files were fetched
	Fetched time.Time
	// Where its files are
	Folder string
}

// What the tokenizer is listed as: its name, with the revision of a repository other than main
func (k Kept) Title() string {
	if k.Revision != "" && k.Revision != "main" {
		return k.Name + "@" + k.Revision
	}
	return k.Name
}

// The tokenizers kept in icebath's folder, by name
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

// Bytes of every tokenizer kept
func (t *Tokenizers) Size() int64 {
	var total int64
	for _, k := range t.Kept() {
		total += k.Size
	}
	return total
}

// What is wrong with a tokenizer's files: one missing, or not the bytes that were downloaded and checked, each a sentence
func (t *Tokenizers) Problems(k Kept) []string {
	r, err := readRecord(k.Folder)
	if err != nil {
		return []string{fmt.Sprintf("The download record can't be read: %s.", strings.TrimSuffix(err.Error(), "."))}
	}
	return r.problems(k.Folder)
}

// Removes a tokenizer's files, which are downloaded again the next time a model counts with it, the tokenizer loaded from them let go
func (t *Tokenizers) Remove(k Kept) error {
	within, err := filepath.Rel(t.Folder(), k.Folder)
	if err != nil || within == "." || strings.HasPrefix(within, "..") {
		return fmt.Errorf("%s is not an icebath tokenizer folder, so it was not removed.", k.Folder)
	}
	if err := os.RemoveAll(k.Folder); err != nil {
		return fmt.Errorf("The files for %s could not be removed: %w", k.Title(), err)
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
	return nil
}
