package install

import (
	"bufio"
	"bytes"
	"cmp"
	"debug/buildinfo"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Main package and module paths expected in icebath binary build metadata.
const (
	mainPackage = "github.com/lotekrelay/icebath/v2/cmd/icebath"
	mainModule  = "github.com/lotekrelay/icebath/v2"
)

// Build stores metadata extracted from an icebath binary without executing it.
type Build struct {
	// Version string (for example v1.4.2, v1.5.0-main.4, or a pseudo-version), or empty if unspecified.
	Version string
	// Git commit hash (40 hex digits), or empty if unknown.
	Commit string
	// Commit timestamp, or zero if unknown.
	Time time.Time
	// True if built from a dirty working tree.
	Modified bool
	OS, Arch string
	// Go toolchain version used to compile the binary.
	Go string
	// Build tags, linker flags, and CGO_ENABLED setting used during compilation (Flags is empty when Trimmed is true).
	Tags, Flags, CGO string
	Trimmed          bool
	// State format epoch written by this build, or 0 if unmarked.
	Epoch int
}

// Marker embedded in the binary indicating the state format epoch; increment when making incompatible state changes.
const epochMark = "\x00icebath state epoch 1\x00"

// Prefix constructed at runtime so the full marker string appears only once in the binary.
var epochStart = sync.OnceValue(func() []byte { return []byte(strings.Join([]string{"\x00icebath state", "epoch "}, " ")) })

// Pattern for a stable release tag.
var stableTag = lazyRegexp(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// Pattern for Go pseudo-versions.
var pseudo = lazyRegexp(`^v[0-9]+\.[0-9]+\.[0-9]+-(?:[0-9A-Za-z.-]+\.)?(?:0\.)?[0-9]{14}-[0-9a-f]{12}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Version, commit, and commit time injected via -ldflags:
//
//	-X github.com/lotekrelay/icebath/v2/internal/install.built=icebath-build,v1.4.2,<40 hex>,<RFC 3339>,
//
// Used for builds without VCS metadata (such as Nix or source archives); prefixed so Read can locate it even with -trimpath.
var built string

// Prefix constructed at runtime so the full prefix appears only once in the binary.
var builtStart = sync.OnceValue(func() []byte { return []byte(strings.Join([]string{"icebath", "build,"}, "-")) })

// Maximum byte length of each field inside built (excluding trailing comma).
const builtValue = 128

// Metadata injected via -ldflags when VCS info is absent.
type given struct {
	version, commit string
	at              time.Time
}

// Build metadata for the running process.
var running = sync.OnceValue(func() Build {
	b := Build{OS: runtime.GOOS, Arch: runtime.GOARCH, Go: runtime.Version()}
	if info, ok := debug.ReadBuildInfo(); ok {
		b = fromInfo(info)
		if info.Main.Path != mainModule {
			// A program that runs an icebath server in its own process: its own version and commit are not icebath's.
			b = within(info, b)
		}
	}
	if rest, ok := bytes.CutPrefix([]byte(built), builtStart()); ok {
		if g, ok := givenOf(rest); ok {
			b.give(g)
		}
	}
	b.Epoch = markOf([]byte(epochMark)).epoch
	return b
})

// Running returns the build metadata for the current process.
func Running() Build {
	return running()
}

// Read extracts build metadata from the binary at program without executing it.
func Read(program string) (Build, error) {
	info, err := buildinfo.ReadFile(program)
	if err != nil {
		return Build{}, fmt.Errorf("%s is not a readable binary: %v.", program, err)
	}
	if info.Path != mainPackage || info.Main.Path != mainModule {
		return Build{}, fmt.Errorf("%s is not an icebath binary (found %s).", program, cmp.Or(info.Path, "another module"))
	}
	b := fromInfo(info)
	f, err := os.Open(program)
	if err != nil {
		return Build{}, err
	}
	defer f.Close()
	found, err := scanMarks(f)
	if err != nil {
		return Build{}, fmt.Errorf("Could not read %s: %w", program, err)
	}
	if found.built != nil {
		b.give(*found.built)
	}
	b.Epoch = found.epoch
	return b, nil
}

// fromInfo populates a Build from Go buildinfo metadata.
func fromInfo(info *debug.BuildInfo) Build {
	b := Build{Version: strings.TrimSuffix(info.Main.Version, "+dirty"), Go: info.GoVersion}
	if b.Version == "(devel)" {
		b.Version = ""
	}
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			b.Commit = setting.Value
		case "vcs.time":
			b.Time, _ = time.Parse(time.RFC3339, setting.Value)
		case "vcs.modified":
			b.Modified = setting.Value == "true"
		case "GOOS":
			b.OS = setting.Value
		case "GOARCH":
			b.Arch = setting.Value
		case "-tags":
			b.Tags = setting.Value
		case "-ldflags":
			b.Flags = setting.Value
		case "-trimpath":
			b.Trimmed = setting.Value == "true"
		case "CGO_ENABLED":
			b.CGO = setting.Value
		}
	}
	if strings.HasSuffix(info.Main.Version, "+dirty") {
		b.Modified = true
	}
	return b
}

// within returns b with the version of the icebath module the program info describes was built with, as its dependency on the module
// names it, and none of the program's own commit, commit time or modified state.
func within(info *debug.BuildInfo, b Build) Build {
	b.Version, b.Commit, b.Time, b.Modified = "", "", time.Time{}, false
	for _, dep := range info.Deps {
		if dep.Path != mainModule {
			continue
		}
		if dep.Replace != nil {
			dep = dep.Replace
		}
		if b.Version = strings.TrimSuffix(dep.Version, "+dirty"); b.Version == "(devel)" {
			b.Version = ""
		}
	}
	return b
}

// givenOf parses three comma-terminated fields (version, commit, timestamp) from rest, returning false if malformed.
func givenOf(rest []byte) (given, bool) {
	var values [3]string
	for i := range values {
		end := bytes.IndexByte(rest, ',')
		if end < 0 || end > builtValue {
			return given{}, false
		}
		values[i], rest = string(rest[:end]), rest[end+1:]
	}
	g := given{version: values[0], commit: values[1]}
	if g.version != "" {
		if !semver(g.version).ok || strings.TrimSpace(g.version) != g.version {
			return given{}, false
		}
		if !strings.HasPrefix(g.version, "v") {
			g.version = "v" + g.version
		}
	}
	if g.commit != "" && !commitID().MatchString(g.commit) {
		return given{}, false
	}
	if values[2] != "" {
		at, err := time.Parse(time.RFC3339, values[2])
		if err != nil {
			return given{}, false
		}
		g.at = at
	}
	return g, true
}

// Pattern matching lowercase hex commit hashes (7 to 64 digits).
var commitID = lazyRegexp(`^[0-9a-f]{7,64}$`)

// give fills in missing Version, Commit, and Time fields from injected ldflags metadata.
func (b *Build) give(g given) {
	if b.Version == "" {
		b.Version = g.version
	}
	if b.Commit == "" {
		b.Commit = g.commit
	}
	if b.Time.IsZero() {
		b.Time = g.at
	}
}

// Embedded binary markers scanned from raw executable bytes.
type marks struct {
	epoch int
	built *given
}

// markOf scans embedded markers from an in-memory byte slice.
func markOf(data []byte) marks {
	m, _ := scanMarks(bytes.NewReader(data))
	return m
}

// scanMarks reads r in 1 MiB chunks, keeping an overlap window so markers spanning chunk boundaries are detected.
func scanMarks(r io.Reader) (marks, error) {
	epoch, builtAt := epochStart(), builtStart()
	// Maximum byte span of any embedded marker from its prefix.
	longest := max(len(epoch)+8, len(builtAt)+3*(builtValue+1))
	reader := bufio.NewReaderSize(r, 1<<20)
	piece := make([]byte, 1<<20)
	var kept []byte
	var found marks
	for {
		n, err := io.ReadFull(reader, piece)
		data := append(kept, piece[:n]...)
		last := err == io.EOF || err == io.ErrUnexpectedEOF
		if err != nil && !last {
			return marks{}, err
		}
		// Keep trailing bytes that could start a marker split across the chunk boundary.
		whole := len(data)
		if !last {
			whole = max(0, len(data)-longest)
		}
		for at := 0; found.epoch == 0; {
			i := bytes.Index(data[at:], epoch)
			if i < 0 || at+i >= whole {
				break
			}
			rest := data[at+i+len(epoch):]
			if end := bytes.IndexByte(rest, 0); end > 0 && end <= 6 {
				if number, convErr := strconv.Atoi(string(rest[:end])); convErr == nil && number > 0 {
					found.epoch = number
				}
			}
			at += i + 1
		}
		for at := 0; found.built == nil; {
			i := bytes.Index(data[at:], builtAt)
			if i < 0 || at+i >= whole {
				break
			}
			if g, ok := givenOf(data[at+i+len(builtAt):]); ok {
				found.built = &g
			}
			at += i + 1
		}
		if last {
			return found, nil
		}
		kept = append([]byte(nil), data[whole:]...)
	}
}

// Release reports whether b is a clean build from a stable vX.Y.Z tag.
func (b Build) Release() bool {
	return stableTag().MatchString(b.Version) && !b.Modified
}

// Published reports whether b is a clean build from a published stable or prerelease tag.
func (b Build) Published() bool {
	return b.Version != "" && !pseudo().MatchString(b.Version) && !b.Modified && semver(b.Version).ok
}

// Short returns the 7-character abbreviated commit hash, or empty if unknown.
func (b Build) Short() string {
	return b.Commit[:min(len(b.Commit), 7)]
}

// Shown formats the version for display (for example 1.4.2, 1.4.3-dev.abcdef1, or dev.abcdef1, with +changes if dirty).
func (b Build) Shown() string {
	shown := strings.TrimPrefix(b.Version, "v")
	switch {
	case b.Version == "":
		shown = strings.TrimSuffix("dev."+b.Short(), ".")
	case pseudo().MatchString(b.Version):
		v := semver(b.Version)
		shown = fmt.Sprintf("%d.%d.%d-dev", v.major, v.minor, v.patch)
		if short := b.Short(); short != "" {
			shown += "." + short
		}
	}
	if b.Modified {
		shown += "+changes"
	}
	return shown
}

// Line returns a single-line summary of the build version, commit, platform, and Go toolchain.
func (b Build) Line() string {
	parts := []string{"icebath " + b.Shown()}
	if b.Commit != "" && b.Published() {
		parts = append(parts, b.Short())
	}
	return strings.Join(append(parts, b.OS+"/"+b.Arch, b.Go), " · ")
}

// version stores parsed semantic version components.
type version struct {
	ok                  bool
	major, minor, patch uint64
	pre                 []string
}

// semver parses a semantic version string with an optional leading v and ignores +metadata.
func semver(text string) version {
	text = strings.TrimPrefix(strings.TrimSpace(text), "v")
	text, _, _ = strings.Cut(text, "+")
	core, pre, hasPre := strings.Cut(text, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return version{}
	}
	var numbers [3]uint64
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil || len(part) > 1 && part[0] == '0' {
			return version{}
		}
		numbers[i] = n
	}
	v := version{major: numbers[0], minor: numbers[1], patch: numbers[2]}
	if hasPre {
		v.pre = strings.Split(pre, ".")
		for _, id := range v.pre {
			if id == "" {
				return version{}
			}
		}
	}
	v.ok = true
	return v
}

// Compare orders two semantic versions (-1 if a < b, 1 if a > b, 0 if equal). Invalid versions sort before valid ones.
func Compare(a, b string) int {
	x, y := semver(a), semver(b)
	switch {
	case !x.ok && !y.ok:
		return strings.Compare(a, b)
	case !x.ok:
		return -1
	case !y.ok:
		return 1
	}
	if c := cmp.Or(cmp.Compare(x.major, y.major), cmp.Compare(x.minor, y.minor), cmp.Compare(x.patch, y.patch)); c != 0 {
		return c
	}
	// Prerelease versions sort before the corresponding release version.
	switch {
	case len(x.pre) == 0 && len(y.pre) == 0:
		return 0
	case len(x.pre) == 0:
		return 1
	case len(y.pre) == 0:
		return -1
	}
	for i := 0; i < len(x.pre) && i < len(y.pre); i++ {
		if c := comparePre(x.pre[i], y.pre[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(x.pre), len(y.pre))
}

// comparePre compares two prerelease identifiers; numeric identifiers sort numerically before lexical ones.
func comparePre(a, b string) int {
	n, errA := strconv.ParseUint(a, 10, 64)
	m, errB := strconv.ParseUint(b, 10, 64)
	switch {
	case errA == nil && errB == nil:
		return cmp.Compare(n, m)
	case errA == nil:
		return -1
	case errB == nil:
		return 1
	}
	return strings.Compare(a, b)
}

// Stable reports whether tag is a stable vX.Y.Z release tag.
func Stable(tag string) bool {
	return stableTag().MatchString(tag)
}

// Valid reports whether version is a valid semantic version.
func Valid(version string) bool {
	return semver(version).ok
}
