package places

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Holder is the relative directory within a project directory where local extensions live.
const Holder = ".icebath/plugins"

// Metadata directories for other agents' plugin formats that are skipped during discovery.
var foreign = []string{".claude-plugin", ".codex-plugin", ".cursor-plugin", ".devin-plugin", ".kimi-plugin"}

// Manifest filenames that identify an extension directory.
var manifests = []string{"extension.yaml", "plugin.json", ".claude-plugin/plugin.json"}

// Found describes an extension directory discovered in a project.
type Found struct {
	// Dir is the resolved extension directory, and Name is its directory name (which must match the manifest name).
	Dir, Name string
	// Holder is the plugins directory containing the extension, and At is the project directory containing Holder.
	Holder, At string
	// Category is the optional parent category directory name, or empty if directly inside Holder.
	Category string
}

// Refused describes a discovered directory that was skipped, along with a user-facing reason.
type Refused struct {
	Dir, Why string
}

// Root returns the resolved git repository root containing folder, or the resolved folder itself if not in a repository.
func Root(folder string) string {
	folder = fsx.Resolved(folder)
	for dir := folder; ; dir = filepath.Dir(dir) {
		if fsx.Lexists(filepath.Join(dir, ".git")) {
			return dir
		}
		if parent := filepath.Dir(dir); parent == dir {
			return folder
		}
	}
}

// Find discovers project extensions in .icebath/plugins directories walking up from folder to root (innermost first),
// sorted by name at each level. Shadowed extensions, symlinks escaping root, and group/world-writable directories are returned in refused.
func Find(folder, root string) ([]Found, []Refused) {
	folder, root = fsx.Resolved(folder), fsx.Resolved(root)
	if !fsx.Within(folder, root) {
		root = folder
	}
	var found []Found
	var refused []Refused
	named := map[string]string{}
	for dir := folder; ; dir = filepath.Dir(dir) {
		for _, f := range level(dir, root, &refused) {
			if nearer, taken := named[f.Name]; taken {
				refused = append(refused, Refused{Dir: f.Dir, Why: "Overridden by a closer extension named " + f.Name +
					" at " + nearer + "."})
				continue
			}
			named[f.Name] = f.Dir
			found = append(found, f)
		}
		if dir == root || filepath.Dir(dir) == dir {
			break
		}
	}
	return found, refused
}

// level collects valid extensions from a single .icebath/plugins directory under dir.
func level(dir, root string, refused *[]Refused) []Found {
	holder := filepath.Join(dir, filepath.FromSlash(Holder))
	if _, err := os.Lstat(holder); err != nil {
		return nil
	}
	real, ok := inside(holder, root, refused)
	if !ok {
		return nil
	}
	for _, folder := range []string{filepath.Dir(real), real} {
		if who, err := Others(folder); err == nil && who != "" {
			*refused = append(*refused, Refused{Dir: holder, Why: strs.Capital(who) + " can modify " + folder +
				" and add untrusted code to project extensions."})
			return nil
		}
	}
	var out []Found
	for _, entry := range entries(real) {
		child := filepath.Join(real, entry)
		if holds(child) {
			if f, ok := extension(child, entry, "", holder, dir, root, refused); ok {
				out = append(out, f)
			}
			continue
		}
		category, ok := inside(child, root, refused)
		if !ok || !isDir(category) {
			continue
		}
		for _, nested := range entries(category) {
			inner := filepath.Join(category, nested)
			if holds(inner) {
				if f, ok := extension(inner, nested, entry, holder, dir, root, refused); ok {
					out = append(out, f)
				}
			}
		}
	}
	return out
}

// extension validates a single extension directory within root and checks its write permissions.
func extension(dir, name, category, holder, at, root string, refused *[]Refused) (Found, bool) {
	real, ok := inside(dir, root, refused)
	if !ok {
		return Found{}, false
	}
	if who, err := Others(real); err != nil || who != "" {
		why := strs.Capital(who) + " can modify this directory and add untrusted code."
		if err != nil {
			why = "Cannot check write permissions: " + err.Error()
		}
		*refused = append(*refused, Refused{Dir: dir, Why: why})
		return Found{}, false
	}
	return Found{Dir: real, Name: name, Holder: holder, At: at, Category: category}, true
}

// inside resolves symlinks for path and verifies the target stays within root.
func inside(path, root string, refused *[]Refused) (string, bool) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		*refused = append(*refused, Refused{Dir: path, Why: "Cannot read path: " + err.Error()})
		return "", false
	}
	if !fsx.Within(real, root) {
		*refused = append(*refused, Refused{Dir: path, Why: "Symlink points outside the project to " + real + "."})
		return "", false
	}
	return real, true
}

// entries returns sorted subdirectory names in dir, skipping dunder directories and foreign plugin metadata directories.
func entries(dir string) []string {
	list, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range list {
		name := entry.Name()
		if strings.HasPrefix(name, "__") && strings.HasSuffix(name, "__") || slices.Contains(foreign, name) {
			continue
		}
		if entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 && isDir(filepath.Join(dir, name)) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// holds reports whether dir contains an extension manifest file.
func holds(dir string) bool {
	return slices.ContainsFunc(manifests, func(name string) bool { return fsx.Lexists(filepath.Join(dir, filepath.FromSlash(name))) })
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// Others returns a user-facing description of who besides the owner can modify path, or empty if restricted to the owner or missing.
func Others(path string) (string, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return others(path, info)
}
