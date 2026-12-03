package config

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Kind of thing a setting's text names on this computer
type PathKind int

const (
	// A file
	PathFile PathKind = iota + 1
	// A folder
	PathFolder
	// A program: a bare name is looked up on PATH, anything else is the file of the program
	PathProgram
)

// What a setting's text names on this computer, and whether it must be there when the value is saved
type Path struct {
	Kind PathKind
	// The file, folder or program must be there when the value is saved, and be of its kind
	Exists bool
	// The text names several, separated as PATH separates its folders
	Several bool
	// A relative value is below the folder of the profile the settings are of, as GetPath writes it out
	InProfile bool
	// InSettings puts a relative value below the settings folder.
	InSettings bool
}

// Words of the kind of a path in a sentence
func (k PathKind) words() string {
	switch k {
	case PathFolder:
		return "folder"
	case PathProgram:
		return "program"
	}
	return "file"
}

// What text naming the path may be, as a refused input is told
func (p *Path) takes() string {
	switch {
	case p.Kind == PathProgram:
		return "a program on PATH or its full path"
	case p.InProfile:
		return "a path in the profile or a full path"
	case p.InSettings:
		return "a path in the settings folder or a full path"
	case p.Exists:
		return "a " + p.Kind.words() + " that exists"
	}
	return "a full path starting with / or ~"
}

// The value a person saved with the path it names written out, or why it names none. One rule for every reader of a path: a leading ~ is
// the home folder, and a path must start with it or with /, so no reader resolves a relative one in its own way; a program may be the bare
// name of one on PATH, which is looked up. The path is kept whole, ~ written out and a program found kept by its full path, so every
// reader opens what was checked. Empty text is the default and a setting that names no path keeps its value; a list names one per item,
// and text that names several separates them as PATH does
func (s Setting) Located(value any) (any, error) {
	if s.Path == nil || value == nil {
		return value, nil
	}
	switch held := value.(type) {
	case string:
		if !s.Path.Several {
			return s.locate(held)
		}
		var out []string
		for _, item := range filepath.SplitList(held) {
			found, err := s.locate(item)
			if err != nil {
				return nil, err
			}
			if found != "" {
				out = append(out, found)
			}
		}
		return strings.Join(out, string(os.PathListSeparator)), nil
	case []string:
		out := make([]string, len(held))
		for i, item := range held {
			found, err := s.locate(item)
			if err != nil {
				return nil, err
			}
			out[i] = found
		}
		return out, nil
	}
	return value, nil
}

// pathsUnusable reports whether a path text, or any entry in a Several text, has an unusable shape.
// Usable shapes are a full path after ~, a local path in an InProfile or InSettings setting, a program's bare name, and a reference.
func (s Setting) pathsUnusable(text string) bool {
	if s.Path == nil {
		return false
	}
	if !s.Path.Several {
		return s.pathUnusable(text)
	}
	return slices.ContainsFunc(filepath.SplitList(text), s.pathUnusable)
}

// pathUnusable reports whether one path text has a shape no reader may use, a relative path in the folder icebath started in among them.
func (s Setting) pathUnusable(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" || Referencing(text) {
		return false
	}
	if s.Path.Kind == PathProgram && !strings.ContainsAny(text, `/\~`) {
		return false
	}
	path := fsx.ExpandHome(text)
	if filepath.IsAbs(path) {
		return false
	}
	return !((s.Path.InProfile || s.Path.InSettings) && filepath.IsLocal(path))
}

// One path written out, or why it can't be kept. A path that holds a reference, such as ${workspaceFolder}/tools, is kept as it is written,
// as what it names is known only once it is read
func (s Setting) locate(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", nil
	}
	if Referencing(text) {
		return text, nil
	}
	what := s.Path.Kind.words()
	if s.Path.Kind == PathProgram && !strings.ContainsAny(text, `/\~`) {
		found, err := exec.LookPath(text)
		if err != nil {
			return "", fmt.Errorf("%s: %s", s.Title, s.Path.takes())
		}
		text = found
	}
	path := fsx.ExpandHome(text)
	if !filepath.IsAbs(path) {
		// A relative path of a setting kept in the profile stays relative, inside the profile's folder, which GetPath writes it out under
		if (s.Path.InProfile || s.Path.InSettings) && filepath.IsLocal(path) {
			return filepath.Clean(path), nil
		}
		return "", fmt.Errorf("%s: %s", s.Title, s.Path.takes())
	}
	path = filepath.Clean(path)
	if !s.Path.Exists {
		return path, nil
	}
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("%s: a %s that exists", s.Title, what)
	case err != nil:
		return "", fmt.Errorf("%s: a %s you may open", s.Title, what)
	case s.Path.Kind == PathFolder && !info.IsDir():
		return "", fmt.Errorf("%s: a folder", s.Title)
	case s.Path.Kind != PathFolder && info.IsDir():
		return "", fmt.Errorf("%s: a %s", s.Title, what)
	case s.Path.Kind == PathProgram && runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0:
		return "", fmt.Errorf("%s: a program you may run", s.Title)
	}
	return path, nil
}
