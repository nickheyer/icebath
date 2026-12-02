// Command wheels writes the PyPI distributions of icebath-cli for a stable release: a wheel for every program of the full tier the release
// archives hold, the program itself as the script pip, pipx and uv put on PATH, tagged for the platform the program file says it runs on,
// and the sdist, which builds the program from the release's source with Go where no wheel fits. The workflow of PyPI runs it in the
// checkout of the tag once the release's files are checked: RELEASE_DIR is the folder of checksums.txt, the archives and the source archive
// (dist/release by default), RELEASE_TAG the tag (the version checksums.txt names by default), WHEELS_DIR the folder it writes (dist/wheels
// by default)
package main

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/internal/install"
	"github.com/nickheyer/icebath/pkg/fsx"
)

func main() {
	if err := write(); err != nil {
		fmt.Fprintln(os.Stderr, "wheels: "+err.Error())
		os.Exit(1)
	}
}

// Writes a wheel for every archive of the full tier of the release and the sdist of its source, saying the path of each
func write() error {
	dir := cmp.Or(os.Getenv("RELEASE_DIR"), "dist/release")
	out := cmp.Or(os.Getenv("WHEELS_DIR"), "dist/wheels")
	sums, err := os.ReadFile(filepath.Join(dir, install.Checksums))
	if err != nil {
		return fmt.Errorf("The %s of the release can't be read from %s: %v.", install.Checksums, dir, err)
	}
	tag := os.Getenv("RELEASE_TAG")
	if tag == "" {
		versions := install.Versions(sums)
		if len(versions) != 1 {
			return fmt.Errorf("The %s names %d versions of icebath, so RELEASE_TAG must say which release it is.", install.Checksums,
				len(versions))
		}
		tag = "v" + versions[0]
	}
	if !install.Stable(tag) {
		return fmt.Errorf("%s is no stable release tag vX.Y.Z, and only stable releases go to PyPI.", tag)
	}
	version := strings.TrimPrefix(tag, "v")
	license, err := os.ReadFile("LICENSE")
	if err != nil {
		return fmt.Errorf("The LICENSE of the checkout can't be read: %v.", err)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	// An archive of the full tier of this version, and the OS and architecture of its program
	archive := regexp.MustCompile(`^icebath_` + regexp.QuoteMeta(version) + `_([a-z0-9]+)_([a-z0-9]+)\.(?:tar\.gz|zip)$`)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var built []install.Build
	for _, entry := range entries {
		m := archive.FindStringSubmatch(entry.Name())
		if m == nil || !entry.Type().IsRegular() {
			continue
		}
		if entry.Name() != install.Archive(version, install.Full, m[1], m[2]) {
			continue
		}
		b, path, err := wheelOf(filepath.Join(dir, entry.Name()), sums, version, m[1], m[2], out, license)
		if err != nil {
			return err
		}
		built = append(built, b)
		fmt.Println(path)
	}
	if len(built) == 0 {
		return fmt.Errorf("%s holds no archive of icebath %s.", dir, version)
	}
	// The release's source archive, goreleaser's git archive of the tag under its default name
	source := filepath.Join(dir, "icebath-"+version+".tar.gz")
	if err := checked(source, sums); err != nil {
		return err
	}
	// The commit of the release, which every program of it names alike
	first := built[0]
	if i := slices.IndexFunc(built, func(b install.Build) bool { return b.Commit != first.Commit }); i >= 0 {
		return fmt.Errorf("The programs of the release name two commits, %s and %s.", first.Commit, built[i].Commit)
	}
	path, err := writeSdist(out, version, source, first)
	if err != nil {
		return err
	}
	fmt.Println(path)
	return nil
}

// Whether the file has the digest the checksums of the release give it; an error that says how it does not
func checked(path string, sums []byte) error {
	name := filepath.Base(path)
	want := install.ChecksumOf(sums, name)
	if want == "" {
		return fmt.Errorf("The %s of the release lists no %s.", install.Checksums, name)
	}
	got, err := fsx.Digest(path)
	if err != nil {
		return fmt.Errorf("The file %s can't be read: %v.", name, err)
	}
	if got != want {
		return fmt.Errorf("The file %s has the sha256 %s, and the %s gives %s.", name, got, install.Checksums, want)
	}
	return nil
}

// Writes the wheel of the program of one archive: the archive checked against the checksums, its program taken out and read, which must be
// the build of the version for the OS and architecture the archive names. The program's build and the wheel's path
func wheelOf(archive string, sums []byte, version, goos, goarch, out string, license []byte) (install.Build, string, error) {
	if err := checked(archive, sums); err != nil {
		return install.Build{}, "", err
	}
	work, err := os.MkdirTemp("", "icebath-wheel-*")
	if err != nil {
		return install.Build{}, "", err
	}
	defer os.RemoveAll(work)
	program, err := install.Unpack(archive, work, goos)
	if err != nil {
		return install.Build{}, "", err
	}
	b, err := install.Read(program)
	if err != nil {
		return install.Build{}, "", err
	}
	if b.OS != goos || b.Arch != goarch || strings.TrimPrefix(b.Version, "v") != version {
		return install.Build{}, "", fmt.Errorf("The program of %s is icebath %s for %s/%s, not %s for %s/%s.", filepath.Base(archive), b.Version,
			b.OS, b.Arch, version, goos, goarch)
	}
	tags, err := platformTags(program, goos, goarch)
	if err != nil {
		return install.Build{}, "", err
	}
	data, err := os.ReadFile(program)
	if err != nil {
		return install.Build{}, "", err
	}
	path, err := writeWheel(out, version, install.ProgramName(goos), data, tags, license)
	return b, path, err
}
