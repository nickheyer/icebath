package profile

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/profile/home"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// aliasHead is the maximum prefix bytes read when scanning an alias script for its marker.
const aliasHead = 8192

// aliasMarker identifies icebath-generated wrapper scripts ahead of "<profile> in <dir>".
const aliasMarker = "icebath -p"

// AliasDir returns the user bin directory where profile launcher commands are written.
func AliasDir() (string, error) {
	dir := install.Bin(false)
	if dir == "" {
		return "", errors.New("Cannot determine user home directory for launcher commands.")
	}
	return dir, nil
}

// AliasPath returns the launcher script path for alias (.bat on Windows).
func AliasPath(alias string) (string, error) {
	dir, err := AliasDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		return filepath.Join(dir, alias+".bat"), nil
	}
	return filepath.Join(dir, alias), nil
}

// head reads up to n bytes from path, stripping any UTF-8 BOM.
func head(path string, n int) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf := make([]byte, n)
	read, err := f.Read(buf)
	if err != nil && read == 0 {
		return "", err
	}
	return strings.TrimPrefix(string(buf[:read]), "\xef\xbb\xbf"), nil
}

// written stores the profile and data directory parsed from an icebath alias script.
type written struct {
	profile, folder string
}

// readAlias parses an icebath-generated alias script, defaulting omitted directory paths to the standard data directory.
func readAlias(path string) (written, bool) {
	content, err := head(path, aliasHead)
	if err != nil {
		return written{}, false
	}
	at := strings.Index(content, aliasMarker+" ")
	if at < 0 {
		return written{}, false
	}
	line, _, _ := strings.Cut(content[at+len(aliasMarker)+1:], "\n")
	line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
	name, folder, _ := strings.Cut(line, " in ")
	fields := strings.Fields(name)
	if len(fields) == 0 {
		return written{}, false
	}
	canon, err := Normalize(fields[0])
	if err != nil {
		return written{}, false
	}
	if folder = strings.TrimSpace(folder); folder == "" {
		folder = plainFolder()
	}
	return written{profile: canon, folder: folder}, true
}

// plainFolder returns the default icebath config directory when ICEBATH_HOME is unset.
func plainFolder() string {
	configured, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	suffix, _ := home.Suffix(os.Getenv(home.SuffixVariable))
	return filepath.Join(configured, home.Name+suffix)
}

// sameFolder reports whether a and b resolve to the same directory.
func sameFolder(a, b string) bool {
	return a != "" && b != "" && fsx.Resolved(filepath.Clean(a)) == fsx.Resolved(filepath.Clean(b))
}

// currentFolder returns the active icebath data directory from Home, or empty if unavailable.
func currentFolder() string {
	root, _, err := Home()
	if err != nil {
		return ""
	}
	return root
}

// OurAlias returns the script path if alias is an icebath-managed launcher command, or empty otherwise.
func OurAlias(alias string) (string, error) {
	path, err := AliasPath(alias)
	if err != nil {
		return "", err
	}
	if _, ok := readAlias(path); ok {
		return path, nil
	}
	return "", nil
}

// Collision checks whether name conflicts with reserved names, icebath subcommands, other data directories' aliases, or existing PATH binaries.
func Collision(name string) (string, error) {
	return collision(currentFolder(), name)
}

func collision(folder, name string) (string, error) {
	canon, err := Normalize(name)
	if err != nil {
		return "", err
	}
	if err := ValidAlias(canon); err != nil {
		return err.Error(), nil
	}
	if reserved[canon] {
		return fmt.Sprintf("%s is reserved by icebath.", canon), nil
	}
	if subcommands[canon] {
		return fmt.Sprintf("%s is an icebath command.", canon), nil
	}
	expected, err := AliasPath(canon)
	if err != nil {
		return "", err
	}
	if alias, ok := readAlias(expected); ok && !sameFolder(alias.folder, folder) {
		return fmt.Sprintf("%s already opens a profile in %s.", canon, filepath.Clean(alias.folder)), nil
	}
	tool := "which"
	if runtime.GOOS == "windows" {
		tool = "where"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := proc.Helper(ctx, nil, tool, canon).Output()
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", nil
	}
	if _, failed := errors.AsType[*exec.ExitError](err); failed {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	existing, _, _ := strings.Cut(strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n")), "\n")
	if existing == "" {
		return "", nil
	}
	if _, ok := readAlias(expected); ok && existing == expected {
		return "", nil
	}
	return fmt.Sprintf("%s is already an existing command at %s.", canon, existing), nil
}

// AliasesOnPath reports whether AliasDir is present in PATH.
func AliasesOnPath() (bool, error) {
	dir, err := AliasDir()
	if err != nil {
		return false, err
	}
	return slices.Contains(filepath.SplitList(os.Getenv("PATH")), dir), nil
}

// MakeAlias writes a launcher command named name that opens target (or name if target is empty) in the current data directory.
func MakeAlias(name, target string) (string, error) {
	return makeAlias(currentFolder(), name, target)
}

// makeAlias writes the launcher script with folder embedded so it targets the same data directory regardless of ICEBATH_HOME.
func makeAlias(folder, name, target string) (string, error) {
	canon, err := Normalize(name)
	if err != nil {
		return "", err
	}
	profile := canon
	if target != "" {
		if profile, err = Normalize(target); err != nil {
			return "", err
		}
	}
	if err := ValidAlias(canon); err != nil {
		return "", err
	}
	dir, err := AliasDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("Could not create directory %s: %s.", dir, failure(err))
	}
	path, err := AliasPath(canon)
	if err != nil {
		return "", err
	}
	exe, lookErr := exec.LookPath("icebath")
	if lookErr != nil || exe == "" {
		exe = "icebath"
	}
	if runtime.GOOS == "windows" {
		// Use setlocal so ICEBATH_HOME does not leak into the caller's shell.
		err = fsx.Write(path, fmt.Appendf(nil, "@echo off\r\nsetlocal\r\nrem %s %s in %s\r\nset \"%s=%s\"\r\n\"%s\" -p %s %%*\r\n", aliasMarker,
			profile, folder, home.Variable, folder, exe, profile), 0o644)
	} else {
		err = fsx.Write(path, fmt.Appendf(nil, "#!/bin/sh\n# %s %s in %s\n%s=%s exec %s -p %s \"$@\"\n", aliasMarker, profile, folder,
			home.Variable, strs.Quote(folder), strs.Quote(exe), profile), 0o755)
	}
	if err != nil {
		return "", fmt.Errorf("Could not write shell command %s: %s.", path, failure(err))
	}
	return path, nil
}

// failure formats an error (including fs.PathError path details) without a trailing period.
func failure(err error) string {
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		return pathErr.Err.Error() + " at " + pathErr.Path
	}
	return strings.TrimSuffix(strings.TrimSpace(err.Error()), ".")
}

// RemoveAlias deletes the icebath alias script named name if it belongs to the current data directory.
func RemoveAlias(name string) (bool, error) {
	return removeAlias(currentFolder(), name)
}

// removeAlias deletes the alias script named name if it belongs to folder.
func removeAlias(folder, name string) (bool, error) {
	canon, err := Normalize(name)
	if err != nil {
		return false, err
	}
	if ValidAlias(canon) != nil {
		return false, nil
	}
	path, err := AliasPath(canon)
	if err != nil {
		return false, err
	}
	alias, ok := readAlias(path)
	if !ok || !sameFolder(alias.folder, folder) {
		return false, nil
	}
	return os.Remove(path) == nil, nil
}

// Command creates a launcher command named after profile name and returns status or error sentences.
func Command(name string) (done, failed string) {
	collision, err := Collision(name)
	switch {
	case err != nil:
		return "", "Could not create shell command: " + failure(err) + "."
	case collision != "":
		return "", "Shell command not created because " + strs.Lower(strings.TrimSuffix(collision, ".")) + "."
	}
	path, err := MakeAlias(name, "")
	if err != nil {
		return "", strs.Sentence(err.Error())
	}
	if onPath, err := AliasesOnPath(); err == nil && !onPath {
		dir, _ := AliasDir()
		return "Created shell command " + filepath.Clean(path) + ". " + filepath.Clean(dir) + " is not in your PATH yet; run /path to add it.", ""
	}
	canon, _ := Normalize(name)
	return "Shell command " + canon + " now opens icebath on this profile.", ""
}

// followAlias updates all launcher scripts for a renamed profile within folder.
func followAlias(folder, old, renamed string) (done, failed string) {
	all, err := allAliasesOf(folder)
	if err != nil {
		return "", "Could not look up shell command for " + old + ": " + failure(err) + "."
	}
	list := all[old]
	if len(list) == 0 {
		return "", ""
	}
	renamingOwn := slices.Contains(list, old)
	var notes, errs []string
	for _, alias := range list {
		if alias != old {
			if renamingOwn && alias == renamed {
				continue
			}
			target := renamed
			if alias == renamed {
				target = ""
			}
			if _, err := makeAlias(folder, alias, target); err != nil {
				errs = append(errs, strs.Sentence(err.Error()))
				continue
			}
			notes = append(notes, "Shell command "+alias+" now opens "+renamed+".")
			continue
		}
		if _, err := removeAlias(folder, old); err != nil {
			errs = append(errs, "Could not remove shell command "+old+": "+failure(err)+".")
			continue
		}
		conflict, err := collision(folder, renamed)
		switch {
		case err != nil:
			errs = append(errs, "Could not create shell command "+renamed+": "+failure(err)+".")
		case conflict != "":
			errs = append(errs, "Shell command "+renamed+" not created because "+strs.Lower(strings.TrimSuffix(conflict, "."))+".")
		default:
			if _, err := makeAlias(folder, renamed, ""); err != nil {
				errs = append(errs, strs.Sentence(err.Error()))
			} else {
				notes = append(notes, "Shell command renamed to "+renamed+".")
			}
		}
	}
	return strings.Join(notes, " "), strings.Join(errs, " ")
}

// dropAlias removes any launcher scripts icebath created for a deleted profile in folder.
func dropAlias(folder, name string) (done, failed string) {
	canon, err := Normalize(name)
	if err != nil {
		return "", ""
	}
	dir, err := AliasDir()
	if err != nil {
		return "", ""
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", ""
		}
		return "", "Could not look up shell command for " + name + ": " + failure(err) + "."
	}
	var removed, kept []string
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		alias, ok := readAlias(path)
		if !ok || alias.profile != canon || !sameFolder(alias.folder, folder) {
			continue
		}
		if os.Remove(path) == nil {
			removed = append(removed, filepath.Clean(path))
		} else {
			kept = append(kept, filepath.Clean(path))
		}
	}
	if len(kept) > 0 {
		failed = "Could not remove shell command " + strs.And(kept) + "."
	}
	if len(removed) > 0 {
		done = "Removed shell command " + strs.And(removed) + "."
	}
	return done, failed
}

// AliasOf returns the launcher alias name for profile in the current data directory, or empty if none exists.
func AliasOf(profile string) (string, error) {
	canon, err := Normalize(profile)
	if err != nil {
		return "", err
	}
	aliases, err := Aliases()
	return aliases[canon], err
}

// Aliases returns a map from profile name to launcher alias for the current data directory.
func Aliases() (map[string]string, error) {
	return aliasesOf(currentFolder())
}

// AllAliases returns a map from profile name to all sorted launcher aliases for the current data directory.
func AllAliases() (map[string][]string, error) {
	return allAliasesOf(currentFolder())
}

// AllAliasesIn returns a map from profile name to all sorted launcher aliases for folder.
func AllAliasesIn(folder string) (map[string][]string, error) {
	return allAliasesOf(folder)
}

// aliasesOf scans AliasDir for aliases belonging to folder, preferring custom-named aliases over profile-named aliases.
func aliasesOf(folder string) (map[string]string, error) {
	all, err := allAliasesOf(folder)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(all))
	for profile, list := range all {
		for _, alias := range list {
			if _, have := out[profile]; alias != profile || !have {
				out[profile] = alias
			}
		}
	}
	return out, nil
}

// allAliasesOf scans AliasDir for every alias belonging to folder, sorted alphabetically per profile.
func allAliasesOf(folder string) (map[string][]string, error) {
	out := map[string][]string{}
	dir, err := AliasDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	windows := runtime.GOOS == "windows"
	if windows {
		slices.SortStableFunc(entries, func(a, b os.DirEntry) int {
			return strings.Compare(strings.ToLower(a.Name()), strings.ToLower(b.Name()))
		})
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if !fsx.IsFile(path) {
			continue
		}
		// Extract extension after the last dot (ignoring leading dotfiles), since aliases have no extension on Unix and .bat on Windows.
		ext := ""
		if at := strings.LastIndex(entry.Name(), "."); at > 0 {
			ext = entry.Name()[at:]
		}
		if windows && !strings.EqualFold(ext, ".bat") || !windows && ext != "" {
			continue
		}
		found, ok := readAlias(path)
		if !ok || !sameFolder(found.folder, folder) {
			continue
		}
		alias := entry.Name()
		if windows {
			alias = strings.TrimSuffix(alias, ext)
		}
		if !slices.Contains(out[found.profile], alias) {
			out[found.profile] = append(out[found.profile], alias)
		}
	}
	for name := range out {
		slices.Sort(out[name])
	}
	return out, nil
}

// aliases keeps launcher scripts synchronized when profiles are renamed or deleted.
type aliases struct {
	config *config.Config
}

// Delete removes launcher commands for a deleted profile.
func (a aliases) Delete(profile string) error {
	if _, failed := dropAlias(a.config.Dir(), profile); failed != "" {
		return Worded(failed)
	}
	return nil
}

// Move updates launcher commands when a profile is renamed.
func (a aliases) Move(old, renamed string) ([]string, error) {
	done, failed := followAlias(a.config.Dir(), old, renamed)
	var lines []string
	if done != "" {
		lines = append(lines, done)
	}
	if failed != "" {
		return lines, Worded(failed)
	}
	return lines, nil
}
