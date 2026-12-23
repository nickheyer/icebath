package server

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// A gate can be made to pass by rewriting the check it runs, so /goal gate add --freeze fixes files or folders as they are when the
// gate is added: each path gets a digest of its content, and a path whose digest differs later fails the gate without running it.

const (
	// freezeMostEntries caps the entries a frozen folder may hold, which bounds one digest pass at every turn boundary.
	freezeMostEntries = 10_000
	// freezeListing bounds the command that lists a frozen folder in an environment whose files are not on this computer.
	freezeListing = 2 * time.Minute
	// freezeCleanup bounds the removal of a frozen gate's bytecode folder in such an environment.
	freezeCleanup = 30 * time.Second
	// freezeCachePrefix is the environment variable that sends Python's compiled bytecode to a private folder, so a frozen gate never
	// loads a cache file planted beside an unchanged source file.
	freezeCachePrefix = "PYTHONPYCACHEPREFIX"
)

// freezeSkipped lists cache folders a check rewrites on every run. They are left out of a frozen folder's digest, and a frozen gate
// never reads them (freezeCachePrefix).
var freezeSkipped = []string{"__pycache__", ".pytest_cache", ".mypy_cache", ".ruff_cache"}

// errFrozenGone reports a frozen path that no longer exists.
var errFrozenGone = errors.New("no such file or folder")

// frozenEntry is one entry under a frozen folder: its kind (file, dir, link or special), its slash-separated path under the folder,
// and its value (a file's SHA-256, a link's target).
type frozenEntry struct {
	kind, rel, value string
}

// frozenFolder hashes entries in path order, so an added, removed, retyped or edited entry anywhere changes the digest.
func frozenFolder(entries []frozenEntry) string {
	slices.SortFunc(entries, func(a, b frozenEntry) int { return strings.Compare(a.rel, b.rel) })
	h := sha256.New()
	for _, entry := range entries {
		fmt.Fprintf(h, "%s\x00%s\x00%s\n", entry.kind, entry.rel, entry.value)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// frozenDigests returns the digest of every path, each relative to the session folder, read where the session's commands run. When
// adding, a folder holding a repository or a symbolic link is refused: what a link points to lies outside the snapshot, and a
// repository's hooks run code yet change on every commit.
func (a *Agent) frozenDigests(ctx context.Context, r *run, paths []string, adding bool) (map[string]string, error) {
	if a.terminal == nil {
		return nil, errors.New("Frozen paths cannot be read because no terminal backend is configured.")
	}
	dir, err := a.sessionDir(ctx, r)
	if err != nil {
		return nil, err
	}
	lease, err := a.terminal.Acquire(ctx, a.settings(r), r.sessionID(), dir)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	out := make(map[string]string, len(paths))
	for _, name := range paths {
		var digest string
		if lease.Env.HostFiles() {
			root := filepath.FromSlash(name)
			if !filepath.IsAbs(root) {
				root = filepath.Join(dir, root)
			}
			digest, err = hostDigest(root, name, adding)
		} else {
			digest, err = envDigest(ctx, lease, dir, name, adding)
		}
		if err != nil {
			return nil, fmt.Errorf("Cannot freeze %s: %w", name, err)
		}
		out[name] = digest
	}
	return out, nil
}

// frozenNames cleans the paths given to /goal gate add --freeze, keeping the first of any repeated one.
func frozenNames(given []string) ([]string, error) {
	var names []string
	for _, name := range given {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, errors.New("Each frozen path must name a file or folder in the session folder.")
		}
		if name = path.Clean(filepath.ToSlash(name)); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names, nil
}

// frozenEnv returns what a frozen gate's command runs with: a fresh private folder for compiled Python bytecode, since cache folders
// are outside the digest and a planted cache file beside an unchanged source would be loaded instead of the source. The folder is
// removed once the command ran, and a folder that cannot be made fails the gate.
func frozenEnv(ctx context.Context, gate goalGate) commandExtra {
	if len(gate.Frozen) == 0 {
		return nil
	}
	return func(env terminal.Environment) (map[string]string, func(), error) {
		base := env.TempDir()
		if env.HostFiles() {
			if base == "" {
				base = os.TempDir()
			}
			folder, err := os.MkdirTemp(base, "icebath-gate-")
			if err != nil {
				return nil, nil, fmt.Errorf("the private bytecode folder could not be made: %w", err)
			}
			return map[string]string{freezeCachePrefix: folder}, func() {
				if err := os.RemoveAll(folder); err != nil {
					log.Debug().Str("folder", folder).Err(err).Msg("Could not remove a frozen gate's bytecode folder")
				}
			}, nil
		}
		folder := path.Join(cmp.Or(base, "/tmp"), "icebath-gate-"+strs.Random(12))
		return map[string]string{freezeCachePrefix: folder}, func() {
			// The command may have been stopped by ctx, so the folder is removed under a bound of its own.
			bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), freezeCleanup)
			defer cancel()
			if _, err := env.Execute(bounded, "rm -rf -- "+strs.Quote(folder), terminal.Exec{Timeout: freezeCleanup, Raw: true}); err != nil {
				log.Debug().Str("folder", folder).Err(err).Msg("Could not remove a frozen gate's bytecode folder")
			}
		}, nil
	}
}

// changedFrozen returns the frozen paths of gate whose content differs from the digest taken when the gate was added, a vanished or
// unreadable one included.
func (a *Agent) changedFrozen(ctx context.Context, r *run, gate goalGate) []string {
	if len(gate.Frozen) == 0 {
		return nil
	}
	names := slices.Sorted(func(yield func(string) bool) {
		for name := range gate.Frozen {
			if !yield(name) {
				return
			}
		}
	})
	var changed []string
	for _, name := range names {
		now, err := a.frozenDigests(ctx, r, []string{name}, false)
		if err != nil || now[name] != gate.Frozen[name] {
			changed = append(changed, name)
		}
	}
	return changed
}

// hostDigest hashes root on this computer: a file's content, or every entry under a folder read without following links.
func hostDigest(root, name string, adding bool) (string, error) {
	resolved, err := fsx.Real(root)
	if errors.Is(err, fs.ErrNotExist) {
		return "", errFrozenGone
	}
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	switch {
	case info.Mode().IsRegular():
		return fileDigest(resolved)
	case !info.IsDir():
		return "", errors.New("it is neither a regular file nor a folder")
	}
	var entries []frozenEntry
	err = filepath.WalkDir(resolved, func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if at == resolved {
			return nil
		}
		rel, err := filepath.Rel(resolved, at)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if len(entries) >= freezeMostEntries {
			return fmt.Errorf("%s holds more than %d entries. Freeze a narrower path.", name, freezeMostEntries)
		}
		if adding && entry.Name() == ".git" {
			return fmt.Errorf("%s contains a repository (%s). Freeze the test files, not the repository.", name, rel)
		}
		switch kind := entry.Type(); {
		case kind&fs.ModeSymlink != 0:
			if adding {
				return fmt.Errorf("%s contains a symbolic link (%s). Freeze the path it points to instead.", name, rel)
			}
			target, err := os.Readlink(at)
			if err != nil {
				return err
			}
			entries = append(entries, frozenEntry{"link", rel, target})
		case kind.IsDir():
			if slices.Contains(freezeSkipped, entry.Name()) {
				return filepath.SkipDir
			}
			entries = append(entries, frozenEntry{"dir", rel, ""})
		case kind.IsRegular():
			sum, err := fileDigest(at)
			if err != nil {
				return err
			}
			entries = append(entries, frozenEntry{"file", rel, sum})
		default:
			entries = append(entries, frozenEntry{"special", rel, ""})
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return frozenFolder(entries), nil
}

// fileDigest returns the SHA-256 of a regular file. The check runs on the opened file, so an entry swapped for a pipe after the walk
// read it is refused instead of blocking the pass.
func fileDigest(at string) (string, error) {
	file, _, err := openRegular(at)
	if err != nil {
		return "", err
	}
	defer file.Close()
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// envDigest hashes name, relative to dir, inside an environment whose files are not on this computer, such as a remote host. One
// command lists the entries with their content digests in the same shape hostDigest reads them, and the digest is taken here.
func envDigest(ctx context.Context, lease *terminal.Lease, dir, name string, adding bool) (string, error) {
	prune := make([]string, len(freezeSkipped))
	for i, skipped := range freezeSkipped {
		prune[i] = "-name " + strs.Quote(skipped)
	}
	script := `sum() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; elif command -v shasum >/dev/null 2>&1; then ` +
		`shasum -a 256 "$1"; else openssl dgst -sha256 -r "$1"; fi | cut -d' ' -f1; }
p=` + strs.Quote(name) + `
if [ ! -e "$p" ]; then echo gone; exit 0; fi
if [ -f "$p" ]; then printf 'file\t\t%s\n' "$(sum "$p")"; exit 0; fi
if [ ! -d "$p" ]; then echo special; exit 0; fi
cd -P -- "$p" || exit 3
find . -mindepth 1 \( -type d \( ` + strings.Join(prune, " -o ") + ` \) \) -prune -o -print | LC_ALL=C sort | while IFS= read -r e; do
  r=${e#./}
  if [ -L "$e" ]; then printf 'link\t%s\t%s\n' "$r" "$(readlink "$e")"
  elif [ -d "$e" ]; then printf 'dir\t%s\t\n' "$r"
  elif [ -f "$e" ]; then printf 'file\t%s\t%s\n' "$r" "$(sum "$e")"
  else printf 'special\t%s\t\n' "$r"; fi
done`
	result, err := lease.Env.Execute(ctx, script, terminal.Exec{Cwd: lease.Folder(dir), Timeout: freezeListing, Raw: true})
	switch {
	case err != nil:
		return "", err
	case result.TimedOut:
		return "", errors.New("listing it took too long")
	case result.Code != 0:
		return "", fmt.Errorf("listing it failed with exit code %d", result.Code)
	}
	var entries []frozenEntry
	lines := bufio.NewScanner(strings.NewReader(result.Output))
	lines.Buffer(make([]byte, 64<<10), 1<<20)
	for lines.Scan() {
		line := lines.Text()
		switch {
		case line == "gone" && entries == nil:
			return "", errFrozenGone
		case line == "special" && entries == nil:
			return "", errors.New("it is neither a regular file nor a folder")
		}
		kind, rest, ok := strings.Cut(line, "\t")
		rel, value, ok2 := strings.Cut(rest, "\t")
		if !ok || !ok2 || !slices.Contains([]string{"file", "dir", "link", "special"}, kind) {
			return "", errors.New("its listing could not be read")
		}
		// A file whose digest came back empty would read as unchanged whatever it holds later.
		if kind == "file" && value == "" {
			return "", errors.New("the environment has no command that computes a SHA-256 digest (sha256sum, shasum or openssl)")
		}
		if rel == "" && kind == "file" {
			return value, nil
		}
		if len(entries) >= freezeMostEntries {
			return "", fmt.Errorf("%s holds more than %d entries. Freeze a narrower path.", name, freezeMostEntries)
		}
		if adding && path.Base(rel) == ".git" {
			return "", fmt.Errorf("%s contains a repository (%s). Freeze the test files, not the repository.", name, rel)
		}
		if adding && kind == "link" {
			return "", fmt.Errorf("%s contains a symbolic link (%s). Freeze the path it points to instead.", name, rel)
		}
		entries = append(entries, frozenEntry{kind, rel, value})
	}
	if err := lines.Err(); err != nil {
		return "", err
	}
	return frozenFolder(entries), nil
}
