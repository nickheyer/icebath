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

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// PathKind identifies the filesystem object type expected by a path setting.
type PathKind int

const (
	// PathFile expects a regular file.
	PathFile PathKind = iota + 1
	// PathFolder expects a directory.
	PathFolder
	// PathProgram expects an executable on PATH or an explicit program path.
	PathProgram
)

// Path configures validation and resolution rules for path-valued settings.
type Path struct {
	Kind PathKind
	// Exists requires the target path to exist on disk with the expected kind.
	Exists bool
	// Several allows multiple paths separated by os.PathListSeparator.
	Several bool
	// InProfile resolves relative paths underneath the active profile directory.
	InProfile bool
	// InSettings resolves relative paths underneath the shared settings directory.
	InSettings bool
}

// words returns the human-readable noun for the path kind.
func (k PathKind) words() string {
	switch k {
	case PathFolder:
		return "folder"
	case PathProgram:
		return "program"
	}
	return "file"
}

// takes returns the expected format description for path validation errors.
func (p *Path) takes() string {
	switch {
	case p.Kind == PathProgram:
		return "a program on PATH or its full path"
	case p.InProfile:
		return "a path in the profile or a full path"
	case p.InSettings:
		return "a path in the settings folder or a full path"
	case p.Exists:
		return "an existing " + p.Kind.words()
	}
	return "a full path starting with / or ~"
}

// Located validates and normalizes path values (~ expansion and PATH lookup for executables), returning errors on invalid paths.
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

// pathUnusable reports whether a single path string has an unusable shape (such as an unanchored relative path).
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

// locate validates and normalizes a single path value, preserving ${...} references verbatim.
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
		// Keep relative paths local to the profile or settings directory for GetPath resolution.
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
		return "", fmt.Errorf("%s: an existing %s", s.Title, what)
	case err != nil:
		return "", fmt.Errorf("%s: a readable %s", s.Title, what)
	case s.Path.Kind == PathFolder && !info.IsDir():
		return "", fmt.Errorf("%s: a folder", s.Title)
	case s.Path.Kind != PathFolder && info.IsDir():
		return "", fmt.Errorf("%s: a %s", s.Title, what)
	case s.Path.Kind == PathProgram && runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0:
		return "", fmt.Errorf("%s: an executable program", s.Title)
	}
	return path, nil
}
