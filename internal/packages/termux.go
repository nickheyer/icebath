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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/termux"
)

// Termux configures installation of a Termux package and its library closure on Android.
type Termux struct {
	// Package name in the Termux repository (such as nodejs).
	Package string
	// Binary path relative to Termux's usr prefix (such as bin/node).
	Main string
}

// termux reports whether p should be installed from Termux on target.
func (p *Package) termux(target string) bool {
	return p.Termux != nil && OnAndroid(target)
}

// main returns the expected executable path inside a Termux store entry.
func (t *Termux) main(entry string) string {
	return filepath.Join(entry, filepath.FromSlash(termux.Root), filepath.FromSlash(t.Main))
}

// termuxPrefix returns the active Termux usr prefix path.
func termuxPrefix() string {
	return cmp.Or(proc.TermuxPrefix(), termux.Prefix)
}

// termuxCache returns the directory caching Termux repository metadata and indexes.
func (h *Packages) termuxCache() string {
	return filepath.Join(h.dir(), "cache", "termux")
}

// termuxMirrors returns Termux repository mirrors ordered by pkg priority (apt sources, default, upstream, chosen mirrors, then weighted mirrors).
func termuxMirrors() []string {
	prefix := termuxPrefix()
	var out []string
	add := func(mirror string) {
		mirror = strings.TrimRight(strings.TrimSpace(mirror), "/")
		if (strings.HasPrefix(mirror, "https://") || strings.HasPrefix(mirror, "http://")) && !slices.Contains(out, mirror) {
			out = append(out, mirror)
		}
	}
	// pkg checks main.sources first, falling back to the first deb entry in sources.list.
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
	if resolved, err := fsx.Real(group); err == nil {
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

// termuxKeys loads OpenPGP keyrings trusted by Termux apt.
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

// termuxGet fetches a Termux repository URL using the profile environment.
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

// repository stores metadata and mirror order for an authenticated Termux repository.
type repository struct {
	arch    string
	mirrors []string
	release *termux.Release
	get     func(rawURL string) ([]byte, error)
	home    string
	cache   string
}

// Termux architecture names keyed by icebath Android target.
var bionicArches = sync.OnceValue(func() map[string]string {
	return map[string]string{"linux-arm64-bionic": "aarch64", "linux-arm-bionic": "arm", "linux-x64-bionic": "x86_64",
		"linux-x86-bionic": "i686"}
})

// Filename storing the cached signed InRelease file per architecture.
const termuxReleaseFile = "InRelease"

// repository selects the first Termux mirror serving a valid, non-expired, non-downgraded signed InRelease for target.
func (h *Packages) repository(target string, get func(rawURL string) ([]byte, error)) (*repository, error) {
	arch, ok := bionicArches()[target]
	if !ok {
		return nil, &termux.Refusal{Reason: fmt.Sprintf("Termux does not support %s.", target)}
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
			err = fmt.Errorf("Release does not include packages for %s.", arch)
		case before != nil && release.Date.Before(before.Date):
			err = fmt.Errorf("Release dated %s is older than cached release %s.", release.Date.UTC().Format(time.RFC1123),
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
	return nil, fmt.Errorf("No Termux mirror served a valid signed release. %s Check the connection or run termux-change-repo in "+
		"Termux, then try again.", strings.Join(failures, " "))
}

// In-process cache of parsed Termux Packages and Contents indexes keyed by SHA-256. The map is made on the first write.
var termuxRead struct {
	sync.Mutex
	files map[string]termuxReading
}

// termuxReading pairs a parsed Termux index with its source file SHA-256.
type termuxReading struct {
	sha  string
	read any
}

// readIndex returns a cached parsed index matching sha or invokes read.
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
	if termuxRead.files == nil {
		termuxRead.files = map[string]termuxReading{}
	}
	termuxRead.files[name] = termuxReading{sha: sha, read: value}
	return value, nil
}

// digestOf returns the lowercase hex SHA-256 digest of data.
func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// file fetches and caches a release index file verified against its SHA-256 in InRelease.
func (r *repository) file(name string) ([]byte, string, error) {
	want, ok := r.release.Files[name]
	if !ok {
		return nil, "", fmt.Errorf("Termux release does not list %s.", name)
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
			err = errors.New("Downloaded bytes do not match the release SHA-256.")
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
	return nil, "", fmt.Errorf("No Termux mirror served %s. %s Check the connection or run termux-change-repo in Termux, "+
		"then try again.", name, strings.Join(failures, " "))
}

// index loads and parses the Termux Packages index for r.arch.
func (r *repository) index() (*termux.Index, error) {
	name := termux.PackagesFile(r.arch)
	data, sha, err := r.file(name)
	if err != nil {
		return nil, err
	}
	return readIndex(name, sha, func() (*termux.Index, error) {
		z, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("failed to decompress Termux package index: %w", err)
		}
		defer z.Close()
		return termux.ReadIndex(z, r.arch)
	})
}

// contents loads and parses the Termux Contents index for r.arch.
func (r *repository) contents() (termux.Contents, error) {
	name := termux.ContentsFile(r.arch)
	data, sha, err := r.file(name)
	if err != nil {
		return nil, err
	}
	return readIndex(name, sha, func() (termux.Contents, error) {
		z, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("failed to decompress Termux contents index: %w", err)
		}
		defer z.Close()
		contents, err := termux.ReadContents(z)
		if err != nil {
			return nil, fmt.Errorf("failed to parse Termux contents index: %w", err)
		}
		return contents, nil
	})
}

// program looks up the primary Termux package entry for p.
func (r *repository) program(p *Package) (termux.Package, error) {
	index, err := r.index()
	if err != nil {
		return termux.Package{}, err
	}
	found := index.Meeting(termux.Relation{Name: p.Termux.Package})
	if len(found) == 0 {
		return termux.Package{}, &termux.Refusal{Reason: fmt.Sprintf("Termux repository has no package %s for %s.", p.Termux.Package, r.arch)}
	}
	return found[0], nil
}

// termuxBits returns the pointer bit width (32 or 64) for Termux architecture arch.
func termuxBits(arch string) int {
	if arch == "aarch64" || arch == "x86_64" {
		return 64
	}
	return 32
}

// termuxSystem returns Android NDK and vendor/system public shared libraries loadable by apps.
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

// termuxDevice inspects installed dpkg/pacman packages, prefix libraries, and Android system libraries on the device.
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

// termuxFiles scans an unpacked Termux usr tree for direct lib entries and ELF metadata.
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

// readObject parses ELF dynamic dependencies and RPATH/RUNPATH from file.
func readObject(file string) (termux.Object, bool, error) {
	f, err := os.Open(file)
	if err != nil {
		return termux.Object{}, false, err
	}
	defer f.Close()
	return termux.ReadObject(f)
}

// closure stores the resolved Termux dependency plan, primary version, and archive list.
type closure struct {
	plan     *termux.Plan
	version  string
	archives Archives
}

// plan resolves the Termux dependency closure for p and pre-fetches its .deb archives.
func (h *Packages) plan(ctx context.Context, env httpx.Env, p *Package, target string, s *store, scratch string, r Reporter) (*closure, error) {
	r = reporter(r)
	r.Status("Reading Termux repository...")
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
		r.Status("Inspecting Termux package " + q.Name + " " + q.Version + "...")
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

// installInstead formats a fallback Termux pkg/apt installation instruction.
func installInstead(line string) string {
	if line == "" {
		return ""
	}
	return "Install Termux's build directly in Termux with " + line + "."
}

// planned reports whether l includes resolved archive pins for p on target.
func (l *lockfile) planned(p *Package, target string) bool {
	return !p.termux(target) || len(l.artifacts(p.Name, target)) > 0
}

// repin updates lock.json with the resolved Termux closure and notifies the user.
func (h *Packages) repin(p *Package, l *lockfile, pinned string, had bool, c *closure, target string, r Reporter) error {
	l.set(p.Name, c.version, map[string]Archives{target: c.archives})
	if err := l.save(); err != nil {
		return err
	}
	switch {
	case !had:
		r.Line(fmt.Sprintf("%s resolved from Termux repository at %s (%s).", p.Name, c.version, strs.Count(len(c.archives), "archive")), ToneStep)
	case pinned != c.version:
		r.Line(fmt.Sprintf("Updating %s from %s to %s from Termux repository.", p.Name, pinned, c.version), ToneStep)
	default:
		r.Line(fmt.Sprintf("Updating %s libraries from Termux repository.", p.Name), ToneStep)
	}
	if wanted := c.plan.Wanted; len(wanted) > 0 {
		r.Line(fmt.Sprintf("%s also requires %s from Termux, which is not installed. Run %s in Termux.", p.Name, strs.And(wanted),
			termux.Install(wanted...)), ToneWarn)
	}
	return nil
}

// Metadata filename recording a staged Termux closure.
const termuxRecordFile = ".termux.json"

// termuxRecord persists metadata for an installed Termux closure entry.
type termuxRecord struct {
	Arch string `json:"arch"`
	// Installed packages as "<name> <version>", primary package first.
	Taken []string `json:"taken"`
	// Libraries symlinked from the device's Termux prefix mapped to owning package.
	Linked map[string]string `json:"linked,omitempty"`
	// Android system libraries loaded by the closure.
	System []string `json:"system,omitempty"`
	// Declared dependencies absent from Termux when the closure was planned.
	Wanted []string `json:"wanted,omitempty"`
	// ELF files lacking RUNPATH that require non-Android libraries.
	Stranded []string `json:"stranded,omitempty"`
	// ELF files built for another architecture that are ignored at runtime.
	Foreign []string `json:"foreign,omitempty"`
}

// stageTermux rewrites ELF RUNPATHs, symlinks device Termux libraries, and writes .termux.json.
func stageTermux(b *Build, p *Package) error {
	c := b.closure
	if c == nil {
		return errors.New("cannot stage Termux package without a planned closure")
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
	// Resolve symlinks on both paths because the staging directory may be under a symlink.
	resolved, err := fsx.Real(usr)
	if err != nil {
		return err
	}
	if main, err := fsx.Real(p.Termux.main(b.Dir)); err == nil {
		if rel, err := filepath.Rel(resolved, main); err == nil && slices.Contains(c.plan.Stranded[c.plan.Take[0].Name], filepath.ToSlash(rel)) {
			return Failure(p.Name, fmt.Sprintf("Termux built %s without a RUNPATH, so it cannot locate its libraries outside Termux's prefix.",
				filepath.ToSlash(rel)), installInstead(termux.Install(c.plan.Take[0].Name)))
		}
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(b.Dir, termuxRecordFile), append(data, '\n'), 0o644)
}

// readTermuxRecord reads .termux.json from entry.
func readTermuxRecord(entry string) (termuxRecord, error) {
	var record termuxRecord
	data, err := os.ReadFile(filepath.Join(entry, termuxRecordFile))
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, fmt.Errorf("could not parse %s: %w", termuxRecordFile, err)
	}
	return record, nil
}

// termuxCheck verifies that the primary binary, closure record, and all required shared libraries for target exist.
func termuxCheck(p *Package, entry, target string) string {
	main := p.Termux.main(entry)
	if !fsx.IsFile(main) {
		rel, _ := filepath.Rel(entry, main)
		return fmt.Sprintf("%s is missing from %s", filepath.ToSlash(rel), entry)
	}
	if _, err := readTermuxRecord(entry); err != nil {
		return "corrupt closure record: " + strs.Full(err.Error())
	}
	usr := filepath.Join(entry, filepath.FromSlash(termux.Root))
	lib := filepath.Join(usr, "lib")
	system := termuxSystem(bionicArches()[target])
	machine, _ := termux.Machine(bionicArches()[target])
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
			missing = fmt.Sprintf("%s requires shared library %s, which is missing from %s and Android system libraries", filepath.ToSlash(rel),
				name, lib)
			return fs.SkipAll
		}
		return nil
	})
	return missing
}

// termuxLinked reports whether every symlinked device Termux library in .termux.json still exists.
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

// termuxUpstream extracts the upstream version portion from a Debian version string.
func termuxUpstream(version string) string {
	if _, rest, ok := strings.Cut(version, ":"); ok {
		version = rest
	}
	if i := strings.LastIndexByte(version, '-'); i > 0 {
		version = version[:i]
	}
	return version
}

// Closure describes an installed Termux package entry and its diagnostics.
type Closure struct {
	// Icebath package name and installed Termux package version.
	Name, Version string
	// Termux architecture and installed packages ("<name> <version>").
	Arch  string
	Taken []string
	// Libraries symlinked from device Termux mapped to owning package.
	Linked map[string]string
	// Missing declared Termux dependencies.
	Wanted []string
	// ELF files lacking RUNPATH for non-Android libraries.
	Stranded []string
	// Ignored ELF files for other architectures.
	Foreign []string
	// Verification error reason, or empty if healthy.
	Broken string
}

// Closures returns diagnostics for all installed Termux entries on Android.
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
	device := termuxDevice(bionicArches()[target])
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

// termuxInstalled reports whether any installed store entry uses Termux.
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

// resolveTermux checks Termux's repository for package updates or rebuilt archive hashes.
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

// Decision comparison style using Debian version ordering.
const termuxStyle = "termux"

// pinTermux validates a requested Termux version against the current repository package.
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
		return "", fmt.Errorf("Termux repository only provides %s %s, so no other version can be pinned.",
			p.Termux.Package, program.Version)
	}
	return program.Version, nil
}
