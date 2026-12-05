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

// Package of the program of icebath and the module it is built from, which the build info of a program file names
const (
	mainPackage = "github.com/nickheyer/icebath/v2/cmd/icebath"
	mainModule  = "github.com/nickheyer/icebath/v2"
)

// What a program of icebath was built from, read from the build info of the program file without running it
type Build struct {
	// As the build names it: v1.4.2, a prerelease such as v1.5.0-main.4, a pseudo version such as v1.4.3-0.20261201120000-abcdef123456,
	// empty for a build that names none
	Version string
	// Commit it was built from, 40 hex digits, empty when the build names none
	Commit string
	// Time of that commit, zero when unknown
	Time time.Time
	// Built from a tree with changes not committed
	Modified bool
	OS, Arch string
	// Go toolchain it was built with
	Go string
	// Tags, Flags and CGO are the build tags, linker flags and CGO_ENABLED given to go build, which a checkout rebuild passes again. A
	// build with -trimpath does not record linker flags, so Flags is empty for that build and Trimmed is true
	Tags, Flags, CGO string
	Trimmed          bool
	// State its stores write, 0 for a program that carries no mark of it
	Epoch int
}

// Mark of the state the stores of this build write, found in a program file without running it: raise the number when a build writes
// state an older build can't read, so an update never moves back across it unasked
const epochMark = "\x00icebath state epoch 1\x00"

// Start of the mark as Read looks for it, put together while the program runs, so the program holds it whole only inside the mark
var epochStart = sync.OnceValue(func() []byte { return []byte(strings.Join([]string{"\x00icebath state", "epoch "}, " ")) })

// Version of a stable release tag
var stableTag = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// Pseudo version go stamps a build of a commit no tag names with: vX.Y.Z-0.yyyymmddhhmmss-abcdef123456 and its other two forms
var pseudo = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+-(?:[0-9A-Za-z.-]+\.)?(?:0\.)?[0-9]{14}-[0-9a-f]{12}$`)

// Version, commit and commit time a build with no stamp of version control is given, in one value set with -X of its -ldflags, such as a
// build in the image's build stage, by Nix or from a source archive:
//
//	-X github.com/nickheyer/icebath/v2/internal/install.built=icebath-build,v1.4.2,<40 hex>,<RFC 3339>,
//
// the three in that order, any of them empty, each followed by its comma. A build with -trimpath does not record linker flags in its
// build info, so the value starts with a marker word: Read finds it in a program file by that word
var built string

// Start of that value as Read looks for it, put together while the program runs, so the program holds it whole only inside the value
var builtStart = sync.OnceValue(func() []byte { return []byte(strings.Join([]string{"icebath", "build,"}, "-")) })

// The most bytes one of its three takes, the comma left out: the longest is a version with a long prerelease
const builtValue = 128

// What a build with no stamp of version control was given
type given struct {
	version, commit string
	at              time.Time
}

// Build of this process
var running = sync.OnceValue(func() Build {
	b := Build{OS: runtime.GOOS, Arch: runtime.GOARCH, Go: runtime.Version()}
	if info, ok := debug.ReadBuildInfo(); ok {
		b = fromInfo(info)
	}
	if rest, ok := bytes.CutPrefix([]byte(built), builtStart()); ok {
		if g, ok := givenOf(rest); ok {
			b.give(g)
		}
	}
	b.Epoch = markOf([]byte(epochMark)).epoch
	return b
})

// Build of this process
func Running() Build {
	return running()
}

// Build of a program file, read without running it. An error a user reads for a file that is no program of icebath
func Read(program string) (Build, error) {
	info, err := buildinfo.ReadFile(program)
	if err != nil {
		return Build{}, fmt.Errorf("The file %s is not a readable program: %v.", program, err)
	}
	if info.Path != mainPackage || info.Main.Path != mainModule {
		return Build{}, fmt.Errorf("The file %s is not an icebath program. It is %s.", program, cmp.Or(info.Path, "from another module"))
	}
	b := fromInfo(info)
	f, err := os.Open(program)
	if err != nil {
		return Build{}, err
	}
	defer f.Close()
	found, err := scanMarks(f)
	if err != nil {
		return Build{}, fmt.Errorf("The file %s could not be read: %w", program, err)
	}
	if found.built != nil {
		b.give(*found.built)
	}
	b.Epoch = found.epoch
	return b, nil
}

// Build as the build info says it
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

// What the bytes after the start of the value a build was given hold: the version, the commit and the commit time, each ended by its
// comma. Not ok for bytes that are no such value, such as the start met in other text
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
	if g.commit != "" && !commitID.MatchString(g.commit) {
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

// Commit as a build is given one: hex digits in lower case, the 40 of SHA-1, the 64 of SHA-256, or the first seven or more of either
var commitID = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// Fills in the version, commit and commit time a build with no stamp of version control was given, where its build info names none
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

// What the bytes of a program hold beside its build info: the state its stores write, 0 when they hold no mark of it, and what a build
// with no stamp of version control was given, nil when they hold no such value
type marks struct {
	epoch int
	built *given
}

// Marks the bytes hold
func markOf(data []byte) marks {
	m, _ := scanMarks(bytes.NewReader(data))
	return m
}

// Marks found in the bytes, the first of each kind that reads as one. Read a piece at a time with the end of the last piece kept, so a
// mark split between two pieces is found
func scanMarks(r io.Reader) (marks, error) {
	epoch, builtAt := epochStart(), builtStart()
	// The most bytes a mark takes from its start on: the three a build was given and their commas, which is more than an epoch's digits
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
		// A mark that starts where the piece may have cut it is read with the next piece, which begins with those bytes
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

// A clean build of a stable release tag vX.Y.Z
func (b Build) Release() bool {
	return stableTag.MatchString(b.Version) && !b.Modified
}

// A clean build of a tag a release was published under, a stable or a prerelease one, never a pseudo version
func (b Build) Published() bool {
	return b.Version != "" && !pseudo.MatchString(b.Version) && !b.Modified && semver(b.Version).ok
}

// Commit cut to the seven digits a user reads, empty when the build names none
func (b Build) Short() string {
	return b.Commit[:min(len(b.Commit), 7)]
}

// Version as a user reads it: 1.4.2, 1.5.0-main.4, 1.4.3-dev.abcdef1 for a build of a commit no tag names, dev.abcdef1 for one that
// names no version, with +changes for a build of a tree with changes not committed
func (b Build) Shown() string {
	shown := strings.TrimPrefix(b.Version, "v")
	switch {
	case b.Version == "":
		shown = strings.TrimSuffix("dev."+b.Short(), ".")
	case pseudo.MatchString(b.Version):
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

// One line naming the build whole: version, commit, OS and architecture, toolchain
func (b Build) Line() string {
	parts := []string{"icebath " + b.Shown()}
	if b.Commit != "" && b.Published() {
		parts = append(parts, b.Short())
	}
	return strings.Join(append(parts, b.OS+"/"+b.Arch, b.Go), " · ")
}

// A version taken apart by the rules of semantic versioning
type version struct {
	ok                  bool
	major, minor, patch uint64
	pre                 []string
}

// Version of the text, a leading v optional and build metadata after + dropped. Not ok for text that is no version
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

// Order of two versions by the precedence of semantic versioning, a leading v optional: negative when a comes first, positive when b
// does, zero for the same precedence. Text that is no version comes before every version, and two such by their text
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
	// A version with a prerelease comes before the same version without one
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

// Order of two identifiers of a prerelease: numbers by value and before words, words by their bytes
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

// Whether the text is a stable release tag vX.Y.Z
func Stable(tag string) bool {
	return stableTag.MatchString(tag)
}

// Whether the text is a version by the rules of semantic versioning, a leading v optional
func Valid(version string) bool {
	return semver(version).ok
}
