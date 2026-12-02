package packages

import (
	"bytes"
	"compress/gzip"
	"context"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/openpgp"
	"golang.org/x/crypto/openpgp/armor"
	"golang.org/x/crypto/openpgp/clearsign"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/termux"
)

// A phone of the test: its Termux's folder a temporary one, as PREFIX and TERMUX_VERSION name it in Termux's shells, holding the files given
// by their path under it
func termuxPhone(t *testing.T, files map[string]string) string {
	t.Helper()
	prefix := filepath.Join(t.TempDir(), "usr")
	t.Setenv("TERMUX_VERSION", "0.118.3")
	t.Setenv("PREFIX", prefix)
	for name, text := range files {
		path := filepath.Join(prefix, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return prefix
}

// A package manager on a settings folder of its own, with the packages given declared
func termuxHost(t *testing.T, declared ...Package) *Packages {
	t.Helper()
	t.Setenv(RuntimeDirEnv, "")
	h := &Packages{config: config.New(t.TempDir())}
	h.Register(Declared{Tools: declared})
	return h
}

// Bytes compressed as Termux serves its indexes
func gzipped(t *testing.T, text string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// Lines of a release of the repository, made at the date given for the architectures given, naming each file with its SHA-256 and size
func termuxRelease(date, arches string, files map[string][]byte) string {
	text := "Origin: termux-main stable\nSuite: stable\nCodename: stable\nDate: " + date + "\nArchitectures: " + arches +
		"\nComponents: main\nSHA256:\n"
	for _, name := range slices.Sorted(maps.Keys(files)) {
		text += fmt.Sprintf(" %s %d %s\n", digestOf(files[name]), len(files[name]), name)
	}
	return text
}

// Text clearsigned by the key, as Termux signs its InRelease
func clearsigned(t *testing.T, by *openpgp.Entity, text string) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := clearsign.Encode(&b, by.PrivateKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// The public half of a key, binary as termux-keyring installs it, or armored
func publicKey(t *testing.T, key *openpgp.Entity, armored bool) string {
	t.Helper()
	var b bytes.Buffer
	if !armored {
		if err := key.Serialize(&b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	w, err := armor.Encode(&b, openpgp.PublicKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Serialize(w); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// Index of packages of aarch64 the tests' repository serves, and its index of contents
const (
	termuxIndex = "Package: python\nVersion: 3.14.10-1\nArchitecture: aarch64\nDepends: libandroid-support, zlib\n" +
		"Filename: pool/main/p/python/python_3.14.10-1_aarch64.deb\nSize: 100\n" +
		"SHA256: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n\n" +
		"Package: zlib\nVersion: 1.3.1\nArchitecture: aarch64\nFilename: pool/main/z/zlib/zlib_1.3.1_aarch64.deb\nSize: 10\n" +
		"SHA256: bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n"
	termuxContents = "data/data/com.termux/files/usr/lib/libz.so.1 zlib\n"
)

// The mirrors of Termux's repository, asked in the order pkg asks them: the one the phone's sources name (main.sources before sources.list),
// termux-tools' default, the origin, then the mirror or the group termux-change-repo chose, else every group, the heaviest first, dpkg's
// kept copies of a mirror file left out
func TestTheMirrorsOfTermuxAreAskedInTheOrderPkgAsksThem(t *testing.T) {
	one := "https://one.example/termux-main"
	mirror := func(address string, weight int) string {
		return fmt.Sprintf("WEIGHT=%d\nMAIN=\"%s\"\n", weight, address)
	}
	files := map[string]string{
		"etc/apt/sources.list":                        "deb [signed-by=x arch=aarch64] " + one + " stable main\n",
		"etc/termux/mirrors/default":                  mirror(termux.Default, 10),
		"etc/termux/mirrors/europe/a":                 mirror("https://a.example/termux-main", 1),
		"etc/termux/mirrors/europe/b":                 mirror("https://b.example/termux-main/", 5),
		"etc/termux/mirrors/europe/b.dpkg-old":        mirror("https://old.example/termux-main", 9),
		"etc/termux/mirrors/asia/c~":                  mirror("https://backup.example/termux-main", 9),
		"etc/termux/mirrors/north_america/d":          mirror("https://d.example/termux-main", 3),
		"etc/termux/mirrors/north_america/d.dpkg-new": mirror("https://new.example/termux-main", 9),
	}
	prefix := termuxPhone(t, files)
	every := []string{one, termux.Default, termux.Upstream, "https://b.example/termux-main", "https://d.example/termux-main",
		"https://a.example/termux-main"}
	if got := termuxMirrors(); !slices.Equal(got, every) {
		t.Fatalf("with no mirror chosen the mirrors are %v, want %v", got, every)
	}
	chosen := filepath.Join(prefix, "etc", "termux", "chosen_mirrors")
	if err := os.Symlink(filepath.Join(prefix, "etc", "termux", "mirrors", "europe"), chosen); err != nil {
		t.Fatal(err)
	}
	if got, want := termuxMirrors(), []string{one, termux.Default, termux.Upstream, "https://b.example/termux-main",
		"https://a.example/termux-main"}; !slices.Equal(got, want) {
		t.Fatalf("with the group of Europe chosen the mirrors are %v, want %v", got, want)
	}
	if err := os.Remove(chosen); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(prefix, "etc", "termux", "mirrors", "north_america", "d"), chosen); err != nil {
		t.Fatal(err)
	}
	if got, want := termuxMirrors(), []string{one, termux.Default, termux.Upstream, "https://d.example/termux-main"}; !slices.Equal(got, want) {
		t.Fatalf("with one mirror chosen the mirrors are %v, want %v", got, want)
	}
	if err := os.Remove(chosen); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(prefix, "etc", "termux", "mirrors", "gone"), chosen); err != nil {
		t.Fatal(err)
	}
	if got := termuxMirrors(); !slices.Equal(got, every) {
		t.Fatalf("with a mirror chosen that is gone the mirrors are %v, want %v", got, every)
	}
	sources := filepath.Join(prefix, "etc", "apt", "sources.list.d", "main.sources")
	if err := os.MkdirAll(filepath.Dir(sources), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sources, []byte("Types: deb\nURIs: https://grimler.se/termux/termux-main\nSuites: stable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := termuxMirrors(); got[0] != "https://grimler.se/termux/termux-main" || slices.Contains(got, one) {
		t.Fatalf("with main.sources the mirrors are %v", got)
	}
}

// Termux's repository is read only through a release the phone's keys signed and that apt would take now, and only through index files of
// the SHA-256 that release names: a mirror serving a release another key signed, an expired one, one older than the release read before or
// one for other processors is passed over, a mirror serving other bytes than the release names is passed over for the next, a kept copy is
// taken only for its hash, and with nothing left the reading is refused in words
func TestTermuxsRepositoryIsReadOnlyThroughItsSignedReleaseAndItsHashes(t *testing.T) {
	trusted, err := openpgp.NewEntity("Termux", "", "termux@example.org", nil)
	if err != nil {
		t.Fatal(err)
	}
	stranger, err := openpgp.NewEntity("Stranger", "", "stranger@example.org", nil)
	if err != nil {
		t.Fatal(err)
	}
	one := "https://one.example/termux-main"
	termuxPhone(t, map[string]string{
		"etc/apt/sources.list":                        "deb " + one + " stable main\n",
		"etc/apt/trusted.gpg.d/termux-autobuilds.gpg": publicKey(t, trusted, false),
	})
	const target = "linux-arm64-bionic"
	index, contents := gzipped(t, termuxIndex), gzipped(t, termuxContents)
	files := map[string][]byte{termux.PackagesFile("aarch64"): index, termux.ContentsFile("aarch64"): contents}
	current := termuxRelease("Mon, 1 Dec 2025 10:00:00 UTC", "aarch64 arm i686 x86_64", files)
	older := termuxRelease("Wed, 1 Oct 2025 10:00:00 UTC", "aarch64 arm i686 x86_64", files)
	served := map[string][]byte{}
	get := func(rawURL string) ([]byte, error) {
		if body, ok := served[rawURL]; ok {
			return body, nil
		}
		return nil, errors.New("It answered 404 Not Found.")
	}
	h := termuxHost(t)

	// A release another key signed is passed over for the next mirror, which goes first from then on; the release taken is kept
	served[termux.InRelease(one)] = clearsigned(t, stranger, current)
	served[termux.InRelease(termux.Default)] = clearsigned(t, trusted, current)
	repo, err := h.repository(target, get)
	if err != nil || !slices.Equal(repo.mirrors, []string{termux.Default, one, termux.Upstream}) || repo.arch != "aarch64" {
		t.Fatalf("the repository reads as %+v, %v", repo, err)
	}
	kept := filepath.Join(h.termuxCache(), "aarch64", termuxReleaseFile)
	if data, err := os.ReadFile(kept); err != nil || !bytes.Equal(data, served[termux.InRelease(termux.Default)]) {
		t.Fatalf("the release taken is not kept: %v", err)
	}

	// An index whose bytes are not the release's is passed over for the next mirror, and the one taken is kept by its hash
	served[termux.Dist(termux.Default, termux.PackagesFile("aarch64"))] = gzipped(t, termuxIndex+"\nPackage: planted\nVersion: 1\n"+
		"Filename: pool/x.deb\nSHA256: cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc\n")
	served[termux.Dist(one, termux.PackagesFile("aarch64"))] = index
	read, err := repo.index()
	if err != nil || len(read.Packages) != 2 || read.Packages["planted"].Name != "" {
		t.Fatalf("the index reads as %+v, %v", read, err)
	}
	copied := filepath.Join(h.termuxCache(), "aarch64", "Packages.gz."+digestOf(index))
	if data, err := os.ReadFile(copied); err != nil || !bytes.Equal(data, index) {
		t.Fatalf("the index taken is not kept by its hash: %v", err)
	}
	python := &Package{Name: "python", Termux: &Termux{Package: "python", Main: "bin/python3"}}
	if program, err := repo.program(python); err != nil || program.Version != "3.14.10-1" {
		t.Fatalf("python of the repository is %+v, %v", program, err)
	}
	if _, err := repo.program(&Package{Name: "node", Termux: &Termux{Package: "nodejs", Main: "bin/node"}}); err == nil ||
		!strings.Contains(err.Error(), "Termux's repository has no package nodejs for aarch64.") {
		t.Fatalf("a package the repository lacks is %v", err)
	}

	// No mirror serving the bytes the release names refuses the index in words
	for _, mirror := range []string{one, termux.Default, termux.Upstream} {
		served[termux.Dist(mirror, termux.ContentsFile("aarch64"))] = gzipped(t, termuxContents+"data/data/com.termux/files/usr/lib/libx.so x\n")
	}
	if _, err := repo.contents(); err == nil || !strings.Contains(err.Error(), "No mirror of Termux's repository served its Contents-aarch64.gz.") ||
		!strings.Contains(err.Error(), "It served other bytes than its release names.") {
		t.Fatalf("contents of other bytes than the release names are %v", err)
	}

	// A kept copy is taken for its hash with no mirror asked, and a damaged one is fetched again
	for name := range served {
		if strings.Contains(name, "/dists/stable/main/") {
			delete(served, name)
		}
	}
	if read, err := repo.index(); err != nil || len(read.Packages) != 2 {
		t.Fatalf("the kept index reads as %v", err)
	}
	if err := os.WriteFile(copied, []byte("damaged"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.index(); err == nil {
		t.Fatal("a damaged kept index is taken")
	}
	served[termux.Dist(termux.Upstream, termux.PackagesFile("aarch64"))] = index
	if _, err := repo.index(); err != nil {
		t.Fatalf("a damaged kept index is not fetched again: %v", err)
	}
	if data, _ := os.ReadFile(copied); !bytes.Equal(data, index) {
		t.Fatal("the index fetched again is not kept")
	}

	// A release older than the one read before is passed over, as apt never goes back to one, and with none newer the reading is refused
	served[termux.InRelease(one)] = clearsigned(t, trusted, older)
	served[termux.InRelease(termux.Default)] = clearsigned(t, trusted, older)
	served[termux.InRelease(termux.Upstream)] = clearsigned(t, trusted, current)
	if repo, err := h.repository(target, get); err != nil || repo.mirrors[0] != termux.Upstream {
		t.Fatalf("with two mirrors behind the repository reads as %+v, %v", repo, err)
	}
	served[termux.InRelease(termux.Upstream)] = clearsigned(t, trusted, older)
	if _, err := h.repository(target, get); err == nil || !strings.Contains(err.Error(), "is older than the one of Mon, 01 Dec 2025 10:00:00 UTC") {
		t.Fatalf("a release older than the one read before is %v", err)
	}

	// An expired release and one for other processors are passed over
	expired := strings.Replace(current, "Architectures:", "Valid-Until: Tue, 2 Dec 2025 10:00:00 UTC\nArchitectures:", 1)
	for _, mirror := range []string{one, termux.Default, termux.Upstream} {
		served[termux.InRelease(mirror)] = clearsigned(t, trusted, expired)
	}
	if _, err := h.repository(target, get); err == nil || !strings.Contains(err.Error(), "Termux's release expired on") {
		t.Fatalf("an expired release is %v", err)
	}
	for _, mirror := range []string{one, termux.Default, termux.Upstream} {
		served[termux.InRelease(mirror)] = clearsigned(t, trusted, termuxRelease("Mon, 1 Dec 2025 10:00:00 UTC", "aarch64", files))
	}
	if _, err := h.repository("linux-x86-bionic", get); err == nil || !strings.Contains(err.Error(), "Its release serves no packages for i686.") {
		t.Fatalf("a release for other processors is %v", err)
	}
	if _, err := h.repository("linux-mips-bionic", get); err == nil {
		t.Fatal("a processor Termux builds nothing for has a repository")
	}

	// The phone's armored keys are trusted too, and a phone with no key refuses with the line that installs Termux's keys
	termuxPhone(t, map[string]string{"etc/apt/sources.list": "deb " + one + " stable main\n",
		"etc/apt/trusted.gpg.d/termux.asc": publicKey(t, trusted, true)})
	if _, err := termuxHost(t).repository(target, get); err != nil {
		t.Fatalf("a release an armored key of the phone checks is refused: %v", err)
	}
	termuxPhone(t, map[string]string{"etc/apt/sources.list": "deb " + one + " stable main\n"})
	if _, err := termuxHost(t).repository(target, get); err == nil || !strings.Contains(err.Error(), termux.Install("termux-keyring")) {
		t.Fatalf("a phone with no key reads the repository: %v", err)
	}
}

// On a phone a package pins and updates to what Termux's repository serves alone, read through the index reads of the operation: a version
// it serves is pinned, named whole, by its upstream part or not at all, any other refused in words; an update moves the pin when the
// version moved, when an archive pinned is no longer the index's, or when no closure is pinned; dpkg's order decides what moved
func TestAPhonePinsAndUpdatesOnlyWhatTermuxsRepositoryServes(t *testing.T) {
	trusted, err := openpgp.NewEntity("Termux", "", "termux@example.org", nil)
	if err != nil {
		t.Fatal(err)
	}
	one := "https://one.example/termux-main"
	termuxPhone(t, map[string]string{
		"etc/apt/sources.list":             "deb " + one + " stable main\n",
		"etc/apt/trusted.gpg.d/termux.gpg": publicKey(t, trusted, false),
	})
	index := gzipped(t, termuxIndex)
	release := termuxRelease("Mon, 1 Dec 2025 10:00:00 UTC", "aarch64", map[string][]byte{termux.PackagesFile("aarch64"): index})
	const target = "linux-arm64-bionic"
	python := &Package{Name: "python", Termux: &Termux{Package: "python", Main: "bin/python3"}}
	h := termuxHost(t)
	cfg := config.New(t.TempDir())
	_, err = remembering(context.Background(), cfg, func(cfg *config.Config) (bool, error) {
		found, _ := readings.Load(cfg)
		within := found.(*reading)
		within.responses[termux.InRelease(one)] = clearsigned(t, trusted, release)
		within.responses[termux.Dist(one, termux.PackagesFile("aarch64"))] = index
		for _, c := range []struct{ asked, pinned string }{{"3.14.10-1", "3.14.10-1"}, {"3.14.10", "3.14.10-1"}, {"", "3.14.10-1"}} {
			if pinned, err := h.pinTermux(cfg, python, c.asked, target); err != nil || pinned != c.pinned {
				t.Fatalf("pinning %q pins %q, %v", c.asked, pinned, err)
			}
		}
		if _, err := h.pinTermux(cfg, python, "3.13.5", target); err == nil || !strings.Contains(err.Error(),
			"Termux's repository serves python 3.14.10-1 alone") {
			t.Fatalf("a version the repository does not serve is pinned: %v", err)
		}
		locked := "3.14.10-1"
		served := Archives{{URL: termux.Pool(termux.Upstream, "pool/main/p/python/python_3.14.10-1_aarch64.deb"),
			SHA256: strings.Repeat("a", 64)}}
		for _, c := range []struct {
			pinned  Archives
			changed bool
		}{{served, false}, {nil, true}, {Archives{{URL: served[0].URL, SHA256: strings.Repeat("d", 64)}}, true}} {
			d, err := h.resolveTermux(cfg, python, target, &locked, c.pinned)
			if err != nil || *d.version != "3.14.10-1" || d.style != termuxStyle || d.changed() != c.changed {
				t.Fatalf("with %v pinned the update decides %+v, %v", c.pinned, d, err)
			}
		}
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	moved, newer := "3.14.10-1", "3.14.11-1"
	for _, c := range []struct {
		d       decision
		changed bool
	}{
		{decision{style: termuxStyle, locked: &moved, version: &moved}, false},
		{decision{style: termuxStyle, locked: &moved, version: &newer}, true},
		{decision{style: termuxStyle, locked: &newer, version: &moved}, true},
		{decision{style: termuxStyle, version: &moved}, true},
	} {
		if c.d.changed() != c.changed {
			t.Fatalf("%+v changed: %v, want %v", c.d, c.d.changed(), c.changed)
		}
	}
	for version, upstream := range map[string]string{"3:1.27.4-1": "1.27.4", "3.14.10-1": "3.14.10", "0.13.10": "0.13.10", "1:3.6.5": "3.6.5",
		"6.6.20260307+really6.5.20250830-1": "6.6.20260307+really6.5.20250830"} {
		if got := termuxUpstream(version); got != upstream {
			t.Fatalf("the upstream part of %s is %s, want %s", version, got, upstream)
		}
	}
}

// An ELF file of the processor given, 64 bit and little endian as aarch64 and x86_64 are, holding only its dynamic section: the libraries it
// needs and, when given, its library path
func elfFile(machine elf.Machine, needed []string, runpath string) []byte {
	strtab := []byte{0}
	var dynamic []elf.Dyn64
	for _, name := range needed {
		dynamic = append(dynamic, elf.Dyn64{Tag: int64(elf.DT_NEEDED), Val: uint64(len(strtab))})
		strtab = append(append(strtab, name...), 0)
	}
	if runpath != "" {
		dynamic = append(dynamic, elf.Dyn64{Tag: int64(elf.DT_RUNPATH), Val: uint64(len(strtab))})
		strtab = append(append(strtab, runpath...), 0)
	}
	dynamic = append(dynamic, elf.Dyn64{Tag: int64(elf.DT_NULL)})
	names := []byte("\x00.dynstr\x00.dynamic\x00.shstrtab\x00")
	align := func(n int) int { return (n + 7) &^ 7 }
	strOff := 64
	dynOff := align(strOff + len(strtab))
	dynSize := len(dynamic) * 16
	namesOff := dynOff + dynSize
	shOff := align(namesOff + len(names))
	header := elf.Header64{Type: uint16(elf.ET_DYN), Machine: uint16(machine), Version: uint32(elf.EV_CURRENT), Shoff: uint64(shOff), Ehsize: 64,
		Shentsize: 64, Shnum: 4, Shstrndx: 3}
	copy(header.Ident[:], elf.ELFMAG)
	header.Ident[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	header.Ident[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	header.Ident[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	var b bytes.Buffer
	_ = binary.Write(&b, binary.LittleEndian, header)
	b.Write(strtab)
	b.Write(make([]byte, dynOff-b.Len()))
	_ = binary.Write(&b, binary.LittleEndian, dynamic)
	b.Write(names)
	b.Write(make([]byte, shOff-b.Len()))
	_ = binary.Write(&b, binary.LittleEndian, []elf.Section64{
		{},
		{Name: 1, Type: uint32(elf.SHT_STRTAB), Off: uint64(strOff), Size: uint64(len(strtab)), Addralign: 1},
		{Name: 9, Type: uint32(elf.SHT_DYNAMIC), Off: uint64(dynOff), Size: uint64(dynSize), Link: 1, Addralign: 8, Entsize: 16},
		{Name: 18, Type: uint32(elf.SHT_STRTAB), Off: uint64(namesOff), Size: uint64(len(names)), Addralign: 1},
	})
	return b.Bytes()
}

// A closure staged in its entry: every ELF file's library path rewritten to lead to the entry's lib folder, the phone's libraries linked
// there, the record written and read back; the entry's check finds every library, leaves aside a file built for another processor, and
// says which library went once the phone's copy is gone; a program built with no library path is refused
func TestAClosureIsStagedRecordedAndCheckedInItsEntry(t *testing.T) {
	prefix := termuxPhone(t, map[string]string{"lib/libandroid-support.so": "the phone's library"})
	const target = "linux-arm64-bionic"
	lib := termux.Prefix + "/lib"
	entry := t.TempDir()
	usr := filepath.Join(entry, filepath.FromSlash(termux.Root))
	for path, data := range map[string][]byte{
		"bin/python3":             elfFile(elf.EM_AARCH64, []string{"libpython3.14.so", "libandroid-support.so", "libc.so"}, lib),
		"lib/libpython3.14.so":    elfFile(elf.EM_AARCH64, []string{"libz.so.1", "libc.so"}, lib),
		"lib/libz.so.1":           elfFile(elf.EM_AARCH64, []string{"libc.so"}, lib),
		"lib/x86_64/helper.so":    elfFile(elf.EM_X86_64, []string{"libnowhere.so.7"}, lib),
		"share/doc/python/README": []byte("not an ELF file"),
	} {
		file := filepath.Join(usr, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	python := &Package{Name: "python", Termux: &Termux{Package: "python", Main: "bin/python3"}}
	plan := &termux.Plan{Arch: "aarch64", Take: []termux.Package{{Name: "python", Version: "3.14.10-1"}, {Name: "zlib", Version: "1.3.1"}},
		For: map[string][]string{"zlib": {"libz.so.1"}}, System: []string{"libc.so"},
		Linked: map[string]string{"libandroid-support.so": "libandroid-support"}, Wanted: []string{"ca-certificates"},
		Stranded: map[string][]string{}, Foreign: map[string][]string{"python": {"lib/x86_64/helper.so"}}}
	b := &Build{Dir: entry, Target: target, closure: &closure{plan: plan, version: "3.14.10-1"}}
	if err := stageTermux(b, python); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"bin/python3": "${ORIGIN}/../lib", "lib/libpython3.14.so": "${ORIGIN}",
		"lib/x86_64/helper.so": "${ORIGIN}/.."} {
		o, ok, err := readObject(filepath.Join(usr, filepath.FromSlash(path)))
		if err != nil || !ok || !slices.Equal(o.Runpath, []string{want}) {
			t.Fatalf("%s reads as %+v, %v, want the library path %s", path, o, err, want)
		}
	}
	if to, err := os.Readlink(filepath.Join(usr, "lib", "libandroid-support.so")); err != nil || to != filepath.Join(prefix, "lib",
		"libandroid-support.so") {
		t.Fatalf("the phone's library is linked to %s, %v", to, err)
	}
	record, err := readTermuxRecord(entry)
	if err != nil || record.Arch != "aarch64" || !slices.Equal(record.Taken, []string{"python 3.14.10-1", "zlib 1.3.1"}) ||
		!maps.Equal(record.Linked, plan.Linked) || !slices.Equal(record.Wanted, plan.Wanted) ||
		!slices.Equal(record.Foreign, []string{"python: lib/x86_64/helper.so"}) || len(record.Stranded) != 0 {
		t.Fatalf("the record reads back as %+v, %v", record, err)
	}
	if reason := termuxCheck(python, entry, target); reason != "" {
		t.Fatalf("the staged closure does not check: %s", reason)
	}
	if !termuxLinked(entry) {
		t.Fatal("the libraries linked from the phone read as gone")
	}

	if err := os.Remove(filepath.Join(prefix, "lib", "libandroid-support.so")); err != nil {
		t.Fatal(err)
	}
	if termuxLinked(entry) {
		t.Fatal("a library gone from the phone reads as linked")
	}
	if reason := termuxCheck(python, entry, target); !strings.Contains(reason, "bin/python3 needs the library libandroid-support.so") {
		t.Fatalf("the check of a closure missing a library says %q", reason)
	}

	plan.Stranded = map[string][]string{"python": {"bin/python3"}}
	err = stageTermux(b, python)
	if failure, ok := errors.AsType[*InstallError](err); !ok || !strings.Contains(failure.Cause, "Termux built bin/python3 with no library path") ||
		failure.Remedy != installInstead(termux.Install("python")) {
		t.Fatalf("a program built with no library path is staged: %v", err)
	}
	if err := os.WriteFile(filepath.Join(entry, termuxRecordFile), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readTermuxRecord(entry); err == nil {
		t.Fatal("a damaged record reads")
	}
	if reason := termuxCheck(python, entry, target); !strings.Contains(reason, "its record of the closure can't be read") {
		t.Fatalf("the check of an entry with a damaged record says %q", reason)
	}
}

// An update or a pin that moved a Termux package to a version alone leaves no entry standing at that pin, even one of that version, until
// its install plans the closure: the entry is found only as an earlier one, and stands outdated; once the pin names the closure installed,
// the entry stands at it
func TestAPinWithNoClosureYetLeavesNoEntryStandingAtIt(t *testing.T) {
	termuxPhone(t, nil)
	const target = "linux-arm64-bionic"
	python := Package{Name: "python", About: "Python", Feature: "Python", Termux: &Termux{Package: "python", Main: "bin/python3"}}
	sha := strings.Repeat("a", 64)
	for _, c := range []struct {
		pinned   map[string]Archives
		standing Standing
	}{
		{map[string]Archives{}, Outdated},
		{map[string]Archives{target: {{URL: termux.Pool(termux.Upstream, "pool/main/p/python/python_3.14.10-1_aarch64.deb"), SHA256: sha}}},
			Current},
	} {
		h := termuxHost(t, python)
		s := h.store()
		name := "python-3.14.10-1-" + target
		program := filepath.Join(s.entry(name), filepath.FromSlash(termux.Root), "bin", "python3")
		if err := os.MkdirAll(filepath.Dir(program), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(program, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.entry(name), termuxRecordFile), []byte(`{"arch": "aarch64", "taken": ["python 3.14.10-1"]}`),
			0o644); err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(filepath.Join(s.root, "facts.json"), map[string]any{"schema": lockSchema, "packages": map[string]fact{"python": {
			Entry: name, Version: "3.14.10-1", Target: target, Artifacts: []string{sha}, Digest: "kept"}}}); err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(filepath.Join(h.stateDir(), "lock.json"), map[string]any{"schema": lockSchema, "packages": map[string]Pin{
			"python": {Version: "3.14.10-1", Artifacts: c.pinned}}}); err != nil {
			t.Fatal(err)
		}
		p, err := h.Package("python")
		if err != nil {
			t.Fatal(err)
		}
		l := h.lock()
		f, err := readFacts(s.root, false)
		if err != nil {
			t.Fatal(err)
		}
		at, err := h.located(p, l, target, locating{})
		if err != nil || (at != nil) != (c.standing == Current) {
			t.Fatalf("with %v pinned the entry is found at the pin: %v, %v", c.pinned, at != nil, err)
		}
		if earlier, err := h.located(p, l, target, locating{outdated: true}); err != nil || earlier == nil {
			t.Fatalf("with %v pinned the entry is not found as an earlier one: %v", c.pinned, err)
		}
		if got := h.standing(p, l, f, s, target); got != c.standing {
			t.Fatalf("with %v pinned the entry stands %v, want %v", c.pinned, got, c.standing)
		}
	}
}
