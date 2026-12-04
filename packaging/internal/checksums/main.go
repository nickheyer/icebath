// Command checksums checks what a package of icebath is made from against the release it comes from, as icebath checks a release before it
// updates: checksums.txt against its signature, made by a key the program of this checkout trusts, and every other file of the folder
// against the digest checksums.txt gives it. The workflows of the packages run it in the checkout of the release's tag, the folder of
// the release's files in RELEASE_DIR (dist/release by default), its tag in RELEASE_TAG (the version checksums.txt names by default) and
// its publish time in RELEASE_PUBLISHED, RFC 3339 (now by default, which refuses a key retired before now)
package main

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Folder of the release's files when RELEASE_DIR names none, in the checkout it runs in
const defaultDir = "dist/release"

func main() {
	if err := check(); err != nil {
		fmt.Fprintln(os.Stderr, "checksums: "+err.Error())
		os.Exit(1)
	}
}

// Checks the signature of the checksums of the release and the digest of every other file of the folder
func check() error {
	dir := cmp.Or(os.Getenv("RELEASE_DIR"), defaultDir)
	sums, err := os.ReadFile(filepath.Join(dir, install.Checksums))
	if err != nil {
		return fmt.Errorf("The release's %s can't be read from %s: %v.", install.Checksums, dir, err)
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
	when := time.Now()
	if published := os.Getenv("RELEASE_PUBLISHED"); published != "" {
		if when, err = time.Parse(time.RFC3339, published); err != nil {
			return fmt.Errorf("The publish time %q for %s is not an RFC 3339 time.", published, tag)
		}
	}
	what := install.Checksums + " of " + tag
	if install.Keyed() {
		signature, err := os.ReadFile(filepath.Join(dir, install.Checksums+install.SignatureSuffix))
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("The %s has no signature beside it, so it is not trusted.", what)
		}
		if err != nil {
			return fmt.Errorf("The signature of %s can't be read: %v.", what, err)
		}
		if err := install.Verify(what, sums, signature, when); err != nil {
			return err
		}
		fmt.Printf("checksums: the signature of %s was made by a key this checkout trusts\n", what)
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
			return fmt.Errorf("The %s does not list %s, so it does not belong to this release.", what, name)
		}
		got, err := fsx.Digest(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("The file %s can't be read: %v.", name, err)
		}
		if got != want {
			return fmt.Errorf("The file %s has the sha256 %s, and the %s gives %s.", name, got, what, want)
		}
		fmt.Printf("checksums: %s has the digest the %s gives it\n", name, what)
	}
	return nil
}
