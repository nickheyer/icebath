package packages

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	packagesconfig "github.com/lotekrelay/icebath/v2/internal/packages/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Prefix for entries deferred for deletion because they were in use during publish.
const setAside = ".reclaim-"

// store manages published package entries, cached archive downloads, and staging directories.
type store struct {
	home     string
	root     string
	partials string
	// Content-addressed artifact mirrors tried in order after an artifact's own source fails.
	mirrors []string
}

func (h *Packages) store() *store {
	root := h.storeRoot()
	if fsx.IsDir(root) {
		h.claimed.Do(func() { owner(root) })
	}
	return &store{home: h.dir(), root: root, partials: h.partials(), mirrors: h.config.GetStringSlice(packagesconfig.Mirrors)}
}

// makeHomeDir makes dir, giving any new immediate subfolder of home the same mode as home so folders created after startup match the
// configured home mode instead of umask 0755.
func makeHomeDir(home, dir string) error {
	if home != "" {
		if rel, err := filepath.Rel(home, dir); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			first, _, _ := strings.Cut(rel, string(filepath.Separator))
			child := filepath.Join(home, first)
			if info, err := os.Lstat(home); err == nil && info.IsDir() {
				mode := info.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
				if err := os.Mkdir(child, mode.Perm()); err == nil && runtime.GOOS != "windows" {
					_ = os.Chmod(child, mode)
				}
			}
		}
	}
	return os.MkdirAll(dir, 0o777)
}

func (s *store) entry(name string) string { return filepath.Join(s.root, name) }

// scratch creates a temporary staging directory inside the store and returns a cleanup function.
func (s *store) scratch() (string, func(), error) {
	if err := makeHomeDir(s.home, s.root); err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp(s.root, ".staging-")
	if err != nil {
		return "", nil, err
	}
	return dir, func() { removeQuiet(dir) }, nil
}

// publish atomically moves staged to name, accepting an entry published concurrently.
func (s *store) publish(staged, name string) error {
	target := s.entry(name)
	delay := 500 * time.Millisecond
	for range 5 {
		if err := os.Rename(staged, target); err == nil || fsx.IsDir(target) {
			return nil
		}
		time.Sleep(delay)
		delay *= 2
	}
	if err := os.Rename(staged, target); err != nil && !fsx.IsDir(target) {
		return err
	}
	return nil
}

// Lock file guarding mutations to a store or Python environment root.
const installLock = ".install.lock"

// lock acquires the store install lock, displaying a status message if another install is in progress. Both waits end when ctx ends,
// so a run stops waiting for another install once its call ends or its server stops.
func (s *store) lock(ctx context.Context, r Reporter) (func(), error) {
	if err := makeHomeDir(s.home, s.root); err != nil {
		return nil, err
	}
	path := filepath.Join(s.root, installLock)
	release, err := fsx.Lock(ctx, path, 2*time.Second)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		return release, err
	}
	reporter(r).Status("Waiting for another icebath install to finish...")
	return fsx.Lock(ctx, path, -1)
}

// take copies a pre-fetched image archive to dest and verifies its SHA-256 digest.
func (s *store) take(from, dest, sha string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := fsx.Copy(from, dest); err != nil {
		return err
	}
	if got, err := fsx.Digest(dest); err != nil || got != strings.ToLower(sha) {
		os.Remove(dest)
		return Failure(filepath.Base(dest), "Image archive "+from+" does not match the pinned digest.",
			"Pull the current icebath image and recreate the container.")
	}
	return nil
}

// fetch retrieves pinned artifacts into the hash-keyed cache, using local image archives before downloading.
func (s *store) fetch(ctx context.Context, env httpx.Env, artifacts Archives, scratch string, progress Progress) ([]string, error) {
	var sources []Source
	for _, a := range artifacts {
		if err := paused(ctx); err != nil {
			return nil, err
		}
		entry := s.entry("fetch-" + a.SHA256)
		dest := ""
		if items, err := os.ReadDir(entry); err == nil && len(items) == 1 && fsx.IsFile(filepath.Join(entry, items[0].Name())) {
			dest = filepath.Join(entry, items[0].Name())
		} else {
			if fsx.Lexists(entry) {
				if err := removeTree(entry); err != nil {
					return nil, err
				}
			}
			dest = filepath.Join(scratch, "fetch-"+a.SHA256, a.URL[strings.LastIndex(a.URL, "/")+1:])
			if from := carried(a.SHA256); from != "" {
				if err := s.take(from, dest, a.SHA256); err != nil {
					return nil, err
				}
				// Published alongside downloaded entries below.
				sources = append(sources, Source{URL: a.URL, Dest: dest, SHA256: a.SHA256})
				continue
			}
		}
		source, err := pinnedSource(env, s.home, a.URL, dest, a.SHA256, s.mirrors)
		if err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	byDest := map[string]string{}
	for i, source := range sources {
		byDest[source.Dest] = artifacts[i].URL
	}
	tick := func(done, total int64, coverage []Coverage) error {
		if progress == nil {
			return nil
		}
		mapped := make([]Coverage, len(coverage))
		for i, c := range coverage {
			mapped[i] = Coverage{Key: byDest[c.Key], Ranges: c.Ranges}
		}
		return progress(done, total, mapped)
	}
	_, runErr := (&Download{Sources: sources, Partials: s.partials, Env: env, home: s.home}).Run(ctx, tick)
	for _, source := range sources {
		if fsx.Within(source.Dest, scratch) && fsx.IsFile(source.Dest) {
			if err := s.publish(filepath.Dir(source.Dest), "fetch-"+source.SHA256); err != nil {
				return nil, err
			}
		}
	}
	if runErr != nil {
		return nil, runErr
	}
	out := make([]string, len(sources))
	for i, source := range sources {
		out[i] = filepath.Join(s.entry("fetch-"+source.SHA256), filepath.Base(source.Dest))
	}
	return out, nil
}

// remove deletes an entry with retries for transient file locks.
func (s *store) remove(name string, attempts int) error {
	entry := s.entry(name)
	for attempt := range attempts {
		st, err := os.Lstat(entry)
		if err != nil {
			return nil
		}
		if st.Mode()&fs.ModeSymlink != 0 || !st.IsDir() {
			err = os.Remove(entry)
		} else {
			err = os.RemoveAll(entry)
		}
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		if attempt == attempts-1 {
			return err
		}
		time.Sleep(time.Duration(200*(attempt+1)) * time.Millisecond)
	}
	return nil
}

// discard deletes an entry or renames it with setAside for later cleanup if still open.
func (s *store) discard(name string) {
	err := s.remove(name, 5)
	if err == nil {
		return
	}
	if rerr := os.Rename(s.entry(name), s.entry(setAside+strs.Random(16))); rerr != nil {
		log.Warn().Msgf("could not remove or defer %s: %s", name, err)
		return
	}
	log.Warn().Msgf("%s is in use (%s), so it is deleted at the next install or /programs clean", name, err)
}

// reclaim deletes deferred setAside entries that are no longer locked and returns the count removed.
func (s *store) reclaim() int {
	items, _ := os.ReadDir(s.root)
	removed := 0
	for _, item := range items {
		if strings.HasPrefix(item.Name(), setAside) && s.remove(item.Name(), 1) == nil {
			removed++
		}
	}
	return removed
}

// treeDigest computes a deterministic SHA-256 over relative paths and contents, skipping desktop metadata and __pycache__.
func treeDigest(root string) (string, error) {
	type item struct{ rel, path string }
	var items []item
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		link := d.Type()&fs.ModeSymlink != 0 || junction(path)
		switch {
		case link:
			items = append(items, item{filepath.ToSlash(rel), path})
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		case d.IsDir() && d.Name() == "__pycache__":
			return fs.SkipDir
		case d.IsDir():
			return nil
		case metadata(path):
			return nil
		}
		items = append(items, item{filepath.ToSlash(rel), path})
		return nil
	})
	if err != nil {
		return "", err
	}
	slices.SortFunc(items, func(a, b item) int { return strings.Compare(a.rel, b.rel) })
	h := sha256.New()
	buf := make([]byte, chunk)
	for _, it := range items {
		h.Write([]byte(it.rel))
		h.Write([]byte{0})
		if st, err := os.Lstat(it.path); err == nil && (st.Mode()&fs.ModeSymlink != 0 || junction(it.path)) {
			target, err := os.Readlink(it.path)
			if err != nil {
				return "", err
			}
			h.Write([]byte(target))
			continue
		}
		f, err := os.Open(it.path)
		if err != nil {
			return "", err
		}
		_, err = io.CopyBuffer(h, f, buf)
		f.Close()
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
