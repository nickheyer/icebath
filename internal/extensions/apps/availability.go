package apps

import (
	"cmp"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Availability states of a declaration on this computer.
const (
	// Available: the application is installed, new enough, and any GPU it needs is here.
	Available = "available"
	// NoRequirements: the server requires neither an application nor a GPU.
	NoRequirements = "no_requirements"
	// Missing: the application is not installed.
	Missing = "missing_app"
	// TooOld: every installed copy of the application is older than the version required.
	TooOld = "version_too_old"
	// UnsupportedOS: the server declares no application for this operating system.
	UnsupportedOS = "unsupported_os"
	// UnsupportedGPU: the server needs a GPU this computer does not have.
	UnsupportedGPU = "unsupported_gpu"
)

// Availability is whether a declaration's requirements hold on this computer: the state, the version and path of the copy judged,
// and the version required.
type Availability struct {
	State, Version, Path, MinVersion string
}

// Offerable reports whether the server may be offered.
func (a Availability) Offerable() bool {
	return a.State == Available || a.State == NoRequirements
}

// Availability judges the declaration on this computer from file metadata, the version source and the cached GPU class. It starts no
// program, opens no connection and keeps no cache.
func (d Declaration) Availability() Availability {
	gpu := d.Requires.GPU
	if !d.Requires.App && gpu == "" {
		return Availability{State: NoRequirements}
	}
	def, declared := d.Apps[runtime.GOOS]
	if d.Requires.App && !declared {
		return Availability{State: UnsupportedOS, MinVersion: d.Requires.MinVersion}
	}
	// A GPU class that could not be read passes: refusing on a failed read would lock out computers that have the GPU, and the MCP
	// connection check still applies.
	if gpu != "" {
		if class := proc.ReadHost().GPUClass; class != gpu && class != proc.GPUUnknown {
			return Availability{State: UnsupportedGPU, MinVersion: d.Requires.MinVersion}
		}
	}
	if !d.Requires.App {
		return Availability{State: NoRequirements}
	}
	found := locate(def)
	var present []string
	for _, hit := range found {
		if hit.present {
			present = append(present, hit.path)
		}
	}
	looked := ""
	switch {
	case len(present) > 0:
		looked = present[0]
	case len(found) > 0:
		looked = found[0].path
	}
	if len(present) == 0 {
		return Availability{State: Missing, Path: looked, MinVersion: d.Requires.MinVersion}
	}
	if def.Version == "none" {
		return Availability{State: Available, Path: looked, MinVersion: d.Requires.MinVersion}
	}
	if d.Requires.MinVersion == "" {
		return Availability{State: Available, Version: versionOf(def, present[0]), Path: looked}
	}
	// Every present copy is read, so an old copy found first does not hide a newer one found later; the order of the locations only
	// breaks ties among copies that qualify.
	best := Availability{State: TooOld, Path: looked, MinVersion: d.Requires.MinVersion}
	var top []int
	for _, path := range present {
		version := versionOf(def, path)
		if version == "" {
			continue
		}
		if AtLeast(version, d.Requires.MinVersion) {
			return Availability{State: Available, Version: version, Path: path, MinVersion: d.Requires.MinVersion}
		}
		if parts, ok := numbers(version); ok && (top == nil || compareParts(parts, top) > 0) {
			top, best.Version, best.Path = parts, version, path
		}
	}
	return best
}

// numbers returns the dot-separated numbers of version, or false when it is not such a version.
func numbers(version string) ([]int, bool) {
	if !versionShape.MatchString(version) {
		return nil, false
	}
	var out []int
	for part := range strings.SplitSeq(version, ".") {
		n, err := strconv.Atoi(part)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// versionShape matches a version of up to nine-digit numbers separated by dots.
var versionShape = regexp.MustCompile(`^[0-9]{1,9}(?:\.[0-9]{1,9})*$`)

// compareParts compares two versions number by number, a missing number counting as 0.
func compareParts(a, b []int) int {
	for i := range max(len(a), len(b)) {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if c := cmp.Compare(x, y); c != 0 {
			return c
		}
	}
	return 0
}

// AtLeast reports whether found is minimum or newer, comparing dot-separated numbers and failing closed on any other shape.
func AtLeast(found, minimum string) bool {
	a, okA := numbers(found)
	b, okB := numbers(minimum)
	return okA && okB && compareParts(a, b) >= 0
}

// hit is one place looked at and whether the application is there.
type hit struct {
	path    string
	present bool
}

// locate looks at every location of def in order and returns each place looked at.
func locate(def Def) []hit {
	var out []hit
	for _, at := range def.Places {
		switch at.Kind {
		case "path":
			out = append(out, pathHits(def, at.Value)...)
		case "command":
			out = append(out, commandHits(at.Value)...)
		case "uninstall_registry":
			// An install folder on a network share is skipped, so a presence check never touches the network.
			for _, entry := range uninstallEntries(at.Value) {
				if entry.location != "" && !strings.HasPrefix(entry.location, `\\`) && !strings.HasPrefix(entry.location, "//") {
					out = append(out, look(def, filepath.Join(entry.location, filepath.FromSlash(at.File))))
				}
			}
		case "app_bundle":
			out = append(out, within(def, applicationDirs(), at.Value)...)
		case "flatpak":
			out = append(out, within(def, flatpakDirs(), at.Value)...)
		case "snap":
			out = append(out, within(def, snapDirs(), at.Value)...)
		}
	}
	return out
}

// look returns the hit for path, present when it is absolute and holds the application.
func look(def Def, path string) hit {
	return hit{path: path, present: filepath.IsAbs(path) && there(def.Presence, path)}
}

// there reports whether path holds an application of presence kind: a regular file, or a bundle folder with Contents/Info.plist.
func there(presence, path string) bool {
	if presence == Bundle {
		return fsx.IsDir(path) && fsx.IsFile(filepath.Join(path, "Contents", "Info.plist"))
	}
	return fsx.IsFile(path)
}

// within returns the hits for name in each of dirs.
func within(def Def, dirs []string, name string) []hit {
	var out []hit
	for _, dir := range dirs {
		out = append(out, look(def, filepath.Join(expand(dir), name)))
	}
	return out
}

// pathHits returns the hits for a path location. A path with an unexpanded variable is never present, and a * segment stands for a
// versioned folder: every match is looked at, the highest version first.
func pathHits(def Def, value string) []hit {
	target := filepath.FromSlash(expand(value))
	if !filepath.IsAbs(target) || strings.ContainsAny(target, "%$") {
		return []hit{{path: target}}
	}
	if !strings.Contains(target, "*") {
		return []hit{look(def, target)}
	}
	parts := strings.Split(target, "*")
	for i, part := range parts {
		parts[i] = globEscape(part)
	}
	matches, err := filepath.Glob(strings.Join(parts, "*"))
	if err != nil || len(matches) == 0 {
		return []hit{{path: target}}
	}
	slices.SortFunc(matches, func(a, b string) int { return compareOrder(order(b), order(a)) })
	out := make([]hit, 0, len(matches))
	for _, match := range matches {
		out = append(out, look(def, match))
	}
	return out
}

// globEscape returns part with the characters a glob pattern reads specially matched literally.
func globEscape(part string) string {
	var b strings.Builder
	for _, r := range part {
		switch {
		case r == '*' || r == '?' || r == '[':
			b.WriteByte('[')
			b.WriteRune(r)
			b.WriteByte(']')
		case r == '\\' && filepath.Separator != '\\':
			b.WriteString(`\\`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// orderPart is one run of a path split into digits and other text, for sorting paths by the version numbers in them.
type orderPart struct {
	number bool
	n      int
	text   string
}

// digitRuns splits text into runs of digits and runs of anything else.
var digitRuns = regexp.MustCompile(`\d+|\D+`)

// order splits path into the runs compareOrder sorts by.
func order(path string) []orderPart {
	var out []orderPart
	for _, run := range digitRuns.FindAllString(path, -1) {
		if n, err := strconv.Atoi(run); err == nil {
			out = append(out, orderPart{number: true, n: n})
		} else {
			out = append(out, orderPart{text: run})
		}
	}
	return out
}

// compareOrder compares two split paths run by run: text sorts before a number, numbers by value and text by its bytes, and a path that
// is a prefix of the other sorts first.
func compareOrder(a, b []orderPart) int {
	for i := range min(len(a), len(b)) {
		x, y := a[i], b[i]
		switch {
		case x.number != y.number && x.number:
			return 1
		case x.number != y.number:
			return -1
		case x.number:
			if c := cmp.Compare(x.n, y.n); c != 0 {
				return c
			}
		default:
			if c := strings.Compare(x.text, y.text); c != 0 {
				return c
			}
		}
	}
	return cmp.Compare(len(a), len(b))
}

// commandHits looks name up on PATH and in the folders where tools install outside it.
func commandHits(name string) []hit {
	if found, err := exec.LookPath(name); err == nil {
		if full, err := filepath.Abs(found); err == nil {
			return []hit{{path: full, present: true}}
		}
	}
	var out []hit
	for _, dir := range commandDirs() {
		candidate := filepath.Join(expand(dir), name)
		if !filepath.IsAbs(candidate) || strings.ContainsAny(candidate, "%$") {
			continue
		}
		if found, err := exec.LookPath(candidate); err == nil {
			out = append(out, hit{path: found, present: true})
			continue
		}
		out = append(out, hit{path: candidate})
	}
	return out
}

// expand returns path with a leading ~ and its variables expanded: $VAR and ${VAR} everywhere, and %VAR% on Windows. A variable that is
// not set stays as written, so a path that names one is never present.
func expand(path string) string {
	path = expandPercent(fsx.ExpandHome(path))
	return os.Expand(path, func(name string) string {
		if value, ok := os.LookupEnv(name); ok {
			return value
		}
		return "${" + name + "}"
	})
}

// versionOf returns the version def's version source reports for the copy at path, or "" when it cannot be read. A vendor's version
// data is untrusted input, so a failure to read it never stops the caller.
func versionOf(def Def, path string) string {
	var version string
	var err error
	switch def.Version {
	case "plist":
		version, err = plistVersion(path)
	case "pe_resource":
		version, err = peVersion(path)
	case "uninstall_registry":
		if entries := uninstallEntries(def.VersionArg); len(entries) > 0 {
			version = entries[0].version
		}
	}
	if err != nil {
		return ""
	}
	return strings.TrimSpace(version)
}

// uninstall is one Windows uninstall entry: its display name, version and install folder, each empty when the entry leaves it out.
type uninstall struct {
	name, version, location string
}
