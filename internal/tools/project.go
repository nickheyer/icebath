package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Files identifying a project root directory.
var projectMarkers = []string{
	"pyproject.toml", "setup.py", "setup.cfg", "requirements.txt", "package.json", "tsconfig.json", "deno.json",
	"Cargo.toml", "go.mod", "pom.xml", "build.gradle", "build.gradle.kts", "Gemfile", "composer.json", "mix.exs",
	"pubspec.yaml", "CMakeLists.txt", "Makefile", "Dockerfile", "AGENTS.md", "CLAUDE.md", ".cursorrules",
}

// Marker filenames containing agent instructions rather than build manifests.
var contextFileNames = []string{"AGENTS.md", "CLAUDE.md", ".cursorrules"}

var (
	lockfiles   = [][2]string{{"uv.lock", "uv"}, {"poetry.lock", "poetry"}, {"Pipfile.lock", "pipenv"}}
	jsLockfiles = [][2]string{{"pnpm-lock.yaml", "pnpm"}, {"bun.lockb", "bun"}, {"bun.lock", "bun"}, {"yarn.lock", "yarn"}, {"package-lock.json", "npm"}}
	// Common verification script/target names checked in package.json and Makefiles.
	verifyTargets = []string{"test", "tests", "lint", "typecheck", "check", "build", "fmt", "format"}
)

const (
	// Maximum parent directory traversal depth when searching for project markers.
	markerDepth = 6
	// Maximum number of verification commands collected per project.
	verifyCommands = 8
	// Maximum file size read when inspecting project manifests.
	factFileBytes = 256 * 1024
)

// Project summarizes detected project metadata: root path, manifests, package managers, verification commands, and agent context files.
type Project struct {
	Root         string
	Manifests    []string
	Managers     []string
	Verify       []string
	ContextFiles []string
}

// MarkerRoot walks up from dir (up to markerDepth parents) to find the nearest directory containing a project marker,
// excluding the user's home and system temp directories. Returns "" if none is found.
func MarkerRoot(dir string) string {
	var skipped []string
	if home, err := os.UserHomeDir(); err == nil {
		skipped = append(skipped, fsx.Resolved(home))
	}
	skipped = append(skipped, fsx.Resolved(os.TempDir()))
	path := fsx.Resolved(dir)
	for depth := 0; depth <= markerDepth; depth++ {
		if !slices.Contains(skipped, path) {
			for _, marker := range projectMarkers {
				if fsx.Exists(filepath.Join(path, marker)) {
					return path
				}
			}
		}
		parent := filepath.Dir(path)
		if parent == path {
			break
		}
		path = parent
	}
	return ""
}

// ProjectRoot returns the nearest git worktree root or marker root for dir, along with the git root (if any).
func ProjectRoot(dir string) (root, git string) {
	if git = Worktree(fsx.Resolved(dir)); git != "" {
		return git, git
	}
	return MarkerRoot(dir), ""
}

// small reads a regular file up to factFileBytes, returning "" if missing, oversized, or unreadable.
func small(path string) string {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > factFileBytes {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToValidUTF8(string(data), "�"), "\ufeff")
}

// ProjectAt inspects root and returns its detected manifests, package managers, verification commands, and context files.
func ProjectAt(root string) Project {
	var verify []string
	if fsx.IsFile(filepath.Join(root, "scripts", "run_tests.sh")) {
		verify = append(verify, "scripts/run_tests.sh")
	}
	if fsx.IsFile(filepath.Join(root, "package.json")) {
		var manifest struct {
			Scripts map[string]any `json:"scripts"`
		}
		json.Unmarshal([]byte(small(filepath.Join(root, "package.json"))), &manifest)
		manager := "npm"
		for _, lockfile := range jsLockfiles {
			if fsx.IsFile(filepath.Join(root, lockfile[0])) {
				manager = lockfile[1]
				break
			}
		}
		for _, target := range verifyTargets {
			if _, ok := manifest.Scripts[target]; ok {
				verify = append(verify, manager+" run "+target)
			}
		}
	}
	if fsx.IsFile(filepath.Join(root, "pytest.ini")) || strings.Contains(small(filepath.Join(root, "pyproject.toml")), "[tool.pytest") {
		verify = append(verify, "pytest")
	}
	if makefile := small(filepath.Join(root, "Makefile")); makefile != "" {
		for _, target := range verifyTargets {
			if regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(target) + `\s*:`).MatchString(makefile) {
				verify = append(verify, "make "+target)
			}
		}
	}
	out := Project{Root: root, Manifests: []string{}, Managers: []string{}, Verify: []string{}, ContextFiles: []string{}}
	for _, marker := range projectMarkers {
		if !slices.Contains(contextFileNames, marker) && fsx.IsFile(filepath.Join(root, marker)) {
			out.Manifests = append(out.Manifests, marker)
		}
	}
	for _, lockfile := range append(slices.Clone(lockfiles), jsLockfiles...) {
		if fsx.IsFile(filepath.Join(root, lockfile[0])) && !slices.Contains(out.Managers, lockfile[1]) {
			out.Managers = append(out.Managers, lockfile[1])
		}
	}
	for _, command := range verify {
		if !slices.Contains(out.Verify, command) {
			out.Verify = append(out.Verify, command)
		}
	}
	out.Verify = out.Verify[:min(len(out.Verify), verifyCommands)]
	for _, name := range contextFileNames {
		if fsx.IsFile(filepath.Join(root, name)) {
			out.ContextFiles = append(out.ContextFiles, name)
		}
	}
	return out
}

// ProjectOf inspects the project containing dir, returning false if dir is outside any detected project.
func ProjectOf(dir string) (Project, bool) {
	root, _ := ProjectRoot(dir)
	if root == "" {
		return Project{}, false
	}
	return ProjectAt(root), true
}
