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

// Characters of a candidate alias read when looking for the line icebath wrote in it
const aliasHead = 8192

// What every alias icebath writes says ahead of the profile it opens, then " in " and its settings folder
const aliasMarker = "icebath -p"

// Folder of the aliases, short commands that open icebath on a profile: the user's folder of the commands icebath puts on PATH
func AliasDir() (string, error) {
	dir := install.Bin(false)
	if dir == "" {
		return "", errors.New("This computer has no home folder for this user, so there is nowhere to put a shell command.")
	}
	return dir, nil
}

// File of an alias in the folder of aliases, a .bat on Windows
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

// First characters of a text file, a byte order mark dropped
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

// An alias icebath wrote, as its file says: the profile it opens and the settings folder of that profile
type written struct {
	profile, folder string
}

// What the alias file says, false for a file that is no alias icebath wrote. An alias that names no folder opens the folder icebath uses
// when ICEBATH_HOME is not set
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

// Settings folder icebath uses when ICEBATH_HOME is not set, empty when the system names no config folder
func plainFolder() string {
	configured, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	suffix, _ := home.Suffix(os.Getenv(home.SuffixVariable))
	return filepath.Join(configured, home.Name+suffix)
}

// Whether two names of settings folders name one folder
func sameFolder(a, b string) bool {
	return a != "" && b != "" && fsx.Resolved(filepath.Clean(a)) == fsx.Resolved(filepath.Clean(b))
}

// Settings folder this process's command line works in, as Home names it. Empty when there is none
func currentFolder() string {
	root, _, err := Home()
	if err != nil {
		return ""
	}
	return root
}

// Alias icebath wrote under the name, of any settings folder, empty when there is none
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

// Why the name can't be an alias, empty when it can: reserved, a command of icebath, an alias of another settings folder, or a command
// already on the PATH that is not an alias icebath wrote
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
		return fmt.Sprintf("%s is a name icebath keeps for itself.", canon), nil
	}
	if subcommands[canon] {
		return fmt.Sprintf("%s is the name of an icebath command.", canon), nil
	}
	expected, err := AliasPath(canon)
	if err != nil {
		return "", err
	}
	if alias, ok := readAlias(expected); ok && !sameFolder(alias.folder, folder) {
		return fmt.Sprintf("%s already opens a profile in the settings folder %s.", canon, filepath.Clean(alias.folder)), nil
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
	return fmt.Sprintf("%s is already a command on this computer, at %s.", canon, existing), nil
}

// Whether the folder of aliases is on the PATH
func AliasesOnPath() (bool, error) {
	dir, err := AliasDir()
	if err != nil {
		return false, err
	}
	return slices.Contains(filepath.SplitList(os.Getenv("PATH")), dir), nil
}

// Writes the alias that opens icebath on the profile target, or on the profile of its own name, of the settings folder this command line
// works in: its file, or an error saying why it could not be written
func MakeAlias(name, target string) (string, error) {
	return makeAlias(currentFolder(), name, target)
}

// Writes the alias that opens icebath on the profile of the settings folder, the folder written into it so it opens that one whatever
// ICEBATH_HOME says where it runs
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
		return "", fmt.Errorf("The folder %s could not be made: %s.", dir, failure(err))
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
		// setlocal keeps the folder out of the console the command runs in
		err = fsx.Write(path, []byte(fmt.Sprintf("@echo off\r\nsetlocal\r\nrem %s %s in %s\r\nset \"%s=%s\"\r\n\"%s\" -p %s %%*\r\n", aliasMarker,
			profile, folder, home.Variable, folder, exe, profile)), 0o644)
	} else {
		err = fsx.Write(path, []byte(fmt.Sprintf("#!/bin/sh\n# %s %s in %s\n%s=%s exec %s -p %s \"$@\"\n", aliasMarker, profile, folder,
			home.Variable, strs.Quote(folder), strs.Quote(exe), profile)), 0o755)
	}
	if err != nil {
		return "", fmt.Errorf("The shell command %s could not be written: %s.", path, failure(err))
	}
	return path, nil
}

// Reason a file operation failed followed by the path it failed on
func failure(err error) string {
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		return pathErr.Err.Error() + " at " + pathErr.Path
	}
	return strings.TrimSuffix(strings.TrimSpace(err.Error()), ".")
}

// Removes the alias icebath wrote under the name for the settings folder this command line works in, whether there was one
func RemoveAlias(name string) (bool, error) {
	return removeAlias(currentFolder(), name)
}

// Removes the alias icebath wrote under the name for the settings folder, whether there was one. An alias of another folder stays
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

// Writes the shell command that opens icebath on the profile, named after it: what was done, or why nothing was, each a sentence
func Command(name string) (done, failed string) {
	collision, err := Collision(name)
	switch {
	case err != nil:
		return "", "The shell command could not be made: " + failure(err) + "."
	case collision != "":
		return "", "No shell command was made, because " + strs.Lower(strings.TrimSuffix(collision, ".")) + "."
	}
	path, err := MakeAlias(name, "")
	if err != nil {
		return "", strs.Sentence(err.Error())
	}
	if onPath, err := AliasesOnPath(); err == nil && !onPath {
		dir, _ := AliasDir()
		return "Made the shell command " + filepath.Clean(path) + ". " + filepath.Clean(dir) + " is not on your PATH yet: /path puts it there, so it " +
			"runs by its name.", ""
	}
	canon, _ := Normalize(name)
	return "The shell command " + canon + " opens icebath on this profile.", ""
}

// Moves the shell commands of a renamed profile of the settings folder to its new name: one named after the profile takes the new name,
// one named otherwise opens the new name. Nothing for a profile that had none
func followAlias(folder, old, renamed string) (done, failed string) {
	aliases, err := aliasesOf(folder)
	if err != nil {
		return "", "icebath could not look for the shell command for " + old + ": " + failure(err) + "."
	}
	alias, ok := aliases[old]
	if !ok {
		return "", ""
	}
	if alias != old {
		if _, err := makeAlias(folder, alias, renamed); err != nil {
			return "", strs.Sentence(err.Error())
		}
		return "The shell command " + alias + " opens " + renamed + " now.", ""
	}
	if _, err := removeAlias(folder, old); err != nil {
		return "", "The shell command " + old + " could not be removed: " + failure(err) + "."
	}
	collision, err := collision(folder, renamed)
	switch {
	case err != nil:
		return "", "No shell command named " + renamed + " was made: " + failure(err) + "."
	case collision != "":
		return "", "No shell command named " + renamed + " was made, because " + strs.Lower(strings.TrimSuffix(collision, ".")) + "."
	}
	if _, err := makeAlias(folder, renamed, ""); err != nil {
		return "", strs.Sentence(err.Error())
	}
	return "The shell command is " + renamed + " now.", ""
}

// dropAlias removes the shell commands icebath wrote for a deleted profile in the settings folder.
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
		return "", "icebath could not look for the shell command for " + name + ": " + failure(err) + "."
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
		failed = "The shell command " + strs.And(kept) + " could not be removed."
	}
	if len(removed) > 0 {
		done = "Removed the shell command " + strs.And(removed) + "."
	}
	return done, failed
}

// Alias that opens the profile of the settings folder this command line works in, empty when none does
func AliasOf(profile string) (string, error) {
	canon, err := Normalize(profile)
	if err != nil {
		return "", err
	}
	aliases, err := Aliases()
	return aliases[canon], err
}

// Alias of each profile of the settings folder this command line works in, read in one pass over the folder of aliases, one named otherwise
// winning over one named for the profile
func Aliases() (map[string]string, error) {
	return aliasesOf(currentFolder())
}

// Alias of each profile of the settings folder, one named otherwise winning over one named for the profile
func aliasesOf(folder string) (map[string]string, error) {
	out := map[string]string{}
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
		// The extension after the last dot, none for a name whose only dot leads it: an alias has none, and is a .bat on Windows, as
		// AliasPath writes it
		ext := ""
		if at := strings.LastIndex(entry.Name(), "."); at > 0 {
			ext = entry.Name()[at:]
		}
		if windows && ext != ".bat" || !windows && ext != "" {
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
		if _, have := out[found.profile]; alias != found.profile || !have {
			out[found.profile] = alias
		}
	}
	return out, nil
}

// The shell commands of the profiles of the settings folder as profiles are renamed and deleted, in every process that follows the act
type aliases struct {
	config *config.Config
}

// Removes the shell commands of a deleted profile
func (a aliases) Delete(profile string) error {
	if _, failed := dropAlias(a.config.Dir(), profile); failed != "" {
		return Worded(failed)
	}
	return nil
}

// Moves the shell commands of a renamed profile to its new name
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
