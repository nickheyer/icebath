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

// ShellMarker is the comment placed immediately above lines added by icebath to shell RC files.
const ShellMarker = "# added by icebath"

// ShellFiles returns all shell RC file paths under home (and XDG/ZDOTDIR overrides) where icebath may have added lines.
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

// lines stores file lines along with line-ending and trailing-newline metadata.
type lines struct {
	text []string
	crlf bool
	end  bool
}

// readLines reads rc into lines, returning an empty struct if the file does not exist.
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

// marker reports whether line is ShellMarker.
func marker(line string) bool {
	return strings.TrimSpace(line) == ShellMarker
}

// marked reports whether line is a non-empty, non-comment managed line.
func marked(line string) bool {
	trimmed := strings.TrimSpace(line)
	return trimmed != "" && !strings.HasPrefix(trimmed, "#")
}

// ShellLines returns all non-comment lines immediately following ShellMarker in rc.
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

// OnlyMarked reports whether rc contains only blank lines, ShellMarker comments, and their managed lines.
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

// AddShellLine appends line under ShellMarker to rc if not already present, returning whether rc was modified.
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

// StripShellLines removes all icebath-managed lines and their markers from rc, returning the number of managed lines removed.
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

// RemoveShellLine removes a specific managed line and its marker from rc, returning whether it was found.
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

// writeLines atomically writes read to rc (resolving symlinks) while preserving original ownership.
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
