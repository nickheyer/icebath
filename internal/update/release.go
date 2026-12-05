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

// Most bytes of the checksums of a release and of their signature
const checksumsLimit = 1 << 20

// fetchRelease downloads the plan's release program for this OS and architecture into the staged file beside the program. Its checksums
// are checked against their signature when this build has a key, and its archive against the checksum and the digest GitHub publishes,
// which must agree. The program unpacked from it is checked by its own build info, which must give the release, this OS and architecture.
func (r *run) fetchRelease(ctx context.Context) (string, error) {
	p, b := r.plan, r.plan.Build
	rel := p.Target.release
	name := install.Archive(rel.Tag, b.OS, b.Arch)
	archive, ok := rel.asset(name)
	if !ok {
		return "", fmt.Errorf("The release %s has no build for %s/%s (%s), so this icebath can't take it.", rel.Tag, b.OS, b.Arch, name)
	}
	sums, ok := rel.asset(install.Checksums)
	if !ok {
		return "", fmt.Errorf("The release %s has no %s, so its files can't be verified and it was not installed.", rel.Tag, install.Checksums)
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
			return "", fmt.Errorf("The release %s is not signed, so it was not taken. Nothing changed.", rel.Tag)
		}
		sig, err := gh.get(ctx, signature.URL, false, checksumsLimit)
		if err != nil {
			return "", err
		}
		if err := install.Verify("the release "+rel.Tag, body, sig, rel.Published); err != nil {
			return "", fmt.Errorf("%v Nothing changed.", err)
		}
		r.step("signature", true, "The "+rel.Tag+" checksums are signed with a key trusted by this build.")
	} else {
		r.step("signature", true, install.Checked())
	}
	sum := install.ChecksumOf(body, name)
	if sum == "" {
		return "", fmt.Errorf("The checksums for %s do not include %s, so it was not installed.", rel.Tag, name)
	}
	if published := archive.sha256(); published != "" && published != sum {
		return "", fmt.Errorf("The checksum for %s in %s does not match GitHub's published digest, so it was not installed.", name, rel.Tag)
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
			return "", fmt.Errorf("The downloaded %s does not match its checksum, so it was not installed. Nothing changed.", name)
		}
		return "", fmt.Errorf("%s could not be downloaded: %w", name, err)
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
		return "", fmt.Errorf("The new program could not be put beside %s: %w", p.Install.Program, err)
	}
	return staged, nil
}

// Why the program built for a release is not the one an update of the running build takes, nil when it is
func matches(built, running install.Build, rel *release) error {
	switch {
	case built.Version != rel.Tag:
		return fmt.Errorf("The program from %s reports the version %s, so it was not installed.", rel.Tag, built.Version)
	case built.Commit != "" && rel.Commit != "" && built.Commit != rel.Commit:
		return fmt.Errorf("The %s program was built from %s, not from its tag's commit, so it was not installed.", rel.Tag, built.Commit)
	case built.OS != running.OS || built.Arch != running.Arch:
		return fmt.Errorf("The %s program is built for %s/%s, not for %s/%s, so it was not installed.", rel.Tag, built.OS, built.Arch,
			running.OS, running.Arch)
	}
	return nil
}

// Moves a file into place by a rename, otherwise by a copy where the two folders are on different disks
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
