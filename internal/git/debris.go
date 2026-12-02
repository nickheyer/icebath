package git

import (
	"context"
	"encoding/csv"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Age past which a lock or a temp file git writes is taken as left by a git that died: a healthy fetch is done in minutes
const StaleAge = 10 * time.Minute

// Index locks of the object store a killed git leaves, each failing every later write of its file
var objectLocks = []string{
	"objects/info/commit-graph.lock",
	"objects/info/commit-graphs/commit-graph-chain.lock",
	"objects/pack/multi-pack-index.lock",
	"objects/pack/multi-pack-index.d/multi-pack-index-chain.lock",
}

// Temp files git writes in objects/pack and renames away once a write succeeds
var tempPacks = []string{"tmp_pack_", "tmp_idx_", "tmp_rev_", "tmp_mtimes_", ".tmp-"}

// Temp a split commit graph write killed before its rename leaves in objects/info/commit-graphs
const tempGraph = "tmp_graph_"

// Whether a process name is git or one of its helpers, such as git-remote-https
func program(name string) bool {
	name = strings.TrimSpace(name)
	if i := strings.LastIndexAny(name, `\/`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.TrimSuffix(strings.ToLower(name), ".exe")
	return name == "git" || strings.HasPrefix(name, "git-")
}

// Whether any git may be running on this machine, true whenever the look cannot tell
func Running() bool {
	switch runtime.GOOS {
	case "linux", "android":
		entries, err := os.ReadDir("/proc")
		if err != nil {
			log.Debug().Err(err).Msg("git process scan failed; assuming git may be running")
			return true
		}
		for _, entry := range entries {
			if strings.Trim(entry.Name(), "0123456789") != "" {
				continue
			}
			if name, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "comm")); err == nil && program(string(name)) {
				return true
			}
		}
		return false
	case "windows":
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		out, err := proc.Helper(ctx, nil, "tasklist", "/FO", "CSV", "/NH").Output()
		if err != nil {
			log.Debug().Err(err).Msg("git process probe failed; assuming git may be running")
			return true
		}
		records, err := csv.NewReader(strings.NewReader(strings.ToValidUTF8(string(out), "�"))).ReadAll()
		if err != nil {
			return true
		}
		return slices.ContainsFunc(records, func(record []string) bool { return len(record) > 0 && program(record[0]) })
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := proc.Helper(ctx, nil, "pgrep", `^git(-.*|\.exe)?$`).Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
		return false
	}
	if err != nil {
		log.Debug().Err(err).Msg("git process probe failed; assuming git may be running")
	}
	return true
}

// Removes the files the candidates name that are older than the age, skipping all of them while any git runs; the paths removed
func sweep(dir string, age time.Duration, skip string, candidates func() []string) []string {
	if !fsx.IsDir(dir) {
		return nil
	}
	if Running() {
		log.Debug().Msg(skip)
		return nil
	}
	cutoff := time.Now().Add(-age)
	var removed []string
	for _, path := range candidates() {
		info, err := os.Stat(path)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				log.Warn().Err(err).Msg("Could not clear " + path + " (skipping)")
			}
			continue
		}
		if !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
			continue
		}
		if runtime.GOOS == "windows" {
			os.Chmod(path, 0o666)
		}
		if err := os.Remove(path); err != nil {
			log.Warn().Err(err).Msg("Could not clear " + path + " (skipping)")
			continue
		}
		removed = append(removed, path)
		log.Info().Int64("bytes", info.Size()).Msg("Removed aborted-write git debris " + path)
	}
	return removed
}

// Pack folder of a checkout or of a bare repository
func packDir(repo string) string {
	if fsx.IsDir(filepath.Join(repo, ".git")) {
		return filepath.Join(repo, ".git", "objects", "pack")
	}
	return filepath.Join(repo, "objects", "pack")
}

// Removes the temp packs of aborted transfers and the temps of killed commit graph writes, older than the age, of a checkout or a bare
// repository while no git runs; the paths removed
func SweepTemp(repo string, age time.Duration) []string {
	packs := packDir(repo)
	graphs := filepath.Join(filepath.Dir(packs), "info", "commit-graphs")
	return sweep(packs, age, "git process running; skipping tmp-pack sweep", func() []string {
		var found []string
		for _, spec := range []struct {
			dir      string
			prefixes []string
		}{{packs, tempPacks}, {graphs, []string{tempGraph}}} {
			entries, _ := os.ReadDir(spec.dir)
			for _, entry := range entries {
				if slices.ContainsFunc(spec.prefixes, func(prefix string) bool { return strings.HasPrefix(entry.Name(), prefix) }) {
					found = append(found, filepath.Join(spec.dir, entry.Name()))
				}
			}
		}
		return found
	})
}

// Removes the stale index locks of the object store under a git folder while no git runs; the paths removed
func SweepObjectLocks(gitDir string) []string {
	return sweep(gitDir, StaleAge, "git process running; skipping stale-lock sweep", func() []string {
		paths := make([]string, len(objectLocks))
		for i, name := range objectLocks {
			paths[i] = filepath.Join(gitDir, filepath.FromSlash(name))
		}
		return paths
	})
}

// Gives every pack of a partial clone without a promisor marker one, so git fetches the objects it lacks rather than failing; how many
// were marked
func MarkPromisor(repo string) int {
	packs, _ := filepath.Glob(filepath.Join(packDir(repo), "pack-*.pack"))
	marked := 0
	for _, pack := range packs {
		marker := strings.TrimSuffix(pack, filepath.Ext(pack)) + ".promisor"
		f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
		if err != nil {
			if !errors.Is(err, fs.ErrExist) {
				log.Warn().Err(err).Msg("Could not mark " + pack + " as a partial-clone pack")
			}
			continue
		}
		f.Close()
		marked++
	}
	if marked > 0 {
		log.Info().Int("count", marked).Str("repo", repo).Msg("Marked partial-clone packs")
	}
	return marked
}
