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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/profile/home"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// aliasHead is the maximum prefix bytes read when scanning a launcher script for its marker.
const aliasHead = 8192

// aliasMarker identifies the launcher scripts icebath writes, ahead of "<profile> in <settings folder>" on their comment line.
const aliasMarker = "icebath launcher"

// AliasDir returns the user bin folder where profile launchers are written.
func AliasDir() (string, error) {
	dir := install.Bin(false)
	if dir == "" {
		return "", errors.New("The home folder of this account is unknown, so there is no folder for launchers.")
	}
	return dir, nil
}

// AliasPath returns the script path of the launcher named alias (.bat on Windows).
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

// written stores the profile and settings folder parsed from a launcher script.
type written struct {
	profile, folder string
}

// readAlias parses a launcher script icebath wrote, defaulting an omitted settings folder to the standard one.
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

// plainFolder returns the default icebath settings folder, the one used when ICEBATH_HOME is not set.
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

// OurAlias returns the script path if alias is a launcher icebath wrote, or empty otherwise.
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

// collision returns why launcher name cannot be written for profile target of the settings folder folder, or "": an invalid launcher
// name, a name icebath reserves, a launcher of another settings folder or profile, or another program of that name on PATH.
func collision(folder, name, target string) (string, error) {
	canon, err := Normalize(name)
	if err != nil {
		return "", err
	}
	if err := ValidAlias(canon); err != nil {
		return err.Error(), nil
	}
	if reserved(canon) {
		return fmt.Sprintf("%s is reserved by icebath.", canon), nil
	}
	expected, err := AliasPath(canon)
	if err != nil {
		return "", err
	}
	profile := canon
	if target != "" {
		if profile, err = Normalize(target); err != nil {
			return "", err
		}
	}
	if alias, ok := readAlias(expected); ok {
		if !sameFolder(alias.folder, folder) {
			return fmt.Sprintf("%s already starts the icebath server of a profile in %s.", canon, filepath.Clean(alias.folder)), nil
		}
		if alias.profile != profile {
			return fmt.Sprintf("%s already starts the icebath server on the profile %s.", canon, alias.profile), nil
		}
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
	return fmt.Sprintf("%s is already a program at %s.", canon, existing), nil
}

// AliasesOnPath reports whether AliasDir is present in PATH.
func AliasesOnPath() (bool, error) {
	dir, err := AliasDir()
	if err != nil {
		return false, err
	}
	return slices.Contains(filepath.SplitList(os.Getenv("PATH")), dir), nil
}

// script returns the text of the launcher that starts the icebath program exe as the server of the settings folder folder on the
// profile profile. It passes no arguments: the program takes none, and the environment picks the folder and the profile.
func script(folder, profile, exe string) []byte {
	if runtime.GOOS == "windows" {
		// setlocal keeps ICEBATH_HOME and ICEBATH_PROFILE out of the shell that runs the launcher, and a doubled percent sign is a plain
		// one in a batch file. The comment line stays as written, because readAlias reads the folder from it.
		literal := strings.NewReplacer("%", "%%").Replace
		return fmt.Appendf(nil, "@echo off\r\nsetlocal\r\nrem %s %s in %s\r\nset \"%s=%s\"\r\nset \"%s=%s\"\r\n\"%s\"\r\n", aliasMarker,
			profile, folder, home.Variable, literal(folder), config.ProfileVariable, profile, literal(exe))
	}
	return fmt.Appendf(nil, "#!/bin/sh\n# %s %s in %s\n%s=%s %s=%s exec %s\n", aliasMarker, profile, folder, home.Variable,
		strs.Quote(folder), config.ProfileVariable, profile, strs.Quote(exe))
}

// makeAlias writes the launcher name that starts the icebath server of the settings folder folder on the profile target (name itself when
// target is empty). The folder is written into the script, so the launcher serves the same settings folder whatever ICEBATH_HOME says.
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
	exe, err := install.Starter()
	if err != nil {
		return "", err
	}
	dir, err := AliasDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("Could not create the folder %s: %s.", dir, failure(err))
	}
	path, err := AliasPath(canon)
	if err != nil {
		return "", err
	}
	mode := os.FileMode(0o755)
	if runtime.GOOS == "windows" {
		mode = 0o644
	}
	if err := fsx.Write(path, script(folder, profile, exe), mode); err != nil {
		return "", fmt.Errorf("Could not write the launcher %s: %s.", path, failure(err))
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

// RemoveAliasIn deletes the launcher named name if it starts the server of a profile in the settings folder folder, and reports whether
// it did.
func RemoveAliasIn(folder, name string) (bool, error) {
	return removeAlias(filepath.Clean(folder), name)
}

// removeAlias deletes the launcher script named name if it belongs to folder.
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

// followAlias rewrites every launcher of a renamed profile within folder.
func followAlias(folder, old, renamed string) (done, failed string) {
	all, err := allAliasesOf(folder)
	if err != nil {
		return "", "Could not look up the launchers of " + old + ": " + failure(err) + "."
	}
	list := all[old]
	if len(list) == 0 {
		return "", ""
	}
	ownsRenamed := slices.Contains(list, renamed)
	var notes, errs []string
	if ownsRenamed {
		if _, err := makeAlias(folder, renamed, ""); err != nil {
			errs = append(errs, strs.Sentence(err.Error()))
		} else {
			notes = append(notes, "Launcher "+renamed+" now starts the icebath server on the profile "+renamed+".")
		}
	}
	for _, alias := range list {
		switch alias {
		case renamed:
			continue
		case old:
			if _, err := removeAlias(folder, old); err != nil {
				errs = append(errs, "Could not remove the launcher "+old+": "+failure(err)+".")
				continue
			}
			if ownsRenamed {
				continue
			}
			conflict, err := collision(folder, renamed, renamed)
			switch {
			case err != nil:
				errs = append(errs, "Could not write the launcher "+renamed+": "+failure(err)+".")
			case conflict != "":
				errs = append(errs, "The launcher "+renamed+" was not written because "+strs.Lower(strings.TrimSuffix(conflict, "."))+".")
			default:
				if _, err := makeAlias(folder, renamed, ""); err != nil {
					errs = append(errs, strs.Sentence(err.Error()))
				} else {
					notes = append(notes, "Launcher "+old+" is renamed to "+renamed+".")
				}
			}
		default:
			if _, err := makeAlias(folder, alias, renamed); err != nil {
				errs = append(errs, strs.Sentence(err.Error()))
				continue
			}
			notes = append(notes, "Launcher "+alias+" now starts the icebath server on the profile "+renamed+".")
		}
	}
	return strings.Join(notes, " "), strings.Join(errs, " ")
}

// dropAlias removes every launcher icebath wrote for a deleted profile in folder.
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
		return "", "Could not look up the launchers of " + name + ": " + failure(err) + "."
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
		failed = "Could not remove the launcher " + strs.And(kept) + "."
	}
	if len(removed) > 0 {
		done = "Removed the launcher " + strs.And(removed) + "."
	}
	return done, failed
}

// AllAliasesIn returns every launcher that starts the icebath server of a profile in the settings folder folder, sorted, by profile name.
func AllAliasesIn(folder string) (map[string][]string, error) {
	return allAliasesOf(filepath.Clean(folder))
}

// aliasesOf scans AliasDir for the launchers of folder, one per profile, preferring one with its own name over the profile's name.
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

// allAliasesOf scans AliasDir for every launcher of folder, sorted alphabetically per profile.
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
		// The extension is what follows the last dot that does not start the name: a launcher has none on Unix and .bat on Windows.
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

// aliases keeps launcher scripts in step when profiles are renamed or deleted.
type aliases struct {
	config *config.Config
}

// Delete removes the launchers of a deleted profile.
func (a aliases) Delete(profile string) error {
	if _, failed := dropAlias(a.config.Dir(), profile); failed != "" {
		return Worded(failed)
	}
	return nil
}

// Move rewrites the launchers of a renamed profile.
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
