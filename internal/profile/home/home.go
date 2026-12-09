// Package home works out the folder of icebath's settings and profiles and how its folders are made, from the variables a user sets and
// what the system says: ICEBATH_HOME names the folder, ICEBATH_DATA_DIR_SUFFIX puts a suffix on the name of the default one so several
// installs or channels live side by side, ICEBATH_HOME_MODE names the mode its folders are made with in place of the owner's alone, and
// ICEBATH_UID and ICEBATH_GID (PUID and PGID, as NAS images name them) the owner a process running as root gives them to. It reads
// nothing itself: the caller hands it the variables and the facts, and what it can't take of them comes back in words
package home

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Variables that decide the home
const (
	// Folder of icebath's settings and profiles, or of one profile in it
	Variable = "ICEBATH_HOME"
	// Suffix of the name of the default folder, such as -beta for icebath-beta
	SuffixVariable = "ICEBATH_DATA_DIR_SUFFIX"
	// Mode its folders are made with, in octal
	ModeVariable = "ICEBATH_HOME_MODE"
	// Modes left to the deployment, as in a container
	SkipVariable      = "ICEBATH_SKIP_CHMOD"
	ContainerVariable = "ICEBATH_CONTAINER"
)

// Variables of the owner a process running as root gives the folders to, each before the name NAS images use for it
var (
	UIDVariables = []string{"ICEBATH_UID", "PUID"}
	GIDVariables = []string{"ICEBATH_GID", "PGID"}
)

// Name of the default folder in the user's config folder, before its suffix
const Name = "icebath"

// Mode of a folder that is its owner's alone, which every folder of the home is made with unless a variable asks for another
const Private fs.FileMode = 0o700

// Longest suffix the name of the folder takes
const suffixMost = 48

// Most id an owner may be given: the most a system numbers an owner with, or the most an int holds where that is less; -1 leaves an id
// as it is
const idMost = min(4294967294, math.MaxInt)

// Name a profile's folder has, as the profiles are named
var profileName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// What working out the home reads of this process and of the system
type Facts struct {
	// Variables of this process
	Getenv func(name string) string
	// The user's own home folder, which a ~ in ICEBATH_HOME stands for, and the config folder of the system for the user. Empty when the
	// system names none. The working folder, which a path ICEBATH_HOME names from it is taken from
	User, Config, Cwd string
	// The system is Windows, whose access lists decide who opens a folder rather than modes and ids
	Windows bool
	// The process runs in a container, whose deployment decides the modes
	Contained bool
	// Package manager that keeps the install and its modes, such as nixos. Empty for none
	Managed string
	// The process runs from the container image of icebath, whose start gives its account the ids the variables ask for
	Imaged bool
	// Effective user id of the process, -1 where the system has none
	UID int
	// OwnerUID and OwnerGID are the folder's current owner, or -1 when the folder is missing or its owner is unknown. A process running as
	// root gives the files it creates to that owner when no variable sets an owner, so it never takes a user's folder away from them
	OwnerUID, OwnerGID int
}

// The folder of icebath's settings and profiles and how its folders are made
type Home struct {
	// The folder, and the profile whose folder ICEBATH_HOME names when it names one
	Root, Pinned string
	// Suffix put on the name of the default folder, empty for none
	Suffix string
	// Mode the folders are set to each start, and Made, the mode icebath makes a folder with under the home's policy. ModeAsked when
	// ICEBATH_HOME_MODE named it. Kept, when not empty, says who decides the modes instead, so none is set: "the package manager nixos",
	// "the container", "ICEBATH_SKIP_CHMOD", "Windows"
	Mode      fs.FileMode
	Made      fs.FileMode
	ModeAsked bool
	Kept      string
	// Owner the folders and files are given to, -1 leaving that id as it is. By says what named it: a variable, or "the owner of the
	// folder"
	UID, GID int
	By       string
	// What of the variables is not taken, each in whole sentences: what was wrong, and what is done instead
	Refused []string
}

// Whether a process gives the folders and files of the home to an owner
func (h Home) Owned() bool {
	return h.UID >= 0 || h.GID >= 0
}

// Whether the mode of the folders lets others than the owner in: list or open them for the group or for everyone
func (h Home) Open() bool {
	return h.Kept == "" && h.Mode&0o077 != 0
}

// Works out the home from the facts: the folder ICEBATH_HOME names, its ~ and variables expanded, otherwise the system's config folder's
// icebath with ICEBATH_DATA_DIR_SUFFIX after the name. The mode of its folders, ICEBATH_HOME_MODE otherwise the owner's alone, unless a
// package manager, the container, ICEBATH_SKIP_CHMOD or Windows decides. The owner a process running as root gives them to. An error when
// no folder can be named at all
func Resolve(f Facts) (Home, error) {
	h := Home{UID: -1, GID: -1, Mode: Private, Made: Private}
	getenv := f.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	suffix, problem := Suffix(getenv(SuffixVariable))
	if problem != "" {
		h.Refused = append(h.Refused, problem)
	}
	if raw := strings.TrimSpace(getenv(Variable)); raw != "" {
		dir := expand(raw, f.User, getenv)
		if !filepath.IsAbs(dir) {
			if f.Cwd == "" {
				return h, fmt.Errorf("%s is %q, a relative path, and this process has no working folder. Give an absolute "+
					"path, such as %s.", Variable, raw, filepath.Join(string(filepath.Separator)+"srv", Name))
			}
			dir = filepath.Join(f.Cwd, dir)
		}
		dir = filepath.Clean(dir)
		h.Root = dir
		if filepath.Base(filepath.Dir(dir)) == "profiles" && profileName.MatchString(filepath.Base(dir)) {
			h.Root, h.Pinned = filepath.Dir(filepath.Dir(dir)), filepath.Base(dir)
		}
		if suffix != "" {
			h.Refused = append(h.Refused, fmt.Sprintf("%s is set, but %s sets the whole folder, so the suffix is not used.", SuffixVariable,
				Variable))
		}
	} else {
		if strings.TrimSpace(f.Config) == "" {
			return h, fmt.Errorf("The system has no config folder for this user, so icebath has nowhere to store its settings. Set %s to a folder.",
				Variable)
		}
		h.Root, h.Suffix = filepath.Join(f.Config, Name+suffix), suffix
	}
	h.mode(f, getenv)
	h.owner(f, getenv)
	return h, nil
}

// The suffix the variable puts on the name of the folder, and why it is not taken when it is not: it must make a name of a folder on every
// system, so no separator of paths, no character Windows refuses in a name, nothing unseen, no dot or space at its end, 48 characters at most
func Suffix(raw string) (string, string) {
	if raw == "" {
		return "", ""
	}
	refused := func(why string) (string, string) {
		return "", fmt.Sprintf("%s is %q, which %s, so the folder keeps its name %s.", SuffixVariable, raw, why, Name)
	}
	switch {
	case strings.TrimSpace(raw) == "":
		return refused("is only spaces")
	case len(raw) > suffixMost:
		return refused("is longer than " + strconv.Itoa(suffixMost) + " characters")
	case strings.ContainsAny(raw, `/\<>:"|?*`):
		return refused(`holds a character no name of a folder takes on every system: / \ < > : " | ? *`)
	case strings.IndexFunc(raw, func(r rune) bool { return unicode.IsControl(r) || r == unicode.ReplacementChar }) >= 0:
		return refused("holds a character no one sees")
	case strings.HasSuffix(raw, ".") || strings.HasSuffix(raw, " "):
		return refused("ends with a dot or a space, which Windows takes off a name")
	}
	return raw, ""
}

// The mode the text names in octal, an optional 0 or 0o before it: the permission bits with set-user, set-group and sticky bits; refused
// in words when it is no octal number, past 7777, or keeps the owner from listing, writing or entering the folders
func ParseMode(raw string) (fs.FileMode, error) {
	text := strings.ToLower(strings.TrimSpace(raw))
	text = strings.TrimPrefix(text, "0o")
	bits, err := strconv.ParseUint(text, 8, 32)
	switch {
	case text == "" || err != nil && !errors.Is(err, strconv.ErrRange):
		return 0, fmt.Errorf("%s is %q, which is not an octal mode such as 0750.", ModeVariable, raw)
	case err != nil || bits > 0o7777:
		return 0, fmt.Errorf("%s is %q, which is over 7777, the maximum folder mode.", ModeVariable, raw)
	case bits&0o700 != 0o700:
		return 0, fmt.Errorf("%s is %q, which keeps the owner from listing, changing or entering the folders icebath works in. Give the "+
			"owner 7, such as 0750.", ModeVariable, raw)
	}
	mode := fs.FileMode(bits & 0o777)
	if bits&0o4000 != 0 {
		mode |= fs.ModeSetuid
	}
	if bits&0o2000 != 0 {
		mode |= fs.ModeSetgid
	}
	if bits&0o1000 != 0 {
		mode |= fs.ModeSticky
	}
	return mode, nil
}

// The mode as a user writes it in octal, four digits
func Octal(mode fs.FileMode) string {
	bits := uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		bits |= 0o4000
	}
	if mode&fs.ModeSetgid != 0 {
		bits |= 0o2000
	}
	if mode&fs.ModeSticky != 0 {
		bits |= 0o1000
	}
	return fmt.Sprintf("%04o", bits)
}

// mode decides the folder mode, matching alpha: a package manager keeps the install's modes regardless of the request. Otherwise
// ICEBATH_HOME_MODE sets the mode. Otherwise a container, ICEBATH_CONTAINER or ICEBATH_SKIP_CHMOD leave the modes to the deployment.
// Otherwise only the owner can open the folders. On Windows, access lists decide who opens a folder, and icebath limits them to the owner
func (h *Home) mode(f Facts, getenv func(string) string) {
	asked := strings.TrimSpace(getenv(ModeVariable))
	var mode fs.FileMode
	var err error
	if asked != "" {
		if mode, err = ParseMode(asked); err != nil {
			h.Refused = append(h.Refused, err.Error()+" It is not used.")
			asked = ""
		}
	}
	switch {
	case f.Windows:
		h.Kept = "Windows"
		h.Made = Private
		if asked != "" {
			h.Refused = append(h.Refused, ModeVariable+" is set, but Windows decides who opens a folder by its access lists rather than "+
				"modes, so it is not used: icebath makes its folders its owner's alone there.")
		}
	case f.Managed != "":
		h.Kept = "the package manager " + f.Managed
		h.Made = 0o770
		if asked != "" {
			h.Refused = append(h.Refused, ModeVariable+" is set, but "+f.Managed+" manages the install and its folder modes, so it is "+
				"not used.")
		}
	case asked != "":
		h.Mode, h.Made, h.ModeAsked = mode, mode, true
	case strings.TrimSpace(getenv(SkipVariable)) != "":
		h.Kept = SkipVariable
		h.Made = 0o777
	case strings.TrimSpace(getenv(ContainerVariable)) != "" || f.Contained:
		h.Kept = "the container"
		h.Made = 0o777
	default:
		h.Made = h.Mode
	}
}

// The id the first set of the variables names, -1 for none, and the variable. Why one set is not taken: no whole number, or past the
// ids an owner takes
func asked(names []string, getenv func(string) string) (int, string, string) {
	for _, name := range names {
		raw := getenv(name)
		text := strings.TrimSpace(raw)
		if text == "" {
			continue
		}
		id, err := strconv.ParseInt(text, 10, 64)
		switch {
		case err != nil && !errors.Is(err, strconv.ErrRange):
			return -1, name, fmt.Sprintf("%s is %q, which is not a whole number, so the owner keeps that id.", name, raw)
		case err != nil || id < -1 || id > idMost:
			return -1, name, fmt.Sprintf("%s is %q, outside the ids from -1, which leaves the id, to %d, so the owner keeps that id.", name, raw,
				idMost)
		}
		return int(id), name, ""
	}
	return -1, "", ""
}

// Works out the owner the folders and files are given to: ICEBATH_UID and ICEBATH_GID (PUID and PGID) for a process running as root, the
// owner of the folder for one running as root that no variable names an owner for, nobody's for any other process, whose files are its own;
// Windows gives files to accounts, not ids
func (h *Home) owner(f Facts, getenv func(string) string) {
	uid, uidName, uidProblem := asked(UIDVariables, getenv)
	gid, gidName, gidProblem := asked(GIDVariables, getenv)
	for _, problem := range []string{uidProblem, gidProblem} {
		if problem != "" {
			h.Refused = append(h.Refused, problem)
		}
	}
	named := uidName != "" || gidName != ""
	switch {
	case f.Imaged:
		// The start of the image gives its account the ids, and the account is who this process works as
	case f.Windows:
		if named {
			h.Refused = append(h.Refused, "ICEBATH_UID and ICEBATH_GID are set, but Windows gives files to accounts rather than ids, so they "+
				"are not used.")
		}
	case f.UID == 0 && (uid >= 0 || gid >= 0):
		h.UID, h.GID = uid, gid
		h.By = strings.Join(nonEmpty(uidName, gidName), " and ")
	case f.UID == 0 && !named && f.OwnerUID > 0:
		h.UID, h.GID, h.By = f.OwnerUID, f.OwnerGID, "the owner of the folder"
	case f.UID > 0 && uid >= 0 && uid != f.UID:
		h.Refused = append(h.Refused, fmt.Sprintf("%s asks for the owner %d, but icebath runs as the user %d, who can't give files away. Run "+
			"it as that user, or as root, which gives them.", uidName, uid, f.UID))
	}
}

// The texts that are not empty
func nonEmpty(texts ...string) []string {
	var out []string
	for _, text := range texts {
		if text != "" {
			out = append(out, text)
		}
	}
	return out
}

// The path with its ~ as the user's home and its $NAME and ${NAME} as the variables
func expand(path, user string, getenv func(string) string) string {
	expanded := expandVariables(path, getenv)
	if user != "" && (expanded == "~" || strings.HasPrefix(expanded, "~/") || strings.HasPrefix(expanded, `~\`)) {
		expanded = filepath.Join(user, expanded[1:])
	}
	return expanded
}

// The text with each $NAME and ${NAME} as the variable of the name
func expandVariables(text string, getenv func(string) string) string {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '$' || i+1 >= len(text) {
			b.WriteByte(text[i])
			continue
		}
		if text[i+1] == '{' {
			if end := strings.IndexByte(text[i+2:], '}'); end >= 0 {
				b.WriteString(getenv(text[i+2 : i+2+end]))
				i += end + 2
				continue
			}
			b.WriteByte(text[i])
			continue
		}
		j := i + 1
		for j < len(text) && (text[j] == '_' || unicode.IsLetter(rune(text[j])) || unicode.IsDigit(rune(text[j]))) {
			j++
		}
		if j == i+1 {
			b.WriteByte(text[i])
			continue
		}
		b.WriteString(getenv(text[i+1 : j]))
		i = j - 1
	}
	return b.String()
}
