package install

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Comment line a line icebath adds to a shell startup file carries directly above it, such as the one that puts its command on the PATH,
// which an uninstall finds and strips with the line under it
const ShellMarker = "# added by icebath"

// Startup files of every family of shells under the home folder, where icebath may have marked lines: those of bash, zsh (in the home and
// in ZDOTDIR), sh, fish, nushell, csh and PowerShell, the files of fish and PowerShell in ~/.config and in XDG_CONFIG_HOME both
func ShellFiles(home string) []string {
	var out []string
	add := func(path string) {
		if !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	for _, shell := range Shells {
		for _, file := range shell.Files(home) {
			add(file.Path)
		}
	}
	for _, name := range []string{".zshrc", ".zprofile", ".zshenv", ".zlogin"} {
		add(filepath.Join(home, name))
	}
	add(filepath.Join(home, ".config", "fish", "config.fish"))
	if runtime.GOOS != "windows" {
		add(filepath.Join(home, ".config", "powershell", "profile.ps1"))
		add(filepath.Join(home, ".config", "powershell", "Microsoft.PowerShell_profile.ps1"))
	}
	return out
}

// Lines of a file, its line ends as they are and whether it ends in one
type lines struct {
	text []string
	crlf bool
	end  bool
}

// The lines of the startup file, an empty file for one that is not there
func readLines(rc string) (lines, error) {
	data, err := os.ReadFile(rc)
	if errors.Is(err, fs.ErrNotExist) {
		return lines{}, nil
	}
	if err != nil {
		return lines{}, err
	}
	text := string(data)
	out := lines{crlf: strings.Contains(text, "\r\n"), end: strings.HasSuffix(text, "\n")}
	text = strings.TrimSuffix(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if text != "" || len(data) > 0 {
		out.text = strings.Split(text, "\n")
	}
	return out, nil
}

func (l lines) String() string {
	text := strings.Join(l.text, "\n")
	if l.end && len(l.text) > 0 {
		text += "\n"
	}
	if l.crlf {
		text = strings.ReplaceAll(text, "\n", "\r\n")
	}
	return text
}

// Whether the line is the marker
func marker(line string) bool {
	return strings.TrimSpace(line) == ShellMarker
}

// Whether the line under a marker is the line it marks: one with something in it that is no comment
func marked(line string) bool {
	trimmed := strings.TrimSpace(line)
	return trimmed != "" && !strings.HasPrefix(trimmed, "#")
}

// The lines the marker stands above in the startup file
func ShellLines(rc string) []string {
	read, err := readLines(rc)
	if err != nil {
		return nil
	}
	var out []string
	for i, line := range read.text {
		if marker(line) && i+1 < len(read.text) && marked(read.text[i+1]) {
			out = append(out, strings.TrimSpace(read.text[i+1]))
		}
	}
	return out
}

// Whether the startup file holds nothing but the lines icebath marked, their markers and blank lines, as a file icebath made itself does
func OnlyMarked(rc string) bool {
	read, err := readLines(rc)
	if err != nil {
		return false
	}
	for i := 0; i < len(read.text); i++ {
		switch line := read.text[i]; {
		case strings.TrimSpace(line) == "":
		case marker(line):
			if i+1 < len(read.text) && marked(read.text[i+1]) {
				i++
			}
		default:
			return false
		}
	}
	return true
}

// Adds the line under the marker at the end of the startup file, after a blank line, unless the file has that line already: whether it
// added it
func AddShellLine(rc, line string) (bool, error) {
	read, err := readLines(rc)
	if err != nil {
		return false, err
	}
	for _, have := range read.text {
		if strings.TrimSpace(have) == strings.TrimSpace(line) {
			return false, nil
		}
	}
	read.text = append(read.text, "", ShellMarker, line)
	read.end = true
	return true, writeLines(rc, read)
}

// Removes each marker in the startup file with the line under it, and the blank line AddShellLine put above it: how many lines it
// removed of what icebath added
func StripShellLines(rc string) (int, error) {
	read, err := readLines(rc)
	if err != nil || len(read.text) == 0 {
		return 0, err
	}
	var kept []string
	removed := 0
	for i := 0; i < len(read.text); i++ {
		if !marker(read.text[i]) {
			kept = append(kept, read.text[i])
			continue
		}
		if n := len(kept); n > 0 && strings.TrimSpace(kept[n-1]) == "" {
			kept = kept[:n-1]
		}
		if i+1 < len(read.text) && marked(read.text[i+1]) {
			i++
			removed++
		}
	}
	if len(kept) == len(read.text) {
		return 0, nil
	}
	read.text = kept
	return removed, writeLines(rc, read)
}

// Removes one line icebath added to the startup file, with its marker and the blank line AddShellLine put above it, as when the folder the
// line puts on PATH is gone: whether it was there
func RemoveShellLine(rc, line string) (bool, error) {
	read, err := readLines(rc)
	if err != nil || len(read.text) == 0 {
		return false, err
	}
	want := strings.TrimSpace(line)
	for i := 0; i+1 < len(read.text); i++ {
		if !marker(read.text[i]) || strings.TrimSpace(read.text[i+1]) != want {
			continue
		}
		from := i
		if from > 0 && strings.TrimSpace(read.text[from-1]) == "" {
			from--
		}
		read.text = slices.Delete(read.text, from, i+2)
		return true, writeLines(rc, read)
	}
	return false, nil
}

// Writes the lines to the startup file whole, through a link to the file it leads to, keeping the file's permission bits and its owner
// where this process may set it
func writeLines(rc string, read lines) error {
	target := fsx.Resolved(rc)
	info, statErr := os.Stat(target)
	if err := fsx.Replace(target, []byte(read.String()), 0o644); err != nil {
		return err
	}
	if statErr == nil {
		keepOwner(target, info)
	}
	return nil
}
