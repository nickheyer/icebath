// Tools the egress proxy runs: iron-proxy, its archive's release checksums checked and their GPG signature verified where gpg is
package packages

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Name of the iron-proxy package
const IronProxy = "iron-proxy"

// Where iron-proxy is made and released, the one place every link to it and every download of it comes from
const (
	repository = "paradigmxyz/iron-proxy"
	Repository = "https://github.com/" + repository
	Releases   = Repository + "/releases"
)

// Signing key of iron-proxy's releases, pinned to the commit that published it
const signingKey = "https://raw.githubusercontent.com/" + repository + "/be5f255d0d9d10d8573bd65f480dd48a07772bf1/public-key.asc"

// Folder of the staged entry the release's checksums, signature and key are kept in
const provenance = ".provenance"

//go:embed lock.json
var lock []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Tools: []packages.Package{ironProxy(packages.Pins(lock)[IronProxy])}})
}

func ironProxy(pin packages.Pin) packages.Package {
	return packages.Package{
		Name: IronProxy, About: "Keeps your API keys out of Docker sandboxes", Feature: "Key proxy", Pin: pin, Optional: true,
		Gaps: map[string]string{"win32-x64": "this integration requires a Linux/macOS host (or WSL)", "win32-arm64": "this integration requires a Linux/macOS host (or WSL)",
			packages.Android: "upstream does not ship an Android binary"},
		Binary: map[string]string{"posix": "iron-proxy"},
		URLs: func(version, target string) ([]string, error) {
			platform, arch, ok := strings.Cut(strings.TrimSuffix(target, "-musl"), "-")
			if !ok || strings.Contains(arch, "-") {
				return nil, fmt.Errorf("There is no download of iron-proxy for %s.", target)
			}
			if arch == "x64" {
				arch = "amd64"
			}
			base := Releases + "/download/v" + version
			return []string{fmt.Sprintf("%s/iron-proxy_%s_%s_%s.tar.gz", base, version, platform, arch), base + "/checksums.txt", base + "/checksums.txt.asc",
				signingKey}, nil
		},
		Unpack: unpack,
		Stage:  stage,
	}
}

// Keeps a provenance file of the release beside the entry, extracts the archive itself
func unpack(b *packages.Build, archive string) error {
	name := filepath.Base(archive)
	for _, suffix := range []string{".txt", ".sig", ".pem", ".asc"} {
		if strings.HasSuffix(name, suffix) {
			dir := filepath.Join(b.Dir, provenance)
			if err := os.MkdirAll(dir, 0o777); err != nil {
				return err
			}
			return fsx.Copy(archive, filepath.Join(dir, name))
		}
	}
	if err := packages.Extract(archive, b.Dir); err != nil {
		return err
	}
	return packages.Flatten(b.Dir)
}

// Checks the staged binary, that the release's checksums cover the pinned archive and that their signature verifies
func stage(b *packages.Build) error {
	bin := filepath.Join(b.Dir, "iron-proxy")
	if info, err := os.Lstat(bin); err != nil || !info.Mode().IsRegular() {
		return packages.Failure(IronProxy, "The program in its archive is not a regular file.", "")
	}
	if err := os.Chmod(bin, 0o755); err != nil {
		return err
	}
	if len(b.Archives) == 0 {
		return fmt.Errorf("The lock file pins no archive of %s for %s.", IronProxy, b.Target)
	}
	archive := b.Archives[0]
	data, err := os.ReadFile(filepath.Join(b.Dir, provenance, "checksums.txt"))
	if err != nil {
		return err
	}
	expected, found := "", false
	for line := range strings.Lines(string(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))) {
		row := strings.Fields(line)
		if len(row) == 2 && strings.TrimLeft(row[1], "*") == path.Base(archive.URL) {
			expected, found = row[0], true
			break
		}
	}
	if !found || expected != archive.SHA256 {
		return packages.Failure(IronProxy, "The checksums of the release do not cover the pinned archive.", "")
	}
	return verify(b.Ctx, filepath.Join(b.Dir, provenance))
}

// Verifies the checksums' signature with the pinned key in a keyring of its own. Without gpg, or when the key does not import, the
// checksum of the archive alone stays enforced
func verify(ctx context.Context, dir string) error {
	gpg, err := exec.LookPath("gpg")
	if err != nil {
		log.Warn().Msg("gpg is not installed, so only the checksum of the iron-proxy archive is checked.")
		return nil
	}
	home, err := os.MkdirTemp("", "icebath-iron-signature-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	args := []string{"--homedir", home, "--batch", "--no-tty"}
	signature, key := filepath.Join(dir, "checksums.txt.asc"), filepath.Join(dir, "public-key.asc")
	if !fsx.IsFile(signature) || !fsx.IsFile(key) {
		return packages.Failure(IronProxy, "The pinned signature files are missing.", "")
	}
	code, err := gpgRun(ctx, gpg, append(args, "--import", key)...)
	if err != nil {
		return err
	}
	if code != 0 {
		log.Warn().Msg("The signing key of iron-proxy could not be imported, so only the checksum of its archive is checked.")
		return nil
	}
	if code, err = gpgRun(ctx, gpg, append(args, "--verify", signature, filepath.Join(dir, "checksums.txt"))...); err != nil {
		return err
	}
	if code != 0 {
		return packages.Failure(IronProxy, "Its GPG signature did not check out.", "")
	}
	return nil
}

// Runs gpg with no input and its output swallowed, a minute at most, answering its exit status
func gpgRun(ctx context.Context, gpg string, args ...string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := proc.Helper(ctx, nil, append([]string{gpg}, args...)...)
	_, err := cmd.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return 0, fmt.Errorf("`%s` did not finish within 60 seconds.", strings.Join(cmd.Args, " "))
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return proc.ExitCode(exit.ProcessState), nil
	}
	return 0, err
}
