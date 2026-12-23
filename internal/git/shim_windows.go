//go:build windows

package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// shimProbe bounds the git --version run that tells a working git from a broken launcher shim.
const shimProbe = 15 * time.Second

// shimGuard is the phrase the Git for Windows launcher shim prints when it cannot find the real git and refuses to start itself again.
const shimGuard = "fork bomb"

// shimPrefixes are the MSYS2 prefixes a Git for Windows tree keeps its real git under, newest layout first.
var shimPrefixes = []string{"clangarm64", "ucrt64", "mingw64", "mingw32"}

// shims remembers, for each git executable resolved, the git to run in its place, so each one is probed once per process. Its map
// is made on the first write.
var shims struct {
	mu    sync.Mutex
	found map[string]*shimmed
}

// shimmed is the probed replacement of one resolved git: the git itself when it works, else the real git found for it.
type shimmed struct {
	once sync.Once
	run  string
}

// unshim returns the git to run for exe. Git for Windows ships two small launcher shims, bin\git.exe and cmd\git.exe, that start the
// real <prefix>\libexec\git-core\git.exe. When a shim cannot find it, every git command dies with the launcher's guard message while the
// real git works when started directly, so a shim that fails that way is replaced by the first real git that runs cleanly: its own
// tree's, another Git for Windows tree on the search path, or a standard install. Without one the shim stays, and the caller reports
// its failure.
func unshim(exe string, env map[string]string) string {
	if !filepath.IsAbs(exe) {
		if found, err := exec.LookPath(exe); err == nil {
			exe = found
		}
	}
	key := strings.ToLower(fsx.Resolved(exe))
	shims.mu.Lock()
	entry, ok := shims.found[key]
	if !ok {
		entry = &shimmed{}
		if shims.found == nil {
			shims.found = map[string]*shimmed{}
		}
		shims.found[key] = entry
	}
	shims.mu.Unlock()
	entry.once.Do(func() {
		entry.run = exe
		if clean, ran := shimProbes(exe, env); clean || !ran {
			return
		}
		for _, candidate := range shimCandidates(exe, env) {
			if clean, ran := shimProbes(candidate, env); clean && ran {
				log.Warn().Str("shim", exe).Str("git", candidate).Msg("The git on the search path is a Git for Windows launcher that " +
					"cannot find the real git, so icebath runs the real git directly")
				entry.run = candidate
				return
			}
		}
		log.Warn().Str("shim", exe).Msg("The git on the search path is a Git for Windows launcher that cannot find the real git, and no " +
			"working git was found to run instead")
	})
	return entry.run
}

// shimProbes runs exe --version and reports whether it ran without the launcher's guard message, and whether it ran at all. A probe
// that cannot run disqualifies a candidate like a guard hit.
func shimProbes(exe string, env map[string]string) (clean, ran bool) {
	ctx, cancel := context.WithTimeout(context.Background(), shimProbe)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--version")
	cmd.Env = proc.Environ(env)
	proc.HideWindow(cmd)
	out, err := cmd.CombinedOutput()
	if strings.Contains(strings.ToLower(string(out)), shimGuard) {
		return false, true
	}
	return err == nil, err == nil
}

// shimCandidates lists the real git executables that may stand in for the shim exe, in order: the shim's own tree, the trees of the
// other git executables on the search path, then Git for Windows installed for every account or for this one. Only existing files are
// listed, each once.
func shimCandidates(exe string, env map[string]string) []string {
	trees := []string{filepath.Dir(filepath.Dir(exe))}
	for _, dir := range filepath.SplitList(searchPath(env, "")) {
		if dir != "" && filepath.IsAbs(dir) && fsx.IsFile(filepath.Join(dir, "git.exe")) {
			trees = append(trees, filepath.Dir(dir))
		}
	}
	for _, base := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramW6432")} {
		if base != "" {
			trees = append(trees, filepath.Join(base, "Git"))
		}
	}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		trees = append(trees, filepath.Join(local, "Programs", "Git"))
	}
	var out []string
	seen := map[string]bool{}
	for _, tree := range trees {
		for _, prefix := range shimPrefixes {
			candidate := filepath.Join(tree, prefix, "libexec", "git-core", "git.exe")
			if key := strings.ToLower(candidate); !seen[key] && fsx.IsFile(candidate) {
				seen[key] = true
				out = append(out, candidate)
			}
		}
	}
	return out
}
