package profile

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Aliased reports a change to a launcher: a script that starts the icebath server of this settings folder on a profile.
type Aliased struct {
	Alias, Path string
	// Removed is true when a launcher was removed.
	Removed bool
	// OnPath is false while the launcher folder is not on PATH.
	OnPath bool
	Folder string
	// Note is the summary sentence for the user.
	Note string
}

// ShellAlias is a launcher that starts the icebath server of this settings folder on a profile.
type ShellAlias struct {
	Alias, Profile, Path string
	// Orphan is true when the profile it starts on no longer exists.
	Orphan bool
}

// aliasFolder returns the launcher folder and whether it is on PATH.
func aliasFolder() (string, bool) {
	dir, err := AliasDir()
	if err != nil {
		return "", false
	}
	onPath, _ := AliasesOnPath()
	return filepath.Clean(dir), onPath
}

// OffPath is the sentence that tells the user the launcher folder is not on PATH and how to put it there.
func OffPath(folder string) string {
	return "The folder " + folder + " is not on PATH yet, so the launcher runs only by its full path. Send /path setup --yes to put it " +
		"on PATH."
}

// SetAlias writes the launcher alias (the profile name when empty) that starts the icebath server of this settings folder on the
// profile name.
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
	conflict, err := collision(dataDir, command, canon)
	switch {
	case err != nil:
		return Aliased{}, Worded("Could not check the launcher name " + command + ": " + failure(err) + ".")
	case conflict != "":
		return Aliased{}, &ValueError{conflict + " Choose another name for the launcher."}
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
		Note: "Launcher " + command + " now starts the icebath server on the profile " + canon + "."}
	if !onPath {
		out.Note += " " + OffPath(folder)
	}
	return out, nil
}

// RemoveShellAlias removes the launcher alias (the profile name when empty) of the profile name. The profile need not exist, because a
// launcher can outlive the profile it starts on. A launcher with its own name is refused for a missing profile, and removing a leftover
// launcher takes its own name.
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
		return Aliased{}, Worded("Could not remove the launcher " + command + ": " + failure(err) + ".")
	}
	folder, onPath := aliasFolder()
	out := Aliased{Alias: command, Removed: removed, OnPath: onPath, Folder: folder}
	switch {
	case removed:
		out.Note = "Removed the launcher " + command + "."
	case !exists:
		return Aliased{}, &NotFoundError{"There is no launcher " + command + " and no profile " + canon + ". The list of launchers shows " +
			"those left by deleted profiles."}
	default:
		out.Note = "There is no launcher " + command + " to remove."
	}
	return out, nil
}

// ShellAliases lists every launcher that starts the icebath server of this settings folder on a profile, marking those whose profile no
// longer exists, with the launcher folder and whether it is on PATH.
func (p *Profiles) ShellAliases() ([]ShellAlias, string, bool, error) {
	folder, onPath := aliasFolder()
	if folder == "" {
		return nil, "", false, nil
	}
	all, err := p.AllAliases()
	if err != nil {
		return nil, folder, onPath, err
	}
	var out []ShellAlias
	for name, commands := range all {
		orphan := !p.Exists(name)
		for _, command := range commands {
			path, err := AliasPath(command)
			if err != nil {
				continue
			}
			out = append(out, ShellAlias{Alias: command, Profile: name, Path: filepath.Clean(path), Orphan: orphan})
		}
	}
	slices.SortFunc(out, func(a, b ShellAlias) int { return strings.Compare(a.Alias, b.Alias) })
	return out, folder, onPath, nil
}

// Aliases returns a map from profile name to its main launcher for this settings folder.
func (p *Profiles) Aliases() (map[string]string, error) {
	return aliasesOf(filepath.Clean(p.config.Dir()))
}

// AllAliases returns a map from profile name to all its launchers, sorted, for this settings folder.
func (p *Profiles) AllAliases() (map[string][]string, error) {
	return allAliasesOf(filepath.Clean(p.config.Dir()))
}
