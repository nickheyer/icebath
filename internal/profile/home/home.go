// Package home resolves the icebath data directory, folder permissions, and ownership from environment variables and system facts.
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
	"sync"
	"unicode"
)

// Environment variables controlling the home directory.
const (
	// Directory for icebath settings and profiles, or a single pinned profile directory.
	Variable = "ICEBATH_HOME"
	// Suffix appended to the default directory name, such as -beta for icebath-beta.
	SuffixVariable = "ICEBATH_DATA_DIR_SUFFIX"
	// Octal permissions mode for created directories.
	ModeVariable = "ICEBATH_HOME_MODE"
	// Variables delegating directory permissions to the deployment or container.
	SkipVariable      = "ICEBATH_SKIP_CHMOD"
	ContainerVariable = "ICEBATH_CONTAINER"
)

// Environment variables specifying directory ownership when running as root, listing icebath names before NAS aliases.
var (
	UIDVariables = []string{"ICEBATH_UID", "PUID"}
	GIDVariables = []string{"ICEBATH_GID", "PGID"}
)

// Name is the default directory name under the user's config directory before any suffix.
const Name = "icebath"

// Private is the default owner-only directory mode used unless overridden.
const Private fs.FileMode = 0o700

// suffixMost is the maximum length of the directory name suffix.
const suffixMost = 48

// idMost is the maximum UID/GID supported by the system or int; -1 leaves ownership unchanged.
const idMost = min(4294967294, math.MaxInt)

// profileName matches valid profile directory names.
var profileName = lazyRegexp(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Facts describes the process environment and system state used to resolve Home.
type Facts struct {
	// Getenv looks up environment variables for the process.
	Getenv func(name string) string
	// User is the user home directory (for ~ expansion), Config is the system config directory, and Cwd is the working directory.
	User, Config, Cwd string
	// Windows indicates Windows, where ACLs control access instead of POSIX modes and UIDs.
	Windows bool
	// Contained indicates a container environment where the deployment manages directory modes.
	Contained bool
	// Managed is the package manager controlling the installation and modes (such as nixos), or empty if unmanaged.
	Managed string
	// Imaged indicates the official icebath container image, where startup applies UID/GID variables to its account.
	Imaged bool
	// UID is the process effective user ID, or -1 if unavailable.
	UID int
	// OwnerUID and OwnerGID are the directory's current owner, or -1 if missing or unknown. Root preserves this owner when no variable overrides it.
	OwnerUID, OwnerGID int
}

// Home holds the resolved icebath directory layout, permissions, and ownership policy.
type Home struct {
	// Root is the icebath data directory, and Pinned is the profile name when ICEBATH_HOME targets a specific profile directory.
	Root, Pinned string
	// Suffix is the suffix appended to the default directory name, or empty.
	Suffix string
	// Mode is the directory mode enforced on startup, Made is the mode used when creating directories, ModeAsked is true when ICEBATH_HOME_MODE set the mode, and Kept identifies the external owner managing modes.
	Mode      fs.FileMode
	Made      fs.FileMode
	ModeAsked bool
	Kept      string
	// UID and GID specify directory ownership (-1 leaves unchanged), and By records the source.
	UID, GID int
	By       string
	// Refused lists full-sentence warnings for invalid or ignored environment variables.
	Refused []string
}

// Owned reports whether directory creation sets a specific owner UID or GID.
func (h Home) Owned() bool {
	return h.UID >= 0 || h.GID >= 0
}

// Open reports whether directory permissions allow group or world access.
func (h Home) Open() bool {
	return h.Kept == "" && h.Mode&0o077 != 0
}

// Resolve computes the Home directory path, permissions, and ownership from Facts.
func Resolve(f Facts) (Home, error) {
	h, err := f.root(func() string { return f.Cwd })
	if err != nil {
		return h, err
	}
	h.mode(f, func() string { return f.Managed }, func() bool { return f.Contained })
	h.owner(f, f.env())
	return h, nil
}

// Kept returns the Kept that Resolve reports for f, or "" when Resolve fails. The working directory, the package manager and the
// container check cost system calls, so Kept takes them as cwd, managed and contained in place of the Cwd, Managed and Contained fields
// of f, and calls each only when the answer depends on it: cwd when ICEBATH_HOME names a relative path, managed off Windows, and
// contained when no variable or earlier fact decides who keeps the modes.
func Kept(f Facts, cwd, managed func() string, contained func() bool) string {
	h, err := f.root(cwd)
	if err != nil {
		return ""
	}
	h.mode(f, managed, contained)
	return h.Kept
}

// env returns the Getenv of f, or a lookup that finds nothing when f has none.
func (f Facts) env() func(name string) string {
	if f.Getenv == nil {
		return func(string) string { return "" }
	}
	return f.Getenv
}

// root resolves the directory path, suffix and any pinned profile from f, with private modes and unchanged ownership. It calls cwd for
// the working directory only when ICEBATH_HOME names a relative path.
func (f Facts) root(cwd func() string) (Home, error) {
	h := Home{UID: -1, GID: -1, Mode: Private, Made: Private}
	getenv := f.env()
	suffix, problem := Suffix(getenv(SuffixVariable))
	if problem != "" {
		h.Refused = append(h.Refused, problem)
	}
	if raw := strings.TrimSpace(getenv(Variable)); raw != "" {
		dir := expand(raw, f.User, getenv)
		if !filepath.IsAbs(dir) {
			at := cwd()
			if at == "" {
				return h, fmt.Errorf("%s is %q, a relative path, without a working directory. Provide an absolute "+
					"path, such as %s.", Variable, raw, filepath.Join(string(filepath.Separator)+"srv", Name))
			}
			dir = filepath.Join(at, dir)
		}
		dir = filepath.Clean(dir)
		h.Root = dir
		if filepath.Base(filepath.Dir(dir)) == "profiles" && profileName().MatchString(filepath.Base(dir)) {
			h.Root, h.Pinned = filepath.Dir(filepath.Dir(dir)), filepath.Base(dir)
		}
		if suffix != "" {
			h.Refused = append(h.Refused, fmt.Sprintf("%s is ignored because %s specifies the full directory path.", SuffixVariable,
				Variable))
		}
	} else {
		if strings.TrimSpace(f.Config) == "" {
			return h, fmt.Errorf("No user config directory is available for icebath settings. Set %s to an explicit directory.",
				Variable)
		}
		h.Root, h.Suffix = filepath.Join(f.Config, Name+suffix), suffix
	}
	return h, nil
}

// Suffix validates ICEBATH_DATA_DIR_SUFFIX and returns the suffix or a full-sentence refusal reason.
func Suffix(raw string) (string, string) {
	if raw == "" {
		return "", ""
	}
	refused := func(why string) (string, string) {
		return "", fmt.Sprintf("%s is %q, which %s, so the default directory name %s is used.", SuffixVariable, raw, why, Name)
	}
	switch {
	case strings.TrimSpace(raw) == "":
		return refused("contains only spaces")
	case len(raw) > suffixMost:
		return refused("exceeds " + strconv.Itoa(suffixMost) + " characters")
	case strings.ContainsAny(raw, `/\<>:"|?*`):
		return refused(`contains a character not allowed in directory names on all platforms: / \ < > : " | ? *`)
	case strings.IndexFunc(raw, func(r rune) bool { return unicode.IsControl(r) || r == unicode.ReplacementChar }) >= 0:
		return refused("contains a control or invalid character")
	case strings.HasSuffix(raw, ".") || strings.HasSuffix(raw, " "):
		return refused("ends with a dot or space, which Windows strips from directory names")
	}
	return raw, ""
}

// ParseMode parses an octal folder permissions mode (with optional 0 or 0o prefix) that grants full owner access.
func ParseMode(raw string) (fs.FileMode, error) {
	text := strings.ToLower(strings.TrimSpace(raw))
	text = strings.TrimPrefix(text, "0o")
	bits, err := strconv.ParseUint(text, 8, 32)
	switch {
	case text == "" || err != nil && !errors.Is(err, strconv.ErrRange):
		return 0, fmt.Errorf("%s is %q, which is not a valid octal mode such as 0750.", ModeVariable, raw)
	case err != nil || bits > 0o7777:
		return 0, fmt.Errorf("%s is %q, which exceeds 7777, the maximum directory mode.", ModeVariable, raw)
	case bits&0o700 != 0o700:
		return 0, fmt.Errorf("%s is %q, which prevents the owner from reading, writing, or entering directories. Grant the "+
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

// Octal formats a file mode as a four-digit octal string.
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

// mode determines directory permissions and records warnings when ICEBATH_HOME_MODE is invalid or overridden. It calls managed for the
// package manager only off Windows, and contained only when no variable or earlier fact decides who keeps the modes.
func (h *Home) mode(f Facts, managed func() string, contained func() bool) {
	getenv := f.env()
	asked := strings.TrimSpace(getenv(ModeVariable))
	var mode fs.FileMode
	var err error
	if asked != "" {
		if mode, err = ParseMode(asked); err != nil {
			h.Refused = append(h.Refused, err.Error()+" It will be ignored.")
			asked = ""
		}
	}
	manager := ""
	if !f.Windows {
		manager = managed()
	}
	switch {
	case f.Windows:
		h.Kept = "Windows"
		h.Made = Private
		if asked != "" {
			h.Refused = append(h.Refused, ModeVariable+" is ignored because Windows uses ACLs instead of "+
				"POSIX modes, so icebath creates owner-only directories.")
		}
	case manager != "":
		h.Kept = "the package manager " + manager
		h.Made = 0o770
		if asked != "" {
			h.Refused = append(h.Refused, ModeVariable+" is ignored because "+manager+" manages installation directory modes.")
		}
	case asked != "":
		h.Mode, h.Made, h.ModeAsked = mode, mode, true
	case strings.TrimSpace(getenv(SkipVariable)) != "":
		h.Kept = SkipVariable
		h.Made = 0o777
	case strings.TrimSpace(getenv(ContainerVariable)) != "" || contained():
		h.Kept = "the container"
		h.Made = 0o777
	default:
		h.Made = h.Mode
	}
}

// asked parses the first non-empty UID or GID variable and returns its value, variable name, and any refusal message.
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
			return -1, name, fmt.Sprintf("%s is %q, which is not an integer, so ownership is unchanged.", name, raw)
		case err != nil || id < -1 || id > idMost:
			return -1, name, fmt.Sprintf("%s is %q, outside the valid range -1 to %d, so ownership is unchanged.", name, raw,
				idMost)
		}
		return int(id), name, ""
	}
	return -1, "", ""
}

// owner determines target directory UID/GID ownership from environment variables and process privileges.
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
		// Image startup applies UID/GID variables to the container user account.
	case f.Windows:
		if named {
			h.Refused = append(h.Refused, "ICEBATH_UID and ICEBATH_GID are ignored because Windows assigns ownership to accounts rather than "+
				"numeric IDs.")
		}
	case f.UID == 0 && (uid >= 0 || gid >= 0):
		h.UID, h.GID = uid, gid
		h.By = strings.Join(nonEmpty(uidName, gidName), " and ")
	case f.UID == 0 && !named && f.OwnerUID > 0:
		h.UID, h.GID, h.By = f.OwnerUID, f.OwnerGID, "the directory owner"
	case f.UID > 0 && uid >= 0 && uid != f.UID:
		h.Refused = append(h.Refused, fmt.Sprintf("%s requests owner %d, but icebath is running as user %d and cannot reassign ownership. Run "+
			"as that user or as root.", uidName, uid, f.UID))
	}
}

// nonEmpty returns the non-empty strings from texts.
func nonEmpty(texts ...string) []string {
	var out []string
	for _, text := range texts {
		if text != "" {
			out = append(out, text)
		}
	}
	return out
}

// expand resolves leading ~ and environment variables in path.
func expand(path, user string, getenv func(string) string) string {
	expanded := expandVariables(path, getenv)
	if user != "" && (expanded == "~" || strings.HasPrefix(expanded, "~/") || strings.HasPrefix(expanded, `~\`)) {
		expanded = filepath.Join(user, expanded[1:])
	}
	return expanded
}

// expandVariables substitutes $NAME and ${NAME} references using getenv.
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
