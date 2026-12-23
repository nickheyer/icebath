package backup

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verdict summarizes backup integrity and signature verification results.
type Verdict struct {
	Manifest *Manifest
	Signer   Signer
	// Problems lists signature errors, checksum mismatches, missing/unlisted files, and failed database checks.
	Problems []string
}

// Whole reports whether the backup passed all integrity checks and has a valid signature.
func (v Verdict) Whole() bool {
	return len(v.Problems) == 0 && v.Signer >= Stranger
}

// Verify checks the backup signature, member SHA-256 digests, unlisted files, and SQLite/feature database health.
func (b *Backup) Verify(ctx context.Context, path string, progress Progress) (Verdict, error) {
	if progress == nil {
		progress = quiet
	}
	src, err := openSource(path)
	if err != nil {
		return Verdict{}, err
	}
	defer src.close()
	m, signer, err := b.read(src)
	if err != nil {
		return Verdict{}, err
	}
	v := Verdict{Manifest: m, Signer: signer}
	switch signer {
	case Unsigned:
		v.Problems = append(v.Problems, "The backup is not signed, so its origin and integrity cannot be verified.")
	case Forged:
		v.Problems = append(v.Problems, "The signature is invalid: the manifest changed after it was signed.")
	}
	scratch, err := b.scratch(m.Members)
	if err != nil {
		return v, err
	}
	defer os.RemoveAll(scratch)
	listed := map[string]bool{manifestName: true, signatureName: true}
	seen := map[string]bool{}
	for i, e := range m.Members {
		if err := ctx.Err(); err != nil {
			return v, err
		}
		if seen[e.Name] {
			v.Problems = append(v.Problems, "Backup manifest lists duplicate member "+Shown(e.Name)+".")
			continue
		}
		seen[e.Name] = true
		listed[e.Name] = true
		progress("", i, len(m.Members))
		if e.Database {
			progress("Checking database "+Shown(e.Name)+"...", -1, -1)
		}
		if problem := b.check(ctx, src, e, scratch); problem != "" {
			v.Problems = append(v.Problems, problem)
		}
	}
	progress("", len(m.Members), len(m.Members))
	for _, name := range src.names() {
		if !listed[name] {
			v.Problems = append(v.Problems, "Backup contains unlisted file "+Shown(name)+".")
		}
	}
	return v, nil
}

// scratchName matches verification scratch directories created by scratch, capturing the creating PID.
var scratchName = lazyRegexp(`^\.icebath-check-([0-9]+)-[0-9]+$`)

// scratchDisk checks free disk space for verification scratch folders (overridden in tests).
var scratchDisk = fsx.Disk

// scratch creates a temporary folder for extracting and verifying database members one at a time,
// which the caller must remove. It lives under icebath's own backups folder rather than the system temp
// directory, which is often a small in-memory filesystem where large databases would fail verification.
// Stale scratch directories from exited processes are removed first, and the volume must fit the largest database.
func (b *Backup) scratch(entries []Entry) (string, error) {
	dir := b.own()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	sweepLeft(dir, scratchName())
	var largest int64
	for _, e := range entries {
		if e.Database {
			largest = max(largest, e.Size)
		}
	}
	if free, _, ok := scratchDisk(dir); ok && largest > free {
		return "", fmt.Errorf("Checking the backup's databases requires %s of free space in %s (%s available). Free up space and try again.",
			strs.Size(float64(largest)), dir, strs.Size(float64(free)))
	}
	return os.MkdirTemp(dir, ".icebath-check-"+strconv.Itoa(os.Getpid())+"-")
}

// check verifies a member's SHA-256 checksum and, for databases, runs SQLite and feature checks on a temporary copy.
func (b *Backup) check(ctx context.Context, src source, e Entry, scratch string) string {
	return b.checkFor(ctx, src, e, "", scratch)
}

// checkFor verifies a member's path, SHA-256 checksum, and database health against targetProfile (or the archive profile when empty),
// and returns what is wrong with it as one line Shown makes safe to show, or "".
func (b *Backup) checkFor(ctx context.Context, src source, e Entry, targetProfile, scratch string) (problem string) {
	defer func() { problem = Shown(problem) }()
	if _, ok := b.livePath(e.Name); !ok {
		return e.Name + " has an invalid backup member path."
	}
	opened, err := src.member(e)
	if wrong, ok := errors.AsType[*missized](err); ok {
		return wrong.Error()
	}
	if err != nil {
		return e.Name + " is missing."
	}
	defer opened.Close()
	// Never read past the manifest size, since disk-space checks for verification and restore rely on it.
	r, over := bounded(opened, e)
	digest := sha256.New()
	var w io.Writer = digest
	var out *os.File
	if e.Database {
		out, err = os.CreateTemp(scratch, "check-*.db")
		if err != nil {
			return e.Name + " could not be extracted for verification: " + strs.Sentence(err.Error())
		}
		defer out.Close()
		w = io.MultiWriter(digest, out)
	}
	if _, err := io.Copy(w, r); err != nil {
		if out != nil {
			sqlitex.Remove(out.Name())
		}
		return e.Name + " is unreadable: " + strs.Sentence(err.Error())
	}
	if over() {
		if out != nil {
			sqlitex.Remove(out.Name())
		}
		return (&missized{name: e.Name}).Error()
	}
	if hexOf(digest) != e.Digest {
		return e.Name + " failed checksum verification."
	}
	if !e.Database {
		return ""
	}
	if err := out.Close(); err != nil {
		return e.Name + " could not be extracted for verification: " + strs.Sentence(err.Error())
	}
	defer sqlitex.Remove(out.Name())
	if found := b.vetFor(ctx, e, targetProfile, out.Name()); found != "" {
		return e.Name + ": " + found
	}
	return ""
}

// vet runs SQLite and feature Checker validation on the extracted database copy at path.
func (b *Backup) vet(ctx context.Context, e Entry, path string) string {
	return b.vetFor(ctx, e, "", path)
}

// vetFor runs SQLite and feature Checker validation on the extracted database copy at path against targetProfile.
func (b *Backup) vetFor(ctx context.Context, e Entry, targetProfile, path string) string {
	if err := sqlitex.Verify(ctx, path, 0); err != nil {
		return strs.Sentence(err.Error())
	}
	cfg, at := b.placedFor(e, targetProfile)
	for _, checker := range capable[Checker](&b.Registry) {
		if problem := checker.Check(ctx, cfg, at, path); problem != "" {
			return strs.Full(problem)
		}
	}
	return ""
}

// placed resolves the target profile Config and Kept descriptor for manifest entry e.
func (b *Backup) placed(e Entry) (*config.Config, Kept) {
	return b.placedFor(e, "")
}

// placedFor resolves the target profile Config and Kept descriptor for manifest entry e, using targetProfile when non-empty.
func (b *Backup) placedFor(e Entry, targetProfile string) (*config.Config, Kept) {
	at := Kept{Kind: kindOf(e.Kind), Database: e.Database, Title: e.Title}
	switch {
	case strings.HasPrefix(e.Name, sharedPart+"/"):
		at.Path, at.Shared = strings.TrimPrefix(e.Name, sharedPart+"/"), true
		return b.config, at
	case strings.HasPrefix(e.Name, profilesPart+"/"):
		name, rel, ok := strings.Cut(strings.TrimPrefix(e.Name, profilesPart+"/"), "/")
		at.Path = rel
		if targetProfile != "" && config.Named(targetProfile) {
			return b.config.In(targetProfile), at
		}
		if ok && config.Named(name) && b.config.Exists(name) {
			return b.config.In(name), at
		}
		return b.config, at
	}
	if place, ok := outsidePath(e.Name); ok {
		at.Path = place
	}
	return b.config, at
}

// livePath maps a backup member path to its local destination path, or false if invalid.
func (b *Backup) livePath(name string) (string, bool) {
	var dir, rel string
	switch {
	case strings.HasPrefix(name, sharedPart+"/"):
		dir, rel = b.root(), strings.TrimPrefix(name, sharedPart+"/")
	case strings.HasPrefix(name, profilesPart+"/"):
		profile, rest, ok := strings.Cut(strings.TrimPrefix(name, profilesPart+"/"), "/")
		if !ok || !config.Named(profile) {
			return "", false
		}
		dir, rel = b.config.ProfileDir(profile), rest
	default:
		return outsidePath(name)
	}
	local := filepath.FromSlash(rel)
	if rel == "" || rel == "." || !filepath.IsLocal(local) {
		return "", false
	}
	return filepath.Join(dir, local), true
}

// heldProfiles returns sorted unique profile names referenced in m.Members.
func heldProfiles(m *Manifest) []string {
	var out []string
	for _, e := range m.Members {
		if rest, ok := strings.CutPrefix(e.Name, profilesPart+"/"); ok {
			if name, _, hasRest := strings.Cut(rest, "/"); hasRest && config.Named(name) && !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	return out
}

// problems joins a list of problem sentences with spaces.
func problems(found []string) string {
	return strings.Join(found, " ")
}

// snapshotDir returns the directory for snapshot id if valid and containing a manifest, or "".
func (b *Backup) snapshotDir(id string) string {
	if id == "" || !filepath.IsLocal(id) || strings.ContainsAny(id, `/\`) || strings.HasPrefix(id, ".") {
		return ""
	}
	dir := filepath.Join(b.SnapshotFolder(), id)
	if _, err := os.Stat(filepath.Join(dir, manifestName)); err != nil {
		return ""
	}
	return dir
}
