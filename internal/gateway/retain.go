package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mediacache"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// nativeInputs names the subfolder of the documents cache that keeps inbound attachments by their bytes, as <sha256>/<name>, until the
// messages carrying them have run. The media cache sweep skips it, and the session store names the same folder when it retires the
// inputs of a deleted session.
const nativeInputs = "native-inputs"

// retainedAge is how long a retained input of a message that already ran stays, whatever the transcript says; the age cleanup of the
// media cache bounds the staged download the same way.
const retainedAge = 24 * time.Hour

// Retained is a copy of an inbound attachment kept by its bytes in the profile's retained inputs folder.
type Retained struct {
	// Path is <folder>/<SHA256>/<name>, SHA256 the hex digest of the bytes, and Size their count.
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Object returns the reference as the admission ledger records it in a message's media list.
func (r Retained) Object() *jsonx.Object {
	return jsonx.NewObject("path", r.Path, "sha256", r.SHA256, "size", r.Size)
}

// retainedRoot returns the retained inputs folder of cfg's profile, resolved as the session store resolves it.
func retainedRoot(cfg *config.Config) string {
	return fsx.Resolved(filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(mediacache.Documents), nativeInputs))
}

// retain copies each downloaded attachment into the retained inputs folder and returns the files naming the copies, the references the
// session records with the message, and a release that ends the lease which keeps the sweep from collecting a copy before the session
// holds it. A file that cannot be copied keeps its download path and no reference, so the message still goes through.
func (g *Gateway) retain(link *Link, files []File) ([]File, []Retained, func()) {
	if len(files) == 0 {
		return files, nil, func() {}
	}
	root := retainedRoot(link.Config)
	out := make([]File, len(files))
	copy(out, files)
	var kept []Retained
	for i, file := range out {
		if file.Path == "" {
			continue
		}
		reference, err := capture(root, file.Path, g.lease, g.unlease)
		if err != nil {
			link.Log().Warn().Str("file", filepath.Base(file.Path)).Err(err).Msg("Failed to retain an attachment; the message names its download")
			continue
		}
		out[i].Path = reference.Path
		kept = append(kept, reference)
	}
	return out, kept, func() {
		for _, reference := range kept {
			g.unlease(reference.Path)
		}
	}
}

// leases counts the messages not yet handed to their sessions that hold each retained copy. Its own lock, apart from the gateway's,
// makes the sweep's check and removal of a copy one step against a capture leasing it, without stalling anything else on file I/O.
type leases struct {
	mu   sync.Mutex
	held map[string]int
}

// lease keeps the sweep from removing the retained copy at path until unlease, for a message the session does not hold yet.
func (g *Gateway) lease(path string) {
	l := &g.retaining
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held == nil {
		l.held = map[string]int{}
	}
	l.held[path]++
}

// unlease ends one lease on the retained copy at path.
func (g *Gateway) unlease(path string) {
	l := &g.retaining
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[path]--; l.held[path] <= 0 {
		delete(l.held, path)
	}
}

// removeUnleased removes the retained copy at path, and its digest folder once empty, unless a message still leases it, reporting
// whether it removed the copy.
func (g *Gateway) removeUnleased(path string) bool {
	l := &g.retaining
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[path] > 0 || os.Remove(path) != nil {
		return false
	}
	os.Remove(filepath.Dir(path))
	return true
}

// errChanged reports a retained copy whose bytes no longer match the digest it is filed under.
var errChanged = errors.New("A retained attachment changed on disk, so it was not reused.")

// capture copies the regular file at path into root as <sha256>/<name>, fsynced, and returns its reference, leased through lease
// before anything is filed so a sweep running at the same time never removes it. Bytes already retained under the same name are reused
// after their size and digest check out, and their age starts over. A failure leaves no lease behind.
func capture(root, path string, lease, unlease func(path string)) (reference Retained, err error) {
	info, err := os.Lstat(path)
	switch {
	case err != nil:
		return Retained{}, err
	case !info.Mode().IsRegular():
		return Retained{}, fmt.Errorf("%s is not a regular file.", filepath.Base(path))
	}
	source, err := os.Open(path)
	if err != nil {
		return Retained{}, err
	}
	defer source.Close()
	if err := fsx.MakeUserDir(root, 0o700); err != nil {
		return Retained{}, err
	}
	temporary, err := os.CreateTemp(root, ".capture-*")
	if err != nil {
		return Retained{}, err
	}
	staged := temporary.Name()
	defer os.Remove(staged)
	digest := sha256.New()
	size, err := io.Copy(io.MultiWriter(temporary, digest), source)
	if err == nil {
		err = temporary.Sync()
	}
	if closed := temporary.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return Retained{}, err
	}
	sum := hex.EncodeToString(digest.Sum(nil))
	folder := filepath.Join(root, sum)
	reference = Retained{Path: filepath.Join(folder, filepath.Base(path)), SHA256: sum, Size: size}
	leased := reference.Path
	lease(leased)
	defer func() {
		if err != nil {
			unlease(leased)
		}
	}()
	if err := fsx.MakeUserDir(folder, 0o700); err != nil {
		return Retained{}, err
	}
	if info, err := os.Lstat(reference.Path); err == nil {
		if !info.Mode().IsRegular() || info.Size() != size {
			return Retained{}, errChanged
		}
		if held, err := fsx.Digest(reference.Path); err != nil || held != sum {
			return Retained{}, errChanged
		}
		now := time.Now()
		return reference, os.Chtimes(reference.Path, now, now)
	}
	if err := os.Rename(staged, reference.Path); err != nil {
		return Retained{}, err
	}
	syncDir(folder)
	syncDir(root)
	return reference, nil
}

// syncDir flushes a folder's entries to disk where the system allows it, so a rename into it survives a crash.
func syncDir(path string) {
	if dir, err := os.Open(path); err == nil {
		_ = dir.Sync()
		dir.Close()
	}
}

// unretain collects retained inputs nothing needs any more in cfg's profile and returns how many it removed: those of messages that
// already ran and that no waiting message or transcript names, those older than retainedAge whatever the transcript says, and those
// of deleted sessions once nothing holds them. A copy a message not yet handed over still leases is never removed.
func (g *Gateway) unretain(ctx context.Context, cfg *config.Config) int {
	root := retainedRoot(cfg)
	if !fsx.IsDir(root) {
		return 0
	}
	store, err := g.sessions.Of(cfg)
	if err != nil {
		return 0
	}
	ledger := store.Ledger()
	settled, err := ledger.SettledMedia(ctx)
	if err != nil {
		return 0
	}
	cutoff := time.Now().Add(-retainedAge)
	var current, stale []*jsonx.Object
	for _, media := range settled {
		for _, reference := range media {
			path, ok := ownReference(reference, root)
			if !ok {
				continue
			}
			if info, err := os.Lstat(path); err == nil && info.ModTime().Before(cutoff) {
				stale = append(stale, reference)
			} else if err == nil {
				current = append(current, reference)
			}
		}
	}
	removed := g.collect(ctx, ledger, current, root, true) + g.collect(ctx, ledger, stale, root, false)
	// The inputs of deleted sessions wait as retirement candidates until no live row or transcript holds them; a candidate whose file
	// is gone is done.
	candidates, err := ledger.RetiredCandidates(ctx, authority.CandidateMedia)
	if err != nil {
		return removed
	}
	var retired []*jsonx.Object
	for _, candidate := range candidates {
		if reference, ok := candidate.Value.(*jsonx.Object); ok {
			if _, ok := ownReference(reference, root); ok {
				retired = append(retired, reference)
			}
		}
	}
	removed += g.collect(ctx, ledger, retired, root, true)
	var done []string
	for _, candidate := range candidates {
		if reference, ok := candidate.Value.(*jsonx.Object); ok {
			if path, ok := ownReference(reference, root); ok && !fsx.Lexists(path) {
				done = append(done, candidate.Key)
			}
		}
	}
	if len(done) > 0 {
		if err := ledger.DropRetiredCandidates(ctx, done); err != nil {
			log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("Failed to clear collected retired inputs")
		}
	}
	return removed
}

// ownReference returns the path of a reference to a retained input directly under root, filed under the digest it names, or false for
// anything else, which the sweep never touches.
func ownReference(reference *jsonx.Object, root string) (string, bool) {
	path, _ := reference.Value("path").(string)
	sum, _ := reference.Value("sha256").(string)
	if path == "" || sum == "" || !filepath.IsAbs(path) {
		return "", false
	}
	folder := filepath.Dir(path)
	if filepath.Base(folder) != sum || filepath.Dir(folder) != root {
		return "", false
	}
	return path, true
}

// collect removes the references the ledger finds held by nothing: no waiting message and, with retain, no transcript that names
// them. A file a lease keeps, or that is the same file as one still held (a hard link), stays. It returns how many it removed.
func (g *Gateway) collect(ctx context.Context, ledger authority.Admissions, refs []*jsonx.Object, root string, retain bool) int {
	if len(refs) == 0 {
		return 0
	}
	var after int64
	if retain {
		last, seen, err := ledger.HistoryMentions(ctx, refs)
		if err != nil {
			return 0
		}
		after = last
		refs = slices.DeleteFunc(slices.Clone(refs), func(reference *jsonx.Object) bool {
			path, _ := reference.Value("path").(string)
			return seen[path]
		})
		if len(refs) == 0 {
			return 0
		}
	}
	found, err := ledger.UnheldMedia(ctx, refs, after, retain, root)
	if err != nil {
		return 0
	}
	var held []os.FileInfo
	for path := range found.Held {
		if info, err := os.Lstat(path); err == nil {
			held = append(held, info)
		}
	}
	removed := 0
	for _, reference := range found.Candidates {
		path, ok := ownReference(reference, root)
		if !ok || found.Held[path] {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || slices.ContainsFunc(held, func(kept os.FileInfo) bool { return os.SameFile(kept, info) }) {
			continue
		}
		if g.removeUnleased(path) {
			removed++
		}
	}
	return removed
}

// retained retains the downloaded attachments of a message (retain) and returns the files naming the copies, heard keyed by those
// paths, the references for the session, and the release to call once the session holds the message.
func (g *Gateway) retained(link *Link, files []File, heard map[string]hearing) ([]File, map[string]hearing, []Retained, func()) {
	kept, media, release := g.retain(link, files)
	if len(heard) == 0 {
		return kept, heard, media, release
	}
	moved := make(map[string]hearing, len(heard))
	for i, file := range files {
		if made, ok := heard[file.Path]; ok {
			moved[kept[i].Path] = made
		}
	}
	return kept, moved, media, release
}
