// Command wheels builds PyPI wheel and sdist distributions for a stable release of icebath-server.
//
// Environment variables:
//   - RELEASE_DIR: directory containing checksums.txt, binary archives, and source tarball (default "dist/release")
//   - RELEASE_TAG: stable release tag vX.Y.Z (default parsed from checksums.txt)
//   - WHEELS_DIR: output directory for built distributions (default "dist/wheels")
package main

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

func main() {
	if err := write(); err != nil {
		fmt.Fprintln(os.Stderr, "wheels: "+err.Error())
		os.Exit(1)
	}
}

// write builds a wheel for each release archive and one sdist, printing each output path.
func write() error {
	dir := cmp.Or(os.Getenv("RELEASE_DIR"), "dist/release")
	out := cmp.Or(os.Getenv("WHEELS_DIR"), "dist/wheels")
	sums, err := os.ReadFile(filepath.Join(dir, install.Checksums))
	if err != nil {
		return fmt.Errorf("read %s from %s: %v", install.Checksums, dir, err)
	}
	tag := os.Getenv("RELEASE_TAG")
	if tag == "" {
		versions := install.Versions(sums)
		if len(versions) != 1 {
			return fmt.Errorf("%s lists %d versions. Set RELEASE_TAG to select one.", install.Checksums, len(versions))
		}
		tag = "v" + versions[0]
	}
	if !install.Stable(tag) {
		return fmt.Errorf("%s is not a stable release tag (expected vX.Y.Z)", tag)
	}
	version := strings.TrimPrefix(tag, "v")
	license, err := os.ReadFile("LICENSE")
	if err != nil {
		return fmt.Errorf("read LICENSE: %v", err)
	}
	notices, err := os.ReadFile("THIRD_PARTY_NOTICES")
	if err != nil {
		return fmt.Errorf("read THIRD_PARTY_NOTICES: %v", err)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	// Match release archives for this version and extract GOOS/GOARCH.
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
		if entry.Name() != install.Archive(version, m[1], m[2]) {
			continue
		}
		b, path, err := wheelOf(filepath.Join(dir, entry.Name()), sums, version, m[1], m[2], out, license, notices)
		if err != nil {
			return err
		}
		built = append(built, b)
		fmt.Println(path)
	}
	if len(built) == 0 {
		return fmt.Errorf("no release archives found for icebath %s in %s", version, dir)
	}
	// Verify the GoReleaser source tarball before packaging the sdist.
	source := filepath.Join(dir, "icebath-"+version+".tar.gz")
	if err := checked(source, sums); err != nil {
		return err
	}
	// Ensure all release binaries were built from the same commit.
	first := built[0]
	if i := slices.IndexFunc(built, func(b install.Build) bool { return b.Commit != first.Commit }); i >= 0 {
		return fmt.Errorf("mismatched build commits across release binaries: %s vs %s", first.Commit, built[i].Commit)
	}
	path, err := writeSdist(out, version, source, first)
	if err != nil {
		return err
	}
	fmt.Println(path)
	return nil
}

// checked verifies that path matches its SHA-256 digest in sums.
func checked(path string, sums []byte) error {
	name := filepath.Base(path)
	want := install.ChecksumOf(sums, name)
	if want == "" {
		return fmt.Errorf("%s is not listed in %s", name, install.Checksums)
	}
	got, err := fsx.Digest(path)
	if err != nil {
		return fmt.Errorf("read %s: %v", name, err)
	}
	if got != want {
		return fmt.Errorf("%s sha256 mismatch: got %s, want %s (%s)", name, got, want, install.Checksums)
	}
	return nil
}

// wheelOf verifies archive, validates its binary metadata against version/goos/goarch, and writes a platform wheel.
func wheelOf(archive string, sums []byte, version, goos, goarch, out string, license, notices []byte) (install.Build, string, error) {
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
		return install.Build{}, "", fmt.Errorf("%s contains icebath %s (%s/%s), expected %s (%s/%s)", filepath.Base(archive), b.Version,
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
	path, err := writeWheel(out, version, install.ProgramName(goos), data, tags, license, notices)
	return b, path, err
}
