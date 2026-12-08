package packages

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/openpgp"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/termux"
)

// Package of Termux's repository a package installs from on Android, with the whole closure of libraries its program needs, unpacked into
// the package's own entry by ar and tar, never by dpkg or its scripts
type Termux struct {
	// Name of the package in Termux's repository, such as nodejs
	Package string
	// Program of it under Termux's prefix, such as bin/node
	Main string
}

// Whether the target installs it from Termux's repository
func (p *Package) termux(target string) bool {
	return p.Termux != nil && OnAndroid(target)
}

// Program of an entry of a Termux package
func (t *Termux) main(entry string) string {
	return filepath.Join(entry, filepath.FromSlash(termux.Root), filepath.FromSlash(t.Main))
}

// Termux's folder on this phone, the one its archives are built for when this process does not run in a Termux shell
func termuxPrefix() string {
	return cmp.Or(proc.TermuxPrefix(), termux.Prefix)
}

// Folder the indexes of Termux's repository are kept in, by architecture and by the hash the release gives each
func (h *Packages) termuxCache() string {
	return filepath.Join(h.dir(), "cache", "termux")
}

// Mirrors of Termux's repository in the order they are asked: the one the phone's pkg uses, termux-tools' default, the origin, then the
// mirror or the mirrors of the group the user chose with termux-change-repo, otherwise of every group, the heaviest first. As pkg reads
// them, dpkg's kept copies of a mirror file left out
func termuxMirrors() []string {
	prefix := termuxPrefix()
	var out []string
	add := func(mirror string) {
		mirror = strings.TrimRight(strings.TrimSpace(mirror), "/")
		if (strings.HasPrefix(mirror, "https://") || strings.HasPrefix(mirror, "http://")) && !slices.Contains(out, mirror) {
			out = append(out, mirror)
		}
	}
	// pkg reads main.sources when it is there, otherwise the first deb line of sources.list
	for _, file := range []string{"etc/apt/sources.list.d/main.sources", "etc/apt/sources.list"} {
		data, err := os.ReadFile(filepath.Join(prefix, filepath.FromSlash(file)))
		if err != nil {
			continue
		}
		if sources := termux.ReadSources(bytes.NewReader(data)); len(sources) > 0 {
			add(sources[0])
			break
		}
	}
	add(termux.Default)
	add(termux.Upstream)
	group := filepath.Join(prefix, "etc", "termux", "chosen_mirrors")
	if !fsx.IsDir(group) && !fsx.IsFile(group) {
		group = filepath.Join(prefix, "etc", "termux", "mirrors")
	}
	if resolved, err := filepath.EvalSymlinks(group); err == nil {
		group = resolved
	}
	type weighed struct {
		mirror string
		weight int
	}
	var found []weighed
	_ = filepath.WalkDir(group, func(file string, d fs.DirEntry, err error) error {
		name := filepath.Base(file)
		if err != nil || d.IsDir() || strings.HasSuffix(name, ".dpkg-old") || strings.HasSuffix(name, ".dpkg-new") || strings.HasSuffix(name, "~") {
			return nil
		}
		f, err := os.Open(file)
		if err != nil {
			return nil
		}
		defer f.Close()
		if mirror, weight := termux.ReadMirror(f); mirror != "" {
			found = append(found, weighed{mirror, weight})
		}
		return nil
	})
	slices.SortStableFunc(found, func(a, b weighed) int { return cmp.Compare(b.weight, a.weight) })
	for _, w := range found {
		add(w.mirror)
	}
	return out
}

// Keys Termux's apt trusts on this phone: its keyring trusted.gpg and every keyring of trusted.gpg.d, binary as termux-keyring installs
// them or armored
func termuxKeys() (openpgp.EntityList, error) {
	apt := filepath.Join(termuxPrefix(), "etc", "apt")
	binary, _ := filepath.Glob(filepath.Join(apt, "trusted.gpg.d", "*.gpg"))
	armored, _ := filepath.Glob(filepath.Join(apt, "trusted.gpg.d", "*.asc"))
	files := append(append([]string{filepath.Join(apt, "trusted.gpg")}, binary...), armored...)
	var rings [][]byte
	for _, file := range files {
		if data, err := os.ReadFile(file); err == nil {
			rings = append(rings, data)
		}
	}
	keys, err := termux.Keys(rings...)
	if err != nil {
		return nil, fmt.Errorf("%s Install them in Termux with %s, then try again.", err, termux.Install("termux-keyring"))
	}
	return keys, nil
}

// Body of an address of Termux's repository, asked through the proxy and authorities of the environment under the context
func termuxGet(ctx context.Context, env httpx.Env, rawURL string) ([]byte, error) {
	return retry(ctx, func() ([]byte, error) {
		resp, err := open(ctx, env, rawURL, map[string]string{"User-Agent": "icebath-pm"}, indexTimeout)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		return io.ReadAll(resp.Body)
	}, retrying{})
}

// Termux's repository for one architecture as this phone's apt reads it: the release a mirror served under a signature the phone's keys
// check, the mirrors in the order they are asked, the one that served the release first, and the folder its indexes are kept in
type repository struct {
	arch    string
	mirrors []string
	release *termux.Release
	get     func(rawURL string) ([]byte, error)
	home    string
	cache   string
}

// Termux's architecture of each target Android runs Termux on
var bionicArches = map[string]string{"linux-arm64-bionic": "aarch64", "linux-arm-bionic": "arm", "linux-x64-bionic": "x86_64",
	"linux-x86-bionic": "i686"}

// File of the kept folder of an architecture holding the signed release its indexes were last read from
const termuxReleaseFile = "InRelease"

// The repository for the target, read from the first mirror that serves a release the phone's keys check, that serves its architecture
// and that apt would take now: not expired, not dated ahead of the clock, and not older than the release read before, which a mirror behind
// the others or one serving an old release again can't move the phone back to. The release taken is kept for the next read
func (h *Packages) repository(target string, get func(rawURL string) ([]byte, error)) (*repository, error) {
	arch, ok := bionicArches[target]
	if !ok {
		return nil, &termux.Refusal{Reason: fmt.Sprintf("Termux builds nothing for %s.", target)}
	}
	keys, err := termuxKeys()
	if err != nil {
		return nil, err
	}
	r := &repository{arch: arch, mirrors: termuxMirrors(), get: get, home: h.dir(), cache: filepath.Join(h.termuxCache(), arch)}
	kept := filepath.Join(r.cache, termuxReleaseFile)
	held, _ := os.ReadFile(kept)
	var before *termux.Release
	if len(held) > 0 {
		before, _ = termux.Signed(held, keys)
	}
	var failures []string
	for i, mirror := range r.mirrors {
		body, err := get(termux.InRelease(mirror))
		var release *termux.Release
		if err == nil {
			release, err = termux.Signed(body, keys)
		}
		if err == nil {
			err = release.Current(time.Now())
		}
		switch {
		case err != nil:
		case !slices.Contains(release.Arches, arch):
			err = fmt.Errorf("Its release has no packages for %s.", arch)
		case before != nil && release.Date.Before(before.Date):
			err = fmt.Errorf("Its release from %s is older than the %s release this phone read before.", release.Date.UTC().Format(time.RFC1123),
				before.Date.UTC().Format(time.RFC1123))
		}
		if err == nil {
			if !bytes.Equal(body, held) {
				if err := makeHomeDir(r.home, r.cache); err != nil {
					return nil, err
				}
				if err := fsx.Write(kept, body, 0o644); err != nil {
					return nil, err
				}
			}
			r.release = release
			r.mirrors = append([]string{mirror}, slices.Delete(slices.Clone(r.mirrors), i, i+1)...)
			return r, nil
		}
		failures = append(failures, mirror+": "+strs.Full(err.Error()))
	}
	return nil, fmt.Errorf("No mirror of Termux's repository served a release this phone's keys check. %s Check the connection, or choose "+
		"another mirror in Termux with termux-change-repo, then try again.", strings.Join(failures, " "))
}

// Indexes of the repository read in this process, one for each file of the release by its path, with the SHA-256 of the file it was read
// from: the file of a newer release replaces the older one's
var termuxRead = struct {
	sync.Mutex
	files map[string]termuxReading
}{files: map[string]termuxReading{}}

// One index of the repository as read, and the SHA-256 of its file
type termuxReading struct {
	sha  string
	read any
}

// An index file of the release read once in this process for the SHA-256 of its file
func readIndex[T any](name, sha string, read func() (T, error)) (T, error) {
	termuxRead.Lock()
	defer termuxRead.Unlock()
	if got, ok := termuxRead.files[name]; ok && got.sha == sha {
		return got.read.(T), nil
	}
	value, err := read()
	if err != nil {
		return value, err
	}
	termuxRead.files[name] = termuxReading{sha: sha, read: value}
	return value, nil
}

// Hex SHA-256 of bytes
func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// An index file of the release by its path under dists/<suite>, compressed as served: kept by the hash the release gives it, otherwise
// fetched from the mirrors in order and checked by that hash, the copies of earlier releases removed
func (r *repository) file(name string) ([]byte, string, error) {
	want, ok := r.release.Files[name]
	if !ok {
		return nil, "", fmt.Errorf("Termux's release does not list %s.", name)
	}
	base := filepath.Base(filepath.FromSlash(name))
	kept := filepath.Join(r.cache, base+"."+want.SHA256)
	if data, err := os.ReadFile(kept); err == nil && digestOf(data) == want.SHA256 {
		return data, want.SHA256, nil
	}
	var failures []string
	for _, mirror := range r.mirrors {
		body, err := r.get(termux.Dist(mirror, name))
		if err == nil && digestOf(body) != want.SHA256 {
			err = errors.New("It served other bytes than its release names.")
		}
		if err != nil {
			failures = append(failures, mirror+": "+strs.Full(err.Error()))
			continue
		}
		if older, _ := filepath.Glob(filepath.Join(r.cache, base+".*")); len(older) > 0 {
			for _, file := range older {
				_ = os.Remove(file)
			}
		}
		if err := makeHomeDir(r.home, r.cache); err != nil {
			return nil, "", err
		}
		if err := fsx.Write(kept, body, 0o644); err != nil {
			return nil, "", err
		}
		return body, want.SHA256, nil
	}
	return nil, "", fmt.Errorf("No mirror of Termux's repository served its %s. %s Check the connection, or choose another mirror in Termux "+
		"with termux-change-repo, then try again.", name, strings.Join(failures, " "))
}

// The repository's index of packages of the architecture
func (r *repository) index() (*termux.Index, error) {
	name := termux.PackagesFile(r.arch)
	data, sha, err := r.file(name)
	if err != nil {
		return nil, err
	}
	return readIndex(name, sha, func() (*termux.Index, error) {
		z, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("Termux's index of packages does not unpack: %w", err)
		}
		defer z.Close()
		return termux.ReadIndex(z, r.arch)
	})
}

// The libraries of the repository's contents index of the architecture, by the packages shipping each
func (r *repository) contents() (termux.Contents, error) {
	name := termux.ContentsFile(r.arch)
	data, sha, err := r.file(name)
	if err != nil {
		return nil, err
	}
	return readIndex(name, sha, func() (termux.Contents, error) {
		z, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("Termux's index of contents does not unpack: %w", err)
		}
		defer z.Close()
		contents, err := termux.ReadContents(z)
		if err != nil {
			return nil, fmt.Errorf("Termux's contents index is unreadable: %w", err)
		}
		return contents, nil
	})
}

// The package of the repository a Termux package installs from
func (r *repository) program(p *Package) (termux.Package, error) {
	index, err := r.index()
	if err != nil {
		return termux.Package{}, err
	}
	found := index.Meeting(termux.Relation{Name: p.Termux.Package})
	if len(found) == 0 {
		return termux.Package{}, &termux.Refusal{Reason: fmt.Sprintf("Termux's repository has no package %s for %s.", p.Termux.Package, r.arch)}
	}
	return found[0], nil
}

// Bits of a process of Termux's architecture
func termuxBits(arch string) int {
	if arch == "aarch64" || arch == "x86_64" {
		return 64
	}
	return 32
}

// Libraries Android lets an app of the architecture load: AOSP's list of the NDK's libraries, which every Android carries, with those the
// phone's own lists name for its system, its vendor and its maker
func termuxSystem(arch string) map[string]bool {
	out := map[string]bool{}
	for _, name := range termux.Public {
		out[name] = true
	}
	lists := []string{"/system/etc/public.libraries.txt", "/vendor/etc/public.libraries.txt"}
	makers, _ := filepath.Glob("/system/etc/public.libraries-*.txt")
	for _, list := range append(lists, makers...) {
		f, err := os.Open(list)
		if err != nil {
			continue
		}
		for _, name := range termux.ReadPublic(f, termuxBits(arch)) {
			out[name] = true
		}
		f.Close()
	}
	return out
}

// What this phone's Termux holds toward a closure: the packages dpkg and pacman record as installed, the files of its lib folder with the
// package owning each, and the libraries Android gives apps
func termuxDevice(arch string) termux.Device {
	prefix := termuxPrefix()
	device := termux.Device{Installed: map[string]string{}, Libraries: map[string]string{}, System: termuxSystem(arch)}
	owners := map[string]string{}
	dpkg := filepath.Join(prefix, "var", "lib", "dpkg")
	if f, err := os.Open(filepath.Join(dpkg, "status")); err == nil {
		installed, err := termux.ReadStatus(f)
		f.Close()
		if err == nil {
			for name, version := range installed {
				device.Installed[name] = version
				for _, list := range []string{name + ".list", name + ":" + arch + ".list"} {
					if data, err := os.ReadFile(filepath.Join(dpkg, "info", list)); err == nil {
						for _, library := range termux.LibraryFiles(termux.ReadList(bytes.NewReader(data))) {
							owners[library] = name
						}
					}
				}
			}
		}
	}
	descs, _ := filepath.Glob(filepath.Join(prefix, "var", "lib", "pacman", "local", "*", "desc"))
	for _, desc := range descs {
		f, err := os.Open(desc)
		if err != nil {
			continue
		}
		name, version := termux.ReadPacmanDesc(f)
		f.Close()
		if name == "" {
			continue
		}
		device.Installed[name] = version
		if data, err := os.ReadFile(filepath.Join(filepath.Dir(desc), "files")); err == nil {
			for _, library := range termux.LibraryFiles(termux.ReadPacmanFiles(bytes.NewReader(data))) {
				owners[library] = name
			}
		}
	}
	lib := filepath.Join(prefix, "lib")
	items, _ := os.ReadDir(lib)
	for _, item := range items {
		if fsx.IsFile(filepath.Join(lib, item.Name())) {
			device.Libraries[item.Name()] = owners[item.Name()]
		}
	}
	return device
}

// What a closure reads of an unpacked tree of Termux's prefix: the names directly in its lib folder, and each ELF file by its path under it
func termuxFiles(usr string) (termux.Files, error) {
	files := termux.Files{Objects: map[string]termux.Object{}}
	if !fsx.IsDir(usr) {
		return files, nil
	}
	err := filepath.WalkDir(usr, func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(usr, file)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if name, ok := strings.CutPrefix(rel, "lib/"); ok && !strings.Contains(name, "/") {
			files.Libraries = append(files.Libraries, name)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		object, ok, err := readObject(file)
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		if ok {
			files.Objects[rel] = object
		}
		return nil
	})
	return files, err
}

// What an ELF file at a path asks of Android's linker, false for a file that is no ELF file
func readObject(file string) (termux.Object, bool, error) {
	f, err := os.Open(file)
	if err != nil {
		return termux.Object{}, false, err
	}
	defer f.Close()
	return termux.ReadObject(f)
}

// A closure planned for a Termux package: what pkg/termux worked out, the version of the program's package, and the archives of every
// package taken, named on the repository's origin with the SHA-256 of its index
type closure struct {
	plan     *termux.Plan
	version  string
	archives Archives
}

// Plans the closure of a Termux package's program on this phone from Termux's repository, under the context and through the environment
// of the install. Every archive read is fetched into the store's cache of downloads, where the install takes it from
func (h *Packages) plan(ctx context.Context, env httpx.Env, p *Package, target string, s *store, scratch string, r Reporter) (*closure, error) {
	r = reporter(r)
	r.Status("Reading Termux's repository...")
	defer r.Status("")
	repo, err := h.repository(target, func(rawURL string) ([]byte, error) { return termuxGet(ctx, env, rawURL) })
	if err != nil {
		return nil, err
	}
	index, err := repo.index()
	if err != nil {
		return nil, err
	}
	contents, err := repo.contents()
	if err != nil {
		return nil, err
	}
	open := func(q termux.Package) (termux.Files, error) {
		if err := paused(ctx); err != nil {
			return termux.Files{}, err
		}
		r.Status("Reading what " + q.Name + " " + q.Version + " of Termux needs...")
		fetched, err := s.fetch(ctx, env, Archives{{URL: termux.Pool(termux.Upstream, q.Filename), SHA256: q.SHA256}}, scratch, nil)
		if err != nil {
			return termux.Files{}, err
		}
		dir := filepath.Join(scratch, "closure")
		defer removeQuiet(dir)
		if err := Extract(fetched[0], dir); err != nil {
			return termux.Files{}, err
		}
		return termuxFiles(filepath.Join(dir, filepath.FromSlash(termux.Root)))
	}
	plan, err := termux.Close(index, contents, termuxDevice(repo.arch), p.Termux.Package, open)
	if err != nil {
		if refusal, ok := errors.AsType[*termux.Refusal](err); ok {
			return nil, Failure(p.Name, refusal.Reason, cmp.Or(installInstead(refusal.Install), "none"))
		}
		return nil, err
	}
	c := &closure{plan: plan, version: plan.Take[0].Version}
	for _, q := range plan.Take {
		c.archives = append(c.archives, Artifact{URL: termux.Pool(termux.Upstream, q.Filename), SHA256: q.SHA256, Size: q.Size})
	}
	return c, nil
}

// The remedy of installing Termux's own build by the line a user types, empty when there is none
func installInstead(line string) string {
	if line == "" {
		return ""
	}
	return "Install Termux's own build in Termux with " + line + "."
}

// Whether the pin in force names the archives a package installs on the target: it always does but for a Termux package on a phone that an
// update or a pin moved to a version alone, whose closure its next install plans, so no entry stands at that pin until then
func (l *lockfile) planned(p *Package, target string) bool {
	return !p.termux(target) || len(l.artifacts(p.Name, target)) > 0
}

// Pins this computer to a closure planned other than the pin in force, the user told how the program moves
func (h *Packages) repin(p *Package, l *lockfile, pinned string, had bool, c *closure, target string, r Reporter) error {
	l.set(p.Name, c.version, map[string]Archives{target: c.archives})
	if err := l.save(); err != nil {
		return err
	}
	switch {
	case !had:
		r.Line(fmt.Sprintf("%s comes from Termux's repository at %s, with %s.", p.Name, c.version, strs.Count(len(c.archives), "archive")), ToneStep)
	case pinned != c.version:
		r.Line(fmt.Sprintf("%s moves with Termux's repository from %s to %s.", p.Name, pinned, c.version), ToneStep)
	default:
		r.Line(fmt.Sprintf("%s takes the libraries Termux's repository serves now.", p.Name), ToneStep)
	}
	if wanted := c.plan.Wanted; len(wanted) > 0 {
		r.Line(fmt.Sprintf("%s also needs %s from Termux, which this phone is missing. Install them in Termux with %s.", p.Name, strs.And(wanted),
			termux.Install(wanted...)), ToneWarn)
	}
	return nil
}

// File of an entry of a Termux closure that records how it was made
const termuxRecordFile = ".termux.json"

// What an entry of a Termux closure records of how it was made
type termuxRecord struct {
	Arch string `json:"arch"`
	// Packages taken, the program's first, each as its name and version
	Taken []string `json:"taken"`
	// Libraries linked from the phone's Termux, by the package of it owning each, empty for a file no package owns
	Linked map[string]string `json:"linked,omitempty"`
	// Libraries of Android the closure loads
	System []string `json:"system,omitempty"`
	// Packages the Depends name that the phone's Termux lacked when the closure was planned
	Wanted []string `json:"wanted,omitempty"`
	// ELF files built with no library path that need libraries besides Android's, each after its package
	Stranded []string `json:"stranded,omitempty"`
	// ELF files built for another processor, which nothing loads, each after its package
	Foreign []string `json:"foreign,omitempty"`
}

// Readies the staged tree of a Termux package once every archive of its closure is in: each ELF file's library path rewritten to lead from
// its own folder to the entry's lib folder, every library the plan takes from the phone's Termux linked into that folder, and the record
// written. Refused when the program itself was built with no library path
func stageTermux(b *Build, p *Package) error {
	c := b.closure
	if c == nil {
		return errors.New("A Termux package was staged with no closure planned for it.")
	}
	usr := filepath.Join(b.Dir, filepath.FromSlash(termux.Root))
	err := filepath.WalkDir(usr, func(file string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		if _, ok, err := readObject(file); err != nil || !ok {
			return err
		}
		rel, err := filepath.Rel(usr, file)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		relocated, changed, err := termux.Relocate(data, termux.OriginPath(filepath.ToSlash(rel)))
		if err != nil {
			return fmt.Errorf("%s: %w", filepath.ToSlash(rel), err)
		}
		if !changed {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.WriteFile(file, relocated, info.Mode().Perm())
	})
	if err != nil {
		return err
	}
	lib := filepath.Join(usr, "lib")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		return err
	}
	prefix := termuxPrefix()
	for _, name := range slices.Sorted(maps.Keys(c.plan.Linked)) {
		if fsx.Lexists(filepath.Join(lib, name)) {
			continue
		}
		if err := os.Symlink(filepath.Join(prefix, "lib", name), filepath.Join(lib, name)); err != nil {
			return err
		}
	}
	record := termuxRecord{Arch: c.plan.Arch, Linked: c.plan.Linked, System: c.plan.System, Wanted: c.plan.Wanted}
	for _, q := range c.plan.Take {
		record.Taken = append(record.Taken, q.Name+" "+q.Version)
	}
	for _, name := range slices.Sorted(maps.Keys(c.plan.Stranded)) {
		for _, file := range c.plan.Stranded[name] {
			record.Stranded = append(record.Stranded, name+": "+file)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.plan.Foreign)) {
		for _, file := range c.plan.Foreign[name] {
			record.Foreign = append(record.Foreign, name+": "+file)
		}
	}
	// The program's own file, both sides resolved, as the staged folder may lie behind a link
	resolved, err := filepath.EvalSymlinks(usr)
	if err != nil {
		return err
	}
	if main, err := filepath.EvalSymlinks(p.Termux.main(b.Dir)); err == nil {
		if rel, err := filepath.Rel(resolved, main); err == nil && slices.Contains(c.plan.Stranded[c.plan.Take[0].Name], filepath.ToSlash(rel)) {
			return Failure(p.Name, fmt.Sprintf("Termux built %s with no library path, so it finds none of its libraries outside Termux's folder.",
				filepath.ToSlash(rel)), installInstead(termux.Install(c.plan.Take[0].Name)))
		}
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(b.Dir, termuxRecordFile), append(data, '\n'), 0o644)
}

// The record of an entry of a Termux closure
func readTermuxRecord(entry string) (termuxRecord, error) {
	var record termuxRecord
	data, err := os.ReadFile(filepath.Join(entry, termuxRecordFile))
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, fmt.Errorf("Its record %s is unreadable: %w", termuxRecordFile, err)
	}
	return record, nil
}

// Why an entry of a Termux package would not run, empty when it would: its program there, and every library each ELF file of it built for
// the target's processor needs found in the entry's own lib folder, as a link there that still resolves, or among Android's. A file built
// for another processor is left aside, as the closure left it
func termuxCheck(p *Package, entry, target string) string {
	main := p.Termux.main(entry)
	if !fsx.IsFile(main) {
		rel, _ := filepath.Rel(entry, main)
		return fmt.Sprintf("%s is missing from %s", filepath.ToSlash(rel), entry)
	}
	if _, err := readTermuxRecord(entry); err != nil {
		return "its closure record can't be read: " + strs.Full(err.Error())
	}
	usr := filepath.Join(entry, filepath.FromSlash(termux.Root))
	lib := filepath.Join(usr, "lib")
	system := termuxSystem(bionicArches[target])
	machine, _ := termux.Machine(bionicArches[target])
	missing := ""
	_ = filepath.WalkDir(usr, func(file string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		object, ok, err := readObject(file)
		if err != nil || !ok || object.Machine != machine {
			return nil
		}
		for _, need := range object.Needed {
			name := need
			if rest, under := strings.CutPrefix(need, termux.Prefix+"/lib/"); under {
				name = rest
			}
			if fsx.IsFile(filepath.Join(lib, name)) || system[name] && name == need {
				continue
			}
			rel, _ := filepath.Rel(entry, file)
			missing = fmt.Sprintf("%s needs the library %s, which is neither in %s nor among the libraries Android gives apps", filepath.ToSlash(rel),
				name, lib)
			return fs.SkipAll
		}
		return nil
	})
	return missing
}

// Whether every library an entry of a Termux closure links from the phone's Termux is still there
func termuxLinked(entry string) bool {
	record, err := readTermuxRecord(entry)
	if err != nil {
		return false
	}
	lib := filepath.Join(entry, filepath.FromSlash(termux.Root), "lib")
	for name := range record.Linked {
		if !fsx.IsFile(filepath.Join(lib, name)) {
			return false
		}
	}
	return true
}

// The upstream part of a Debian version, its epoch and revision left out, as the program itself names its version: 1.27.4 of 3:1.27.4-1
func termuxUpstream(version string) string {
	if _, rest, ok := strings.Cut(version, ":"); ok {
		version = rest
	}
	if i := strings.LastIndexByte(version, '-'); i > 0 {
		version = version[:i]
	}
	return version
}

// A program installed from Termux's repository on this phone, as its entry holds it
type Closure struct {
	// Package of icebath and the version of Termux's package installed
	Name, Version string
	// Termux's architecture, and the packages taken, the program's first, each as its name and version
	Arch  string
	Taken []string
	// Libraries linked from the phone's Termux, by the package of it owning each
	Linked map[string]string
	// Packages its Depends name that the phone's Termux lacks, as a user installs them
	Wanted []string
	// ELF files of it that find none of the libraries they need, being built with no library path
	Stranded []string
	// ELF files of it built for another processor, which nothing loads, so they were left as they came
	Foreign []string
	// Why the entry would not run as it stands, empty when it would
	Broken string
}

// Programs installed from Termux's repository on this phone, by name. None elsewhere
func (h *Packages) Closures() []Closure {
	target := CurrentTarget()
	if !OnAndroid(target) {
		return nil
	}
	s := h.store()
	f, err := readFacts(s.root, false)
	if err != nil {
		return nil
	}
	device := termuxDevice(bionicArches[target])
	var out []Closure
	for _, name := range h.Names() {
		p, err := h.Package(name)
		got, ok := f.get(name)
		if err != nil || !p.termux(target) || !ok || got.Target != target || !f.installed(name, s.root, nil, nil) {
			continue
		}
		entry := s.entry(got.Entry)
		c := Closure{Name: name, Version: got.Version, Broken: termuxCheck(p, entry, target)}
		if record, err := readTermuxRecord(entry); err == nil {
			c.Arch, c.Taken, c.Linked, c.Stranded, c.Foreign = record.Arch, record.Taken, record.Linked, record.Stranded, record.Foreign
			for _, wanted := range record.Wanted {
				if _, has := device.Installed[wanted]; !has {
					c.Wanted = append(c.Wanted, wanted)
				}
			}
		}
		out = append(out, c)
	}
	return out
}

// Whether any program of the store came from Termux's repository, whose kept indexes Clean then leaves alone
func (h *Packages) termuxInstalled() bool {
	s := h.store()
	f, err := readFacts(s.root, false)
	if err != nil {
		return true
	}
	for name, got := range f.packages {
		if p, err := h.Package(name); err == nil && p.Termux != nil && OnAndroid(got.Target) {
			return true
		}
	}
	return false
}

// What an update decides for a Termux package on this phone: the version Termux's repository serves, and the closure moved when an archive
// pinned is no longer the index's, the pool having rebuilt that package, or when no closure is pinned. The repository is read through the
// index reads of the operation the settings are of
func (h *Packages) resolveTermux(cfg *config.Config, p *Package, target string, locked *string, pinned Archives) (*decision, error) {
	d := &decision{name: p.Name, locked: locked, style: termuxStyle}
	repo, err := h.repository(target, func(rawURL string) ([]byte, error) { return fetch(cfg, rawURL) })
	if err != nil {
		return nil, err
	}
	index, err := repo.index()
	if err != nil {
		return nil, err
	}
	program, err := repo.program(p)
	if err != nil {
		return nil, err
	}
	d.version, d.build = &program.Version, program.Version
	served := map[string]bool{}
	for _, q := range index.Packages {
		served[q.SHA256] = true
	}
	if len(pinned) == 0 || slices.ContainsFunc(pinned, func(a Artifact) bool { return !served[a.SHA256] }) {
		d.moved = []string{}
	}
	return d, nil
}

// Style of a decision on a Termux package, whose versions dpkg orders
const termuxStyle = "termux"

// The version of a Termux package a user pins on this phone: the one Termux's repository serves, given whole or as its upstream part, or
// not given at all. The closure is planned by the install
func (h *Packages) pinTermux(cfg *config.Config, p *Package, version, target string) (string, error) {
	repo, err := h.repository(target, func(rawURL string) ([]byte, error) { return fetch(cfg, rawURL) })
	if err != nil {
		return "", err
	}
	program, err := repo.program(p)
	if err != nil {
		return "", err
	}
	if version != "" && termux.Compare(program.Version, version) != 0 && termuxUpstream(program.Version) != version {
		return "", fmt.Errorf("Termux's repository only has %s %s, and its pool has no other build, so this phone can't pin another version.",
			p.Termux.Package, program.Version)
	}
	return program.Version, nil
}
