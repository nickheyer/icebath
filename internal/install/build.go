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
	mainPackage = "github.com/nickheyer/icebath/cmd/icebath"
	mainModule  = "github.com/nickheyer/icebath"
)

// Which part of icebath a program carries, as its build tags choose
type Tier string

const (
	// Every part: what releases ship
	Full Tier = "full"
	// The core and the plugins, no extras
	NoExtras Tier = "noextras"
	// The core alone
	Core Tier = "core"
)

// Build tag of each tier but the full one
var tierTags = map[Tier]string{NoExtras: "icebath_noextras", Core: "icebath_core"}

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
	Tier     Tier
	OS, Arch string
	// Go toolchain it was built with
	Go string
	// Build tags, linker flags and CGO_ENABLED as given to go build, which a rebuild of a checkout gives again
	Tags, Flags, CGO string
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

// Version, commit and commit time a build with no stamp of version control is given with -X of its -ldflags, such as a build in the image's
// build stage, by Nix or from a source archive: -X github.com/nickheyer/icebath/internal/install.tagged=v1.4.2, .revision=<40 hex>,
// .dated=<RFC 3339>. The build info records the flags, so a program file names them too
var tagged, revision, dated string

// Names of those variables as -X gives them
const (
	flagVersion   = mainModule + "/internal/install.tagged"
	flagCommit    = mainModule + "/internal/install.revision"
	flagCommitted = mainModule + "/internal/install.dated"
)

// Build of this process
var running = sync.OnceValue(func() Build {
	b := Build{OS: runtime.GOOS, Arch: runtime.GOARCH, Go: runtime.Version(), Tier: Full}
	if info, ok := debug.ReadBuildInfo(); ok {
		b = fromInfo(info)
	}
	given(&b, map[string]string{flagVersion: tagged, flagCommit: revision, flagCommitted: dated})
	b.Epoch = epochOf([]byte(epochMark))
	return b
})

// Build of this process
func Running() Build {
	return running()
}

// Build of a program file, read without running it; an error a person reads for a file that is no program of icebath
func Read(program string) (Build, error) {
	info, err := buildinfo.ReadFile(program)
	if err != nil {
		return Build{}, fmt.Errorf("The file %s is no program icebath can read: %v.", program, err)
	}
	if info.Path != mainPackage || info.Main.Path != mainModule {
		return Build{}, fmt.Errorf("The file %s is no program of icebath but %s.", program, cmp.Or(info.Path, "a program of another module"))
	}
	b := fromInfo(info)
	f, err := os.Open(program)
	if err != nil {
		return Build{}, err
	}
	defer f.Close()
	if b.Epoch, err = scanEpoch(f); err != nil {
		return Build{}, fmt.Errorf("The file %s could not be read: %w", program, err)
	}
	return b, nil
}

// Build as the build info says it
func fromInfo(info *debug.BuildInfo) Build {
	b := Build{Version: strings.TrimSuffix(info.Main.Version, "+dirty"), Go: info.GoVersion, Tier: Full}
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
		case "CGO_ENABLED":
			b.CGO = setting.Value
		}
	}
	if strings.HasSuffix(info.Main.Version, "+dirty") {
		b.Modified = true
	}
	given(&b, stamped(b.Flags))
	for _, tag := range strings.FieldsFunc(b.Tags, func(r rune) bool { return r == ',' || r == ' ' }) {
		for tier, named := range tierTags {
			if tag == named && (b.Tier == Full || tier == Core) {
				b.Tier = tier
			}
		}
	}
	return b
}

// Values -X gives variables in the linker flags as the build info records them, by the variable's name: -X name=value and -X=name=value
func stamped(flags string) map[string]string {
	out := map[string]string{}
	words := strings.Fields(flags)
	for i := 0; i < len(words); i++ {
		word := words[i]
		switch {
		case word == "-X" || word == "--X":
			if i+1 < len(words) {
				i++
				word = words[i]
			}
		case strings.HasPrefix(word, "-X="), strings.HasPrefix(word, "--X="):
			_, word, _ = strings.Cut(word, "=")
		default:
			continue
		}
		if name, value, ok := strings.Cut(word, "="); ok {
			out[name] = value
		}
	}
	return out
}

// Fills in the version, commit and commit time a build with no stamp of version control was given with -X, where its build info names none
func given(b *Build, values map[string]string) {
	if b.Version == "" {
		if v := strings.TrimSpace(values[flagVersion]); v != "" {
			if !strings.HasPrefix(v, "v") {
				v = "v" + v
			}
			b.Version = v
		}
	}
	if b.Commit == "" {
		b.Commit = strings.TrimSpace(values[flagCommit])
	}
	if b.Time.IsZero() {
		b.Time, _ = time.Parse(time.RFC3339, strings.TrimSpace(values[flagCommitted]))
	}
}

// State a mark names, 0 for bytes that hold none
func epochOf(data []byte) int {
	n, _ := scanEpoch(bytes.NewReader(data))
	return n
}

// State the mark found in the bytes names, 0 when they hold none; read a piece at a time with the end of the last piece kept, so a mark
// split between two pieces is found
func scanEpoch(r io.Reader) (int, error) {
	start := epochStart()
	reader := bufio.NewReaderSize(r, 1<<20)
	piece := make([]byte, 1<<20)
	var kept []byte
	for {
		n, err := io.ReadFull(reader, piece)
		data := append(kept, piece[:n]...)
		for at := 0; ; {
			i := bytes.Index(data[at:], start)
			if i < 0 {
				break
			}
			rest := data[at+i+len(start):]
			end := bytes.IndexByte(rest, 0)
			if end > 0 && end <= 6 {
				if epoch, convErr := strconv.Atoi(string(rest[:end])); convErr == nil && epoch > 0 {
					return epoch, nil
				}
			}
			at += i + 1
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		// What may hold the start of a mark cut by the end of the piece
		keep := min(len(data), len(start)+8)
		kept = append([]byte(nil), data[len(data)-keep:]...)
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

// Commit cut to the seven digits a person reads, empty when the build names none
func (b Build) Short() string {
	return b.Commit[:min(len(b.Commit), 7)]
}

// Version as a person reads it: 1.4.2, 1.5.0-main.4, 1.4.3-dev.abcdef1 for a build of a commit no tag names, dev.abcdef1 for one that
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

// One line naming the build whole: version, commit, tier, OS and architecture, toolchain
func (b Build) Line() string {
	parts := []string{"icebath " + b.Shown()}
	if b.Commit != "" && b.Published() {
		parts = append(parts, b.Short())
	}
	if b.Tier != Full && b.Tier != "" {
		parts = append(parts, string(b.Tier)+" build")
	}
	return strings.Join(append(parts, b.OS+"/"+b.Arch, b.Go), " · ")
}

// A version taken apart by the rules of semantic versioning
type version struct {
	ok                  bool
	major, minor, patch uint64
	pre                 []string
}

// Version of the text, a leading v optional and build metadata after + dropped; not ok for text that is no version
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
