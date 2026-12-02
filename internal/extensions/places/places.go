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

// Folder inside a folder of a project its extensions are kept in, as alpha names it
const Holder = ".icebath/plugins"

// Folders inside a folder of extensions that are never extensions: those of the manifests of other agents' plugins, as alpha skips them
var foreign = []string{".claude-plugin", ".codex-plugin", ".cursor-plugin", ".devin-plugin", ".kimi-plugin"}

// Files that make a folder an extension's: icebath's manifest, or one of the Agent Plugins format at the top or in .claude-plugin
var manifests = []string{"extension.yaml", "plugin.json", ".claude-plugin/plugin.json"}

// An extension's folder found in a project
type Found struct {
	// Folder of the extension, whole and with its links followed, and the name of its folder, which its manifest must name it by
	Dir, Name string
	// Folder of extensions it was found in, whole as the project holds it, and the folder of the project that holds that one
	Holder, At string
	// Category folder it is nested in, empty for one right in its folder of extensions
	Category string
}

// A folder found and left out, with why, a sentence a person reads
type Refused struct {
	Dir, Why string
}

// Root of the project a folder is in: the nearest folder holding it, itself among them, that is the top of a git repository, else the folder
// itself. Both whole, with their links followed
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

// The extensions of a project for a session working in the folder, as alpha finds them in ./.icebath/plugins: the folder of extensions of
// each folder from the session's up to the root of its project, innermost first, each holding extension folders right in it or one
// category folder deep, sorted by name. An extension whose name one nearer to the session's folder has is left out, as is a folder of
// extensions or an extension's folder that is a link leading out of the project, and one others can change, each with why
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
				refused = append(refused, Refused{Dir: f.Dir, Why: "An extension of the name " + f.Name + " nearer to where the session works, " +
					"at " + nearer + ", stands in its place."})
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

// The extensions of the folder of extensions of one folder of the project, those that can't be taken refused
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
			*refused = append(*refused, Refused{Dir: holder, Why: strs.Capital(who) + " can change " + folder + ", so they could put code " +
				"of their own among the extensions of the project."})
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

// An extension's folder of a folder of extensions, refused when it leads out of the project or others can change it
func extension(dir, name, category, holder, at, root string, refused *[]Refused) (Found, bool) {
	real, ok := inside(dir, root, refused)
	if !ok {
		return Found{}, false
	}
	if who, err := Others(real); err != nil || who != "" {
		why := strs.Capital(who) + " can change it, so they could put code of their own in it."
		if err != nil {
			why = "Who may change it can't be told: " + err.Error()
		}
		*refused = append(*refused, Refused{Dir: dir, Why: why})
		return Found{}, false
	}
	return Found{Dir: real, Name: name, Holder: holder, At: at, Category: category}, true
}

// Where the path leads with its links followed, refused when that is outside the project
func inside(path, root string, refused *[]Refused) (string, bool) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		*refused = append(*refused, Refused{Dir: path, Why: "It can't be read: " + err.Error()})
		return "", false
	}
	if !fsx.Within(real, root) {
		*refused = append(*refused, Refused{Dir: path, Why: "It is a link that leads out of the project, to " + real + "."})
		return "", false
	}
	return real, true
}

// Names of the folders of a folder, sorted, those that are never extensions left out: dunder folders and the manifest folders of other
// agents' plugins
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

// Whether a folder holds a manifest of an extension
func holds(dir string) bool {
	return slices.ContainsFunc(manifests, func(name string) bool { return fsx.Lexists(filepath.Join(dir, filepath.FromSlash(name))) })
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// Who other than its owner may change the file or folder, as a person reads it, such as every user of this computer; empty when nobody may.
// A path that is not there is changed by nobody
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
