package update

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// checksumsLimit is the maximum byte size for release checksum and signature files.
const checksumsLimit = 1 << 20

// fetchRelease downloads, verifies, and unpacks the release binary for this OS and architecture into the staged path.
func (r *run) fetchRelease(ctx context.Context) (string, error) {
	p, b := r.plan, r.plan.Build
	rel := p.Target.release
	name := install.Archive(rel.Tag, b.OS, b.Arch)
	archive, ok := rel.asset(name)
	if !ok {
		return "", fmt.Errorf("Release %s has no build for %s/%s (%s).", rel.Tag, b.OS, b.Arch, name)
	}
	sums, ok := rel.asset(install.Checksums)
	if !ok {
		return "", fmt.Errorf("Release %s is missing %s, so files cannot be verified.", rel.Tag, install.Checksums)
	}
	repo, err := parseRepo(p.Repository)
	if err != nil {
		return "", err
	}
	gh := newGithub(repo, httpx.Env(r.u.config.Getenv))
	body, err := gh.get(ctx, sums.URL, false, checksumsLimit)
	if err != nil {
		return "", err
	}
	if install.Keyed() {
		signature, ok := rel.asset(install.Checksums + install.SignatureSuffix)
		if !ok {
			return "", fmt.Errorf("Release %s is unsigned and was rejected. No changes were made.", rel.Tag)
		}
		sig, err := gh.get(ctx, signature.URL, false, checksumsLimit)
		if err != nil {
			return "", err
		}
		if err := install.Verify("release "+rel.Tag, body, sig, rel.Published); err != nil {
			return "", fmt.Errorf("%v No changes were made.", err)
		}
		r.step("signature", true, "Verified "+rel.Tag+" checksum signature.")
	} else {
		r.step("signature", true, install.Checked())
	}
	sum := install.ChecksumOf(body, name)
	if sum == "" {
		return "", fmt.Errorf("Checksums for %s do not include %s.", rel.Tag, name)
	}
	if published := archive.sha256(); published != "" && published != sum {
		return "", fmt.Errorf("Checksum for %s in %s does not match GitHub's digest.", name, rel.Tag)
	}
	work, err := os.MkdirTemp("", "icebath-update-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	dest := filepath.Join(work, name)
	r.say(fmt.Sprintf("Downloading %s (%s)...", name, strs.Size(float64(archive.Size))))
	last := time.Time{}
	progress := func(done, total int64, _ []packages.Coverage) error {
		if time.Since(last) >= time.Second && total > 0 {
			last = time.Now()
			r.status(fmt.Sprintf("Downloading %s: %s of %s", name, strs.Size(float64(done)), strs.Size(float64(total))))
		}
		return nil
	}
	download := r.u.packages.Download(httpx.Env(r.u.config.Getenv), []packages.Source{{URL: archive.URL, Dest: dest, SHA256: sum}})
	if _, err := download.Run(ctx, progress); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if packages.IsDownload(err, packages.HashMismatch) {
			return "", fmt.Errorf("Downloaded %s failed checksum verification. No changes were made.", name)
		}
		return "", fmt.Errorf("Failed to download %s: %w", name, err)
	}
	r.step("download", true, "Downloaded "+name+", sha256 "+sum+".")
	program, err := install.Unpack(dest, work, b.OS)
	if err != nil {
		return "", err
	}
	built, err := install.Read(program)
	if err != nil {
		return "", err
	}
	if err := matches(built, b, rel); err != nil {
		return "", err
	}
	staged := install.Staged(p.Install.Program)
	if err := moveFile(program, staged); err != nil {
		return "", fmt.Errorf("Failed to stage new binary beside %s: %w", p.Install.Program, err)
	}
	return staged, nil
}

// matches verifies that the unpacked binary matches the release version, commit, and host platform.
func matches(built, running install.Build, rel *release) error {
	switch {
	case built.Version != rel.Tag:
		return fmt.Errorf("Binary from %s reports unexpected version %s.", rel.Tag, built.Version)
	case built.Commit != "" && rel.Commit != "" && built.Commit != rel.Commit:
		return fmt.Errorf("Binary for %s was built from commit %s instead of the tag commit.", rel.Tag, built.Commit)
	case built.OS != running.OS || built.Arch != running.Arch:
		return fmt.Errorf("Binary for %s targets %s/%s instead of %s/%s.", rel.Tag, built.OS, built.Arch,
			running.OS, running.Arch)
	}
	return nil
}

// moveFile moves from to to via rename, falling back to copy across filesystems.
func moveFile(from, to string) error {
	if err := os.Rename(from, to); err == nil {
		return nil
	}
	if err := fsx.Copy(from, to); err != nil {
		os.Remove(to)
		return err
	}
	return os.Remove(from)
}
