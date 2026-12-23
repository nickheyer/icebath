// Command checksums verifies release artifacts and checksums.txt signatures using the repository's embedded signing keys.
//
// Environment variables:
//   - RELEASE_DIR: directory containing release artifacts (default "dist/release")
//   - RELEASE_TAG: release tag to verify (default parsed from checksums.txt)
//   - RELEASE_PUBLISHED: RFC 3339 publish timestamp for key validity checks (default current time)
package main

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// defaultDir is the release artifact directory used when RELEASE_DIR is unset.
const defaultDir = "dist/release"

func main() {
	if err := check(); err != nil {
		fmt.Fprintln(os.Stderr, "checksums: "+err.Error())
		os.Exit(1)
	}
}

// check verifies the checksums.txt signature and the SHA-256 digest of every artifact in RELEASE_DIR.
func check() error {
	dir := cmp.Or(os.Getenv("RELEASE_DIR"), defaultDir)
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
	when := time.Now()
	if published := os.Getenv("RELEASE_PUBLISHED"); published != "" {
		if when, err = time.Parse(time.RFC3339, published); err != nil {
			return fmt.Errorf("invalid RFC 3339 publish time %q for %s", published, tag)
		}
	}
	what := fmt.Sprintf("%s (%s)", install.Checksums, tag)
	if install.Keyed() {
		signature, err := os.ReadFile(filepath.Join(dir, install.Checksums+install.SignatureSuffix))
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("missing signature for %s", what)
		}
		if err != nil {
			return fmt.Errorf("read signature for %s: %v", what, err)
		}
		if err := install.Verify(what, sums, signature, when); err != nil {
			return err
		}
		fmt.Printf("checksums: verified signature for %s\n", what)
	} else {
		fmt.Printf("::warning title=Release verified by digest only::%s\n", install.Checked())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || name == install.Checksums || name == install.Checksums+install.SignatureSuffix {
			continue
		}
		want := install.ChecksumOf(sums, name)
		if want == "" {
			return fmt.Errorf("%s is not listed in %s", name, what)
		}
		got, err := fsx.Digest(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("read %s: %v", name, err)
		}
		if got != want {
			return fmt.Errorf("%s sha256 mismatch: got %s, want %s (%s)", name, got, want, what)
		}
		fmt.Printf("checksums: verified %s against %s\n", name, what)
	}
	return nil
}
