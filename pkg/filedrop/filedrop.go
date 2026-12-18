// Package filedrop parses and validates file paths dragged or pasted at the start of terminal input.
package filedrop

import (
	"errors"
	"io/fs"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// ImageExtensions lists lowercase file extensions recognized as images, built on first use.
var ImageExtensions = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
		".bmp": true, ".tiff": true, ".tif": true, ".svg": true, ".ico": true, ".avif": true, ".heic": true, ".heif": true,
	}
})

// Sentinel errors explaining why a dropped path cannot be attached.
var (
	ErrMissing = errors.New("File does not exist.")
	ErrFolder  = errors.New("Path is a directory, and only files can be attached.")
	ErrSpecial = errors.New("Not a regular file (may be a device or socket).")
	ErrDenied  = errors.New("Permission denied.")
)

// File describes a validated regular file extracted from a drop prefix.
type File struct {
	Path  string
	Image bool
	Size  int64
}

// Refusal pairs an invalid path with the reason it could not be attached.
type Refusal struct {
	Path string
	Err  error
}

// Drop contains parsed files, refused paths, and remaining message text.
type Drop struct {
	Files   []File
	Refused []Refusal
	Rest    string
}

// Looks reports whether input begins with a recognized file path syntax
// (relative, home-relative, file:// URL, Windows drive/UNC, quoted path, or multi-segment rooted path).
func Looks(input string) bool {
	text := strings.TrimLeft(input, " \t\r\n")
	if rest, ok := strings.CutPrefix(text, "& "); ok && rest != "" && (rest[0] == '\'' || rest[0] == '"') {
		text = rest
	}
	if strings.HasPrefix(text, "file://") {
		return true
	}
	quoted := text != "" && (text[0] == '\'' || text[0] == '"')
	if quoted {
		text = text[1:]
	}
	for _, start := range []string{"~", "./", "../", `.\`, `..\`, `\\`} {
		if strings.HasPrefix(text, start) {
			return true
		}
	}
	if rest, rooted := strings.CutPrefix(text, "/"); rooted {
		return quoted || strings.ContainsAny(rest, "/.")
	}
	return drive(text)
}

func drive(text string) bool {
	return len(text) >= 3 && letter(text[0]) && text[1] == ':' && (text[2] == '\\' || text[2] == '/')
}

func letter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func windowsPath(text string) bool {
	return runtime.GOOS == "windows" || drive(text) || strings.HasPrefix(text, `\\`)
}

func space(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// Split extracts the first shell-quoted or escaped path token and the remaining text.
// It handles POSIX quoting/backslash escapes as well as PowerShell quoting, backtick escapes, and "& " prefixes.
func Split(input string) (string, string) {
	s := strings.TrimLeft(input, " \t\r\n")
	if rest, ok := strings.CutPrefix(s, "& "); ok && rest != "" && (rest[0] == '\'' || rest[0] == '"') {
		s = rest
	}
	head := s
	if head != "" && (head[0] == '\'' || head[0] == '"') {
		head = head[1:]
	}
	windows := windowsPath(head)
	var word strings.Builder
	i := 0
	for i < len(s) && !space(s[i]) {
		switch c := s[i]; {
		case c == '\'':
			i++
			for i < len(s) {
				if s[i] != '\'' {
					word.WriteByte(s[i])
					i++
					continue
				}
				i++
				if windows && i < len(s) && s[i] == '\'' {
					word.WriteByte('\'')
					i++
					continue
				}
				break
			}
		case c == '"':
			i++
			for i < len(s) && s[i] != '"' {
				if !windows && s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`", s[i+1]) >= 0 {
					i++
				} else if windows && s[i] == '`' && i+1 < len(s) {
					i++
				}
				word.WriteByte(s[i])
				i++
			}
			if i < len(s) {
				i++
			}
		case c == '\\' && !windows && i+1 < len(s):
			word.WriteByte(s[i+1])
			i += 2
		case c == '`' && windows && i+1 < len(s):
			word.WriteByte(s[i+1])
			i += 2
		default:
			word.WriteByte(c)
			i++
		}
	}
	return word.String(), strings.TrimLeft(s[i:], " \t\r\n")
}

// Resolve normalizes token (handling file:// URLs, ~user, WSL/MSYS paths, and env vars)
// against base (defaulting to os.Getwd) and verifies it points to a readable regular file.
func Resolve(token, base string) (string, error) {
	path := strings.TrimSpace(token)
	if path == "" {
		return "", ErrMissing
	}
	if strings.HasPrefix(path, "file://") {
		path = fromURL(path)
	}
	path = home(path)
	if runtime.GOOS == "windows" {
		if len(path) >= 3 && path[0] == '/' && letter(path[1]) && path[2] == '/' {
			path = strings.ToUpper(path[1:2]) + `:\` + filepath.FromSlash(path[3:])
		}
	} else if normal := strings.ReplaceAll(path, `\`, "/"); drive(normal) {
		path = "/mnt/" + strings.ToLower(normal[:1]) + "/" + normal[3:]
	}
	if base == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		base = cwd
	}
	found, err := regular(path, base)
	if errors.Is(err, ErrMissing) && strings.ContainsAny(path, "$%") {
		if expanded := os.ExpandEnv(path); expanded != path {
			return regular(expanded, base)
		}
	}
	return found, err
}

func regular(path, base string) (string, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	path = filepath.Clean(path)
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", ErrMissing
	case errors.Is(err, fs.ErrPermission):
		return path, ErrDenied
	case err != nil:
		return "", ErrMissing
	case info.IsDir():
		return path, ErrFolder
	case !info.Mode().IsRegular():
		return path, ErrSpecial
	}
	f, err := os.Open(path)
	if err != nil {
		return path, ErrDenied
	}
	f.Close()
	return path, nil
}

func fromURL(address string) string {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "file" {
		return address
	}
	path, err := url.PathUnescape(parsed.EscapedPath())
	if err != nil {
		path = parsed.Path
	}
	host := parsed.Host
	if host == "localhost" {
		host = ""
	}
	if runtime.GOOS != "windows" {
		return path
	}
	if host != "" {
		return `\\` + host + filepath.FromSlash(path)
	}
	if len(path) >= 3 && path[0] == '/' && letter(path[1]) && path[2] == ':' {
		path = path[1:]
	}
	return filepath.FromSlash(path)
}

func home(path string) string {
	if !strings.HasPrefix(path, "~") {
		return path
	}
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		return fsx.ExpandHome(path)
	}
	name, rest, _ := strings.Cut(path[1:], "/")
	if found, err := user.Lookup(name); err == nil && found.HomeDir != "" {
		return filepath.Join(found.HomeDir, rest)
	}
	return path
}

// Detect parses leading file paths from input relative to base, returning nil if no valid or refused paths match.
// Unquoted paths containing spaces are matched using the longest space-delimited prefix on the first line.
func Detect(input, base string) *Drop {
	text := strings.Trim(input, " \t\r\n")
	if !Looks(text) {
		return nil
	}
	drop := &Drop{}
	take := func(path string) {
		info, err := os.Stat(path)
		size := int64(0)
		if err == nil {
			size = info.Size()
		}
		drop.Files = append(drop.Files, File{Path: path, Image: ImageExtensions()[strings.ToLower(filepath.Ext(path))], Size: size})
	}
	if !strings.ContainsAny(text, "\r\n") && text[0] != '\'' && text[0] != '"' && !strings.HasPrefix(text, "& ") {
		if path, err := Resolve(text, base); err == nil {
			take(path)
			return drop
		}
	}
	rest := text
	for first := true; rest != "" && Looks(rest); first = false {
		token, after := Split(rest)
		path, err := Resolve(token, base)
		switch {
		case err == nil:
			take(path)
		case !errors.Is(err, ErrMissing):
			if path == "" {
				path = token
			}
			drop.Refused = append(drop.Refused, Refusal{Path: path, Err: err})
		case rest[0] != '\'' && rest[0] != '"' && !strings.HasPrefix(rest, "& "):
			// Try the whole first line (when multi-line or trailing horizontal whitespace exists) and then longest space-delimited prefixes.
			line, more, cut := strings.Cut(rest, "\n")
			found := false
			if trimmed := strings.TrimRight(line, " \t\r"); trimmed != "" && (cut || trimmed != token) {
				if path, err := Resolve(trimmed, base); err == nil {
					take(path)
					after, found = strings.TrimLeft(more, " \t\r\n"), true
				}
			}
			for at := strings.LastIndexAny(line, " \t"); !found && at > 0; at = strings.LastIndexAny(line[:at], " \t") {
				candidate := strings.TrimRight(line[:at], " \t\r")
				if candidate == "" {
					continue
				}
				if path, err := Resolve(candidate, base); err == nil {
					take(path)
					tail := line[at:]
					if cut {
						tail += "\n" + more
					}
					after, found = strings.TrimLeft(tail, " \t\r\n"), true
					break
				}
			}
			if !found {
				if first {
					return nil
				}
				drop.Rest = rest
				return finished(drop)
			}
		default:
			drop.Rest = rest
			return finished(drop)
		}
		rest = after
	}
	drop.Rest = rest
	return finished(drop)
}

func finished(drop *Drop) *Drop {
	if len(drop.Files) == 0 && len(drop.Refused) == 0 {
		return nil
	}
	return drop
}
