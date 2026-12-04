// Paths a terminal types at the start of the input when a user drags files onto it or pastes their paths, read as each terminal and
// shell writes them, and the files they name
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

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Extensions of the files a drop takes for images
var ImageExtensions = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".bmp": true, ".tiff": true, ".tif": true, ".svg": true, ".ico": true,
}

// Why a path a drop names gives no file to attach, each a sentence a user reads after the path
var (
	ErrMissing = errors.New("There is no file there.")
	ErrFolder  = errors.New("It is a folder, and only files are attached.")
	ErrSpecial = errors.New("It is not a regular file. It may be a device or a socket.")
	ErrDenied  = errors.New("You are not allowed to read it.")
)

// A file a drop named
type File struct {
	// Whole path, as written once read against the folder the input is relative to
	Path string
	// Its extension names an image
	Image bool
	Size  int64
}

// A path a drop named that gives no file to attach, and why
type Refusal struct {
	// Whole path of what is there, such as a folder. The path as written when it is not known
	Path string
	Err  error
}

// What a drop at the start of the input names: the files, the paths refused, and the text after them, which is the message
type Drop struct {
	Files   []File
	Refused []Refusal
	Rest    string
}

// Whether the input starts as a terminal writes the path of a file dropped on it or pasted: the home folder, a folder relative to the one
// in use, a file:// address, a drive or a share of Windows, each perhaps quoted, PowerShell's call operator before a quote, and a root
// quoted or followed by more of a path, a slash or a dot, so a slash command such as /help is none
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

// Whether the text starts with a drive of Windows and the separator after it: C:\ or C:/
func drive(text string) bool {
	return len(text) >= 3 && letter(text[0]) && text[1] == ':' && (text[2] == '\\' || text[2] == '/')
}

func letter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// Whether a path is written the way Windows writes one: a drive, a share, or any path on Windows itself
func windowsPath(text string) bool {
	return runtime.GOOS == "windows" || drive(text) || strings.HasPrefix(text, `\\`)
}

// Whether the byte is a space between words
func space(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// The first path of the input as one word of a shell, unquoted and unescaped, and the text after it. Quoted and bare parts that touch make
// one word, as a shell reads them: single quotes keep what is between them (for a quote mark of a name, a POSIX shell closes the quotes,
// escapes the mark and opens them again, and PowerShell doubles the mark), double quotes take a backslash before ", \, $ or a backtick as
// an escape, and outside quotes a backslash escapes the next
// character, as macOS Terminal, iTerm2, Ghostty and kitty write a dropped path. In a path of Windows, a backslash is a separator and a
// backtick, PowerShell's escape, escapes the next character. PowerShell's call operator before a quoted path is left out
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

// The file a path names, read against base when it is relative, the working folder of the process when base is empty: a file:// address
// as its path (a share or a drive of Windows as Windows writes it), ~ and ~user as their home folders, a path of Windows off Windows as
// the path WSL mounts it at and an MSYS path such as /c/Users on Windows as its drive. The path as written first, then with its
// variables expanded. An error in words when it names no file there, a folder, no regular file or one that can't be read, with the whole
// path of what is there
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

// The file at the path read against base, whole and clean, or why it gives none, the whole path with it when something is there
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

// Path of a file:// address, its escapes read: a share of another computer and a drive written as Windows writes them on Windows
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

// Path with a leading ~ or ~user as the home folder it stands for, as it is when that home is not known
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

// The paths a terminal typed at the start of the input for files dropped on it or pasted, a relative one read against base, and the text
// after them, which is the message. nil when the input starts with no path that names something there. Several files dropped at once,
// each quoted or escaped as its terminal wrote it and set apart by spaces or lines, are each a file of the drop. A path that names a
// folder, no regular file or a file that can't be read is refused with why. A path with spaces typed bare is found too: the whole input, or
// its longest start up to a space that names a file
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
		drop.Files = append(drop.Files, File{Path: path, Image: ImageExtensions[strings.ToLower(filepath.Ext(path))], Size: size})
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
		case first && rest[0] != '\'' && rest[0] != '"':
			// A bare path with spaces nobody escaped: the longest start of the line up to a space that names a file
			line, more, _ := strings.Cut(rest, "\n")
			found := false
			for at := strings.LastIndexByte(line, ' '); at > 0; at = strings.LastIndexByte(line[:at], ' ') {
				if path, err := Resolve(strings.TrimRight(line[:at], " "), base); err == nil {
					take(path)
					after, found = strings.TrimLeft(line[at:]+"\n"+more, " \t\r\n"), true
					after = strings.TrimRight(after, "\n")
					break
				}
			}
			if !found {
				return nil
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

// The drop, nil when it named nothing there
func finished(drop *Drop) *Drop {
	if len(drop.Files) == 0 && len(drop.Refused) == 0 {
		return nil
	}
	return drop
}
