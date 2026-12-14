package profile

import (
	"cmp"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Aliased reports a shell command change.
type Aliased struct {
	Alias, Path string
	// Removed is true when a command was removed.
	Removed bool
	// OnPath is false while the shell command folder is not on PATH.
	OnPath bool
	Folder string
	// Note is the summary sentence for the user.
	Note string
}

// ShellAlias is a shell command that opens a profile in this data folder.
type ShellAlias struct {
	Alias, Profile, Path string
	// Orphan is true when the profile it opens no longer exists.
	Orphan bool
}

// aliasFolder returns the shell command folder and whether it is on PATH.
func aliasFolder() (string, bool) {
	dir, err := AliasDir()
	if err != nil {
		return "", false
	}
	onPath, _ := AliasesOnPath()
	return filepath.Clean(dir), onPath
}

// SetAlias creates the shell command alias (the profile name when empty) that opens the profile name.
func (p *Profiles) SetAlias(name, alias string) (Aliased, error) {
	canon, err := Canon(name)
	if err != nil {
		return Aliased{}, err
	}
	if !p.Exists(canon) {
		return Aliased{}, missing(canon)
	}
	command, err := Normalize(cmp.Or(strings.TrimSpace(alias), canon))
	if err != nil {
		return Aliased{}, err
	}
	if err := ValidAlias(command); err != nil {
		return Aliased{}, &ValueError{strs.Sentence(err.Error())}
	}
	dataDir := filepath.Clean(p.config.Dir())
	conflict, err := collision(dataDir, command)
	switch {
	case err != nil:
		return Aliased{}, Worded("Could not check the shell command " + command + ": " + failure(err) + ".")
	case conflict != "":
		return Aliased{}, &ValueError{conflict + " Choose another name for the shell command."}
	}
	target := ""
	if command != canon {
		target = canon
	}
	path, err := makeAlias(dataDir, command, target)
	if err != nil {
		return Aliased{}, Worded(strs.Full(failure(err)))
	}
	folder, onPath := aliasFolder()
	out := Aliased{Alias: command, Path: filepath.Clean(path), OnPath: onPath, Folder: folder,
		Note: "Shell command " + command + " now opens icebath on the profile " + canon + "."}
	if !onPath {
		out.Note += " " + folder + " is not in your PATH yet; run /path to add it."
	}
	return out, nil
}

// RemoveShellAlias removes the shell command alias (the profile name when empty) that opens the profile name. The profile need not
// exist, because a command can outlive the profile it opened; a custom command name of a missing profile is refused, and removing a
// leftover command takes its own name.
func (p *Profiles) RemoveShellAlias(name, alias string) (Aliased, error) {
	canon, err := Normalize(name)
	if err != nil {
		return Aliased{}, err
	}
	command, err := Normalize(cmp.Or(strings.TrimSpace(alias), canon))
	if err != nil {
		return Aliased{}, err
	}
	if err := ValidAlias(command); err != nil {
		return Aliased{}, &ValueError{strs.Sentence(err.Error())}
	}
	exists := p.Exists(canon)
	if command != canon && !exists {
		return Aliased{}, missing(canon)
	}
	removed, err := removeAlias(filepath.Clean(p.config.Dir()), command)
	if err != nil {
		return Aliased{}, Worded("Could not remove the shell command " + command + ": " + failure(err) + ".")
	}
	folder, onPath := aliasFolder()
	out := Aliased{Alias: command, Removed: removed, OnPath: onPath, Folder: folder}
	switch {
	case removed:
		out.Note = "Removed the shell command " + command + "."
	case !exists:
		return Aliased{}, &NotFoundError{"There is no shell command " + command + " and no profile " + canon + ". The shell command list " +
			"shows commands left by deleted profiles."}
	default:
		out.Note = "There is no shell command " + command + " to remove."
	}
	return out, nil
}

// ShellAliases lists every shell command that opens a profile in this data folder, marking those whose profile no longer exists,
// with the command folder and whether it is on PATH.
func (p *Profiles) ShellAliases() ([]ShellAlias, string, bool, error) {
	folder, onPath := aliasFolder()
	if folder == "" {
		return nil, "", false, nil
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, folder, onPath, nil
		}
		return nil, folder, onPath, err
	}
	data := filepath.Clean(p.config.Dir())
	windows := runtime.GOOS == "windows"
	var out []ShellAlias
	for _, entry := range entries {
		path := filepath.Join(folder, entry.Name())
		ext := filepath.Ext(entry.Name())
		if strings.HasPrefix(entry.Name(), ".") || !fsx.IsFile(path) || windows && !strings.EqualFold(ext, ".bat") || !windows && ext != "" {
			continue
		}
		found, ok := readAlias(path)
		if !ok || !sameFolder(found.folder, data) {
			continue
		}
		out = append(out, ShellAlias{Alias: strings.TrimSuffix(entry.Name(), ext), Profile: found.profile, Path: path,
			Orphan: !p.Exists(found.profile)})
	}
	slices.SortFunc(out, func(a, b ShellAlias) int { return strings.Compare(a.Alias, b.Alias) })
	return out, folder, onPath, nil
}

// Aliases returns a map from profile name to primary launcher alias for this Profiles data directory.
func (p *Profiles) Aliases() (map[string]string, error) {
	return aliasesOf(filepath.Clean(p.config.Dir()))
}

// AllAliases returns a map from profile name to all sorted launcher aliases for this Profiles data directory.
func (p *Profiles) AllAliases() (map[string][]string, error) {
	return allAliasesOf(filepath.Clean(p.config.Dir()))
}

// AliasOf returns the primary launcher alias for profile in this Profiles data directory, or empty if none exists.
func (p *Profiles) AliasOf(profile string) (string, error) {
	canon, err := Normalize(profile)
	if err != nil {
		return "", err
	}
	aliases, err := p.Aliases()
	return aliases[canon], err
}
