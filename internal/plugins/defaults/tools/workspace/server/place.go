package server

import (
	"context"
	"errors"
	"slices"
	"strings"
)

// Workspace file limits.
const (
	// readDefault and readMost bound a whole-file read; writeMost bounds a write.
	readDefault = 2 << 20
	readMost    = 16 << 20
	writeMost   = 16 << 20
	// renameMost bounds the entries a folder rename may move, so a rename never walks an enormous tree.
	renameMost = 10000
	// headMost bounds the bytes of a repository's HEAD file and of the .git file pointing at a linked worktree's folder.
	headMost = 4096
)

// Error codes a workspace operation fails with; the remote scripts print the same codes.
const (
	codeMissing     = "ENOENT"
	codeNotFolder   = "ENOTDIR"
	codeNotFile     = "ENOTREG"
	codeDenied      = "EACCES"
	codeTooBig      = "EFBIG"
	codeInvalid     = "EINVAL"
	codeTaken       = "EEXIST"
	codeUnsupported = "EUNSUPPORTED"
	codeBroken      = "EIO"
)

// fsError is a workspace file failure with its code and a sentence a person can read.
type fsError struct {
	code string
	text string
}

func (e *fsError) Error() string { return e.text }

// failure returns the error for code with text, or the code's standard sentence when text is empty.
func failure(code, text string) *fsError {
	if text != "" {
		return &fsError{code: code, text: text}
	}
	switch code {
	case codeMissing:
		text = "The file or folder does not exist."
	case codeNotFolder:
		text = "The path is not a folder."
	case codeNotFile:
		text = "The path is not a regular file."
	case codeDenied:
		text = "Permission to that file or folder was denied."
	case codeTooBig:
		text = "The file is larger than the size limit."
	case codeInvalid:
		text = "The path is not valid."
	case codeTaken:
		text = "A file or folder with that name already exists."
	case codeUnsupported:
		text = "Renaming is not available on the workspace machine. Install python3 there to rename files."
	default:
		code, text = codeBroken, "The workspace file system returned an unexpected answer. Try again."
	}
	return &fsError{code: code, text: text}
}

// codeOf returns the code of err, or codeBroken for any other error.
func codeOf(err error) string {
	if found, ok := errors.AsType[*fsError](err); ok {
		return found.code
	}
	return codeBroken
}

// entry is one folder entry.
type entry struct {
	name, path string
	folder     bool
}

// place reads and writes the files of one workspace: on this computer, or through its terminal environment.
type place interface {
	// normalize resolves path against the workspace folder and home into a clean absolute path.
	normalize(path string) (string, error)
	list(ctx context.Context, path string) ([]entry, error)
	// read returns a regular file's bytes (only the first limit when limit is non-negative), its size and normalized path, refusing
	// files larger than most.
	read(ctx context.Context, path string, most, limit int64) ([]byte, int64, string, error)
	// probe resolves a regular file and returns its resolved path, size and change stamp without reading it.
	probe(ctx context.Context, path string) (string, int64, string, error)
	// chunk returns up to length bytes of a file from offset.
	chunk(ctx context.Context, path string, offset, length int64) ([]byte, error)
	// write replaces a file's text atomically, creating it when missing.
	write(ctx context.Context, path, text string) (string, int64, error)
	// footprint returns path and, for a folder, every entry beneath it, failing past renameMost entries.
	footprint(ctx context.Context, path string) ([]string, error)
	// isLink reports whether path itself is a symbolic link without following it.
	isLink(ctx context.Context, path string) bool
	// rename moves path to destination in the same folder without replacing an existing name.
	rename(ctx context.Context, path, destination string) error
	// resolve returns path with the links along its existing part resolved, or path itself when that fails.
	resolve(ctx context.Context, path string) string
	gitRoot(ctx context.Context, path string) string
	// gitHead returns the start of the HEAD file of the repository at root, or "" when it cannot be read.
	gitHead(ctx context.Context, root string) string
	// renames reports whether rename works here.
	renames(ctx context.Context) bool
	folder() string
	home() string
	local() bool
}

// sorted orders entries folders first, then by name ignoring case, then by name, leaving out hidden names.
func sorted(entries []entry, hidden []string) []entry {
	entries = slices.DeleteFunc(entries, func(e entry) bool { return slices.Contains(hidden, e.name) })
	slices.SortFunc(entries, func(a, b entry) int {
		if a.folder != b.folder {
			if a.folder {
				return -1
			}
			return 1
		}
		if c := strings.Compare(strings.ToLower(a.name), strings.ToLower(b.name)); c != 0 {
			return c
		}
		return strings.Compare(a.name, b.name)
	})
	return entries
}

// steady trims surrounding whitespace until clean leaves the path unchanged, so a path judged once is the path written: folding ".."
// can expose a component's trailing space ("/a/.env /x/.." becomes "/a/.env ").
func steady(path string, clean func(string) string) string {
	path = clean(path)
	for {
		trimmed := strings.TrimSpace(path)
		if trimmed == path {
			return path
		}
		path = clean(trimmed)
	}
}

// checkName returns the cleaned single-element name for a rename, or an error.
func checkName(name string) (string, error) {
	cleaned := strings.TrimSpace(name)
	if strings.ContainsRune(name, 0) || cleaned == "" || cleaned == "." || cleaned == ".." || strings.ContainsAny(cleaned, `/\`) {
		return "", failure(codeInvalid, "The new name must be a single file or folder name.")
	}
	return cleaned, nil
}

// rawPath refuses a path that is empty, carries a NUL, or names a file: link.
func rawPath(path string) (string, error) {
	raw := strings.TrimSpace(path)
	if raw == "" {
		return "", failure(codeInvalid, "A path is required.")
	}
	if strings.ContainsRune(raw, 0) || strings.HasPrefix(strings.ToLower(raw), "file:") {
		return "", failure(codeInvalid, "")
	}
	return raw, nil
}

// dotted reports whether path has a "." or ".." segment.
func dotted(path string) bool {
	for _, segment := range strings.FieldsFunc(strings.ReplaceAll(path, `\`, "/"), func(r rune) bool { return r == '/' }) {
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}
