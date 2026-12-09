package backup

import (
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a verification of a backup found
type Verdict struct {
	Manifest *Manifest
	Signer   Signer
	// What is wrong with it, each a sentence: members whose bytes are not those the manifest names, members missing or not listed, and
	// databases that fail their check
	Problems []string
}

// Whether the backup holds what its manifest says, signed by a key whose signature holds
func (v Verdict) Whole() bool {
	return len(v.Problems) == 0 && v.Signer >= Stranger
}

// Verifies the backup at the path, an archive or the folder of a snapshot: who signed it, every member against its digest, and every
// database against SQLite's check and its feature's own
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
		v.Problems = append(v.Problems, "It is not signed, so nothing tells it is as it was made.")
	case Forged:
		v.Problems = append(v.Problems, "Its signature is invalid. Its manifest changed after signing.")
	}
	scratch, err := os.MkdirTemp("", "icebath-verify-")
	if err != nil {
		return v, err
	}
	defer os.RemoveAll(scratch)
	listed := map[string]bool{manifestName: true, signatureName: true}
	for i, e := range m.Members {
		if err := ctx.Err(); err != nil {
			return v, err
		}
		listed[e.Name] = true
		progress("", i, len(m.Members))
		if e.Database {
			progress("Checking the database "+e.Name+"...", -1, -1)
		}
		if problem := b.check(ctx, src, e, scratch); problem != "" {
			v.Problems = append(v.Problems, problem)
		}
	}
	progress("", len(m.Members), len(m.Members))
	for _, name := range src.names() {
		if !listed[name] {
			v.Problems = append(v.Problems, "It holds "+name+", which its manifest does not list.")
		}
	}
	return v, nil
}

// Why a member of a backup is not what its manifest says, empty when it is: its digest, and for a database SQLite's check and its
// feature's own of a copy taken out to scratch
func (b *Backup) check(ctx context.Context, src source, e Entry, scratch string) string {
	r, err := src.open(e.Name)
	if err != nil {
		return e.Name + " is missing from it."
	}
	defer r.Close()
	digest := sha256.New()
	var w io.Writer = digest
	var out *os.File
	if e.Database {
		out, err = os.CreateTemp(scratch, "check-*.db")
		if err != nil {
			return e.Name + " could not be taken out to be checked: " + strs.Sentence(err.Error())
		}
		defer out.Close()
		w = io.MultiWriter(digest, out)
	}
	if _, err := io.Copy(w, r); err != nil {
		return e.Name + " is not fully readable: " + strs.Sentence(err.Error())
	}
	if hexOf(digest) != e.Digest {
		return e.Name + " was modified after the backup was taken."
	}
	if !e.Database {
		return ""
	}
	if err := out.Close(); err != nil {
		return e.Name + " could not be taken out to be checked: " + strs.Sentence(err.Error())
	}
	defer sqlitex.Remove(out.Name())
	if problem := b.vet(ctx, e, out.Name()); problem != "" {
		return e.Name + ": " + problem
	}
	return ""
}

// Why the copy at the path of the database of the member can't be used, empty when it can: SQLite's check, then the check of the feature
// that keeps it
func (b *Backup) vet(ctx context.Context, e Entry, path string) string {
	if err := sqlitex.Verify(ctx, path, 0); err != nil {
		return strs.Sentence(err.Error())
	}
	cfg, at := b.placed(e)
	for _, checker := range capable[Checker](&b.Registry) {
		if problem := checker.Check(ctx, cfg, at, path); problem != "" {
			return strs.Full(problem)
		}
	}
	return ""
}

// The settings of the profile a member of a backup belongs to, the profile in use for one every profile shares or one outside, and the
// member as its feature names what it keeps
func (b *Backup) placed(e Entry) (*config.Config, Kept) {
	at := Kept{Kind: kindOf(e.Kind), Database: e.Database, Title: e.Title}
	switch {
	case strings.HasPrefix(e.Name, sharedPart+"/"):
		at.Path, at.Shared = strings.TrimPrefix(e.Name, sharedPart+"/"), true
		return b.config, at
	case strings.HasPrefix(e.Name, profilesPart+"/"):
		name, rel, _ := strings.Cut(strings.TrimPrefix(e.Name, profilesPart+"/"), "/")
		at.Path = rel
		if b.config.Exists(name) {
			return b.config.In(name), at
		}
		return b.config, at
	}
	if place, ok := outsidePath(e.Name); ok {
		at.Path = place
	}
	return b.config, at
}

// Where the member of the name lies on this computer: below the folder every profile shares, below the folder of its profile, or in its
// place outside icebath's folder. False for a name of no part, and for one that leads out of its part
func (b *Backup) livePath(name string) (string, bool) {
	var dir, rel string
	switch {
	case strings.HasPrefix(name, sharedPart+"/"):
		dir, rel = b.root(), strings.TrimPrefix(name, sharedPart+"/")
	case strings.HasPrefix(name, profilesPart+"/"):
		profile, rest, ok := strings.Cut(strings.TrimPrefix(name, profilesPart+"/"), "/")
		if !ok || profile == "" {
			return "", false
		}
		dir, rel = b.config.ProfileDir(profile), rest
	default:
		return outsidePath(name)
	}
	local := filepath.FromSlash(rel)
	if rel == "" || !filepath.IsLocal(local) {
		return "", false
	}
	return filepath.Join(dir, local), true
}

// heldProfiles returns the profiles with folders in a backup, from its members' names.
func heldProfiles(m *Manifest) []string {
	var out []string
	for _, e := range m.Members {
		if rest, ok := strings.CutPrefix(e.Name, profilesPart+"/"); ok {
			if name, _, _ := strings.Cut(rest, "/"); name != "" && !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	return out
}

// problems returns every problem in the list as one text.
func problems(found []string) string {
	return strings.Join(found, " ")
}

// Folder of the snapshot of the id, empty for an id that names none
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
