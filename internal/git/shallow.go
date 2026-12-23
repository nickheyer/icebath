package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Timeouts of read-only queries and of the parent probe's batch read.
const (
	queryWait = 10 * time.Second
	batchWait = 30 * time.Second
)

// lines runs a read-only git query in repo and returns its trimmed output lines, or nil on any failure.
func lines(ctx context.Context, repo string, args ...string) []string {
	out, ok := Output(ctx, repo, Env(ctx, nil), queryWait, args...)
	if !ok {
		return nil
	}
	return Lines(out)
}

// missingParents returns the commits among candidates whose parent objects are missing. Parents come from each commit's header
// only, since a parent line inside a commit message is prose rather than an edge.
func missingParents(ctx context.Context, repo string, candidates []string) map[string]bool {
	if len(candidates) == 0 {
		return nil
	}
	env := Env(ctx, nil)
	result, err := Run(ctx, repo, env, batchWait, []byte(strings.Join(candidates, "\n")+"\n"), "cat-file", "--batch")
	if err != nil || result.Code != 0 {
		return nil
	}
	data := []byte(result.Stdout)
	parentsOf := map[string][]string{}
	all := map[string]bool{}
	for _, candidate := range candidates {
		end := bytes.IndexByte(data, '\n')
		if end < 0 {
			return nil
		}
		header := strings.Fields(string(data[:end]))
		data = data[end+1:]
		if len(header) >= 3 && header[1] == "commit" {
			size, err := strconv.Atoi(header[2])
			if err != nil || len(data) <= size || data[size] != '\n' {
				return nil
			}
			body := data[:size]
			data = data[size+1:]
			for line := range strings.SplitSeq(string(body), "\n") {
				if line == "" {
					break
				}
				if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "parent" {
					parentsOf[candidate] = append(parentsOf[candidate], fields[1])
					all[fields[1]] = true
				}
			}
		} else if len(header) < 2 || header[1] != "missing" {
			return nil
		}
	}
	if len(all) == 0 {
		return nil
	}
	parents := slices.Sorted(maps.Keys(all))
	check, err := Run(ctx, repo, env, queryWait, []byte(strings.Join(parents, "\n")+"\n"), "cat-file", "--batch-check")
	if err != nil || check.Code != 0 {
		return nil
	}
	missing := map[string]bool{}
	for _, line := range Lines(check.Stdout) {
		if strings.HasSuffix(line, " missing") {
			missing[strings.Fields(line)[0]] = true
		}
	}
	broken := map[string]bool{}
	for commit, list := range parentsOf {
		if slices.ContainsFunc(list, func(parent string) bool { return missing[parent] }) {
			broken[commit] = true
		}
	}
	return broken
}

// shallowFile returns repo's shallow file, or empty when the repository is not shallow.
func shallowFile(ctx context.Context, repo string) string {
	found := lines(ctx, repo, "rev-parse", "--git-path", "shallow")
	if len(found) == 0 {
		return ""
	}
	path := found[0]
	if !filepath.IsAbs(path) {
		path = filepath.Join(repo, path)
	}
	if !fsx.IsFile(path) {
		return ""
	}
	return path
}

// shallowLock holds git's own shallow.lock, so a concurrent fetch writing the shallow file between this read and write fails on the
// lock instead of being overwritten. The lock stays open while held, which is how dead-lock checks see a live holder.
type shallowLock struct {
	file *os.File
	path string
}

// lockShallow takes the shallow file's lock, failing when another process holds it.
func lockShallow(shallow string) (*shallowLock, error) {
	path := shallow + ".lock"
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("the shallow lock %s is held", path)
	}
	if err != nil {
		return nil, err
	}
	if _, err := file.WriteString("icebath shallow maintenance\n"); err != nil {
		file.Close()
		os.Remove(path)
		return nil, err
	}
	return &shallowLock{file: file, path: path}, nil
}

// release closes and removes the lock.
func (l *shallowLock) release() {
	l.file.Close()
	os.Remove(l.path)
}

// writeShallow replaces the shallow file atomically.
func writeShallow(shallow, content string) error {
	return fsx.Replace(shallow, []byte(content), 0o644)
}

// grafts parses shallow file bytes into graft lines, ignoring a byte order mark.
func grafts(data []byte) []string {
	var out []string
	for line := range strings.SplitSeq(strings.TrimPrefix(string(data), "\xef\xbb\xbf"), "\n") {
		if line = strings.TrimRight(line, "\r"); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// walks reports whether every listed history walk succeeds in repo.
func walks(ctx context.Context, repo string, walks ...[]string) bool {
	for _, args := range walks {
		if len(lines(ctx, repo, args...)) == 0 {
			return false
		}
	}
	return true
}

// RepairShallow re-adds shallow boundaries for fetched tips whose parents were never fetched. A tip whose graft was pruned leaves
// the repository unwalkable, so gc, fsck, and fetch fail, and it cannot heal itself because reflog expiry runs inside the gc that
// the damage breaks. Only commits recorded as fetch tips in remote-tracking reflogs are candidates, so unrelated object loss is
// never relabelled as shallow history. It returns the number of boundaries added, restoring the original file byte for byte when
// the repaired file still does not walk.
func RepairShallow(ctx context.Context, repo string) int {
	shallow := shallowFile(ctx, repo)
	if shallow == "" {
		return 0
	}
	// Repair only when the walk the damage breaks already fails.
	if probe, err := Run(ctx, repo, Env(ctx, nil), queryWait, nil, "rev-list", "--count", "--all", "--reflog"); err != nil || probe.Code == 0 {
		return 0
	}
	lock, err := lockShallow(shallow)
	if err != nil {
		log.Debug().Err(err).Str("repo", repo).Msg("Shallow boundary repair skipped")
		return 0
	}
	defer lock.release()
	original, err := os.ReadFile(shallow)
	if err != nil {
		return 0
	}
	existing := map[string]bool{}
	for _, line := range grafts(original) {
		existing[line] = true
	}
	if len(existing) == 0 {
		return 0
	}
	tips := map[string]bool{}
	for _, entry := range lines(ctx, repo, "reflog", "show", "--all", "--format=%H%x00%gD") {
		if sha, selector, ok := strings.Cut(entry, "\x00"); ok && strings.HasPrefix(selector, "refs/remotes/") {
			tips[sha] = true
		}
	}
	candidates := slices.Sorted(maps.Keys(tips))
	var repaired []string
	for commit := range missingParents(ctx, repo, candidates) {
		if !existing[commit] {
			repaired = append(repaired, commit)
		}
	}
	if len(repaired) == 0 {
		return 0
	}
	merged := slices.Concat(grafts(original), repaired)
	slices.Sort(merged)
	if err := writeShallow(shallow, strings.Join(slices.Compact(merged), "\n")+"\n"); err != nil {
		return 0
	}
	// rev-list never takes shallow.lock, so the check and any rollback run under the same hold.
	if !walks(ctx, repo, []string{"rev-list", "--count", "--all", "--reflog"}) {
		os.WriteFile(shallow, original, 0o644)
		log.Debug().Str("repo", repo).Msg("Shallow boundary repair did not make history walkable, so the file was restored")
		return 0
	}
	log.Info().Int("count", len(repaired)).Str("repo", repo).Msg("Restored broken shallow boundaries")
	return len(repaired)
}

// PruneShallow drops shallow grafts no live ref still points at. Every depth-limited fetch appends its tip as a graft and never
// removes the previous one, so long-lived shallow checkouts accumulate grafts that break merge-base. Grafts protecting HEAD,
// FETCH_HEAD, or any ref tip stay. Remote-tracking reflogs naming a dropped graft are expired first, since they would pin it;
// reflogs users read are kept, and a prune that leaves any history walk failing is rolled back byte for byte. It returns the number
// of grafts removed.
func PruneShallow(ctx context.Context, repo string) int {
	shallow := shallowFile(ctx, repo)
	if shallow == "" {
		return 0
	}
	lock, err := lockShallow(shallow)
	if err != nil {
		log.Debug().Err(err).Str("repo", repo).Msg("Shallow graft prune skipped")
		return 0
	}
	defer lock.release()
	original, err := os.ReadFile(shallow)
	if err != nil {
		return 0
	}
	current := grafts(original)
	if len(current) == 0 {
		return 0
	}
	live := map[string]bool{}
	for _, args := range [][]string{{"rev-parse", "HEAD"}, {"rev-parse", "--verify", "--quiet", "FETCH_HEAD"},
		{"for-each-ref", "--format=%(objectname)"}} {
		for _, sha := range lines(ctx, repo, args...) {
			live[sha] = true
		}
	}
	var keep []string
	dropped := map[string]bool{}
	for _, graft := range current {
		if live[graft] {
			keep = append(keep, graft)
		} else {
			dropped[graft] = true
		}
	}
	slices.Sort(keep)
	keep = slices.Compact(keep)
	if len(dropped) == 0 {
		return 0
	}
	env := Env(ctx, nil)
	for _, ref := range lines(ctx, repo, "for-each-ref", "--format=%(refname)", "refs/remotes/") {
		if slices.ContainsFunc(lines(ctx, repo, "reflog", "show", "--format=%H", ref), func(sha string) bool { return dropped[sha] }) {
			Run(ctx, repo, env, queryWait, nil, "reflog", "expire", "--expire=now", ref)
		}
	}
	content := ""
	if len(keep) > 0 {
		content = strings.Join(keep, "\n") + "\n"
	}
	if err := writeShallow(shallow, content); err != nil {
		return 0
	}
	if !walks(ctx, repo, []string{"rev-list", "--count", "HEAD"}, []string{"rev-list", "--count", "--all"},
		[]string{"rev-list", "--count", "--all", "--reflog"}) {
		os.WriteFile(shallow, original, 0o644)
		log.Debug().Str("repo", repo).Msg("Shallow graft prune broke a history walk, so the grafts were restored")
		return 0
	}
	removed := len(current) - len(keep)
	log.Info().Int("count", removed).Str("repo", repo).Msg("Pruned stale shallow grafts")
	return removed
}
