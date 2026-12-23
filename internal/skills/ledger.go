package skills

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/skills/snapshots"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// blobGrace is how long unreferenced blobs are retained before garbage collection to protect in-flight writes.
const blobGrace = time.Hour

// lowWater is the target fraction of the ledger size limit when trimming oversized logs.
const lowWater = 0.8

// Item records a file path and its content-addressed blob SHA-256 digest.
type Item struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// LogEntry records a single skill modification event in the ledger.
type LogEntry struct {
	ID       string         `json:"id"`
	TS       string         `json:"ts"`
	Actor    string         `json:"actor"`
	Action   string         `json:"action"`
	Skill    string         `json:"skill"`
	Evidence map[string]any `json:"evidence"`
	Before   []Item         `json:"before"`
	After    []Item         `json:"after"`
}

// Wording provides active and passive verb phrases for a skill action (e.g. "created", "rewritten").
type Wording struct {
	Did, Done string
}

// Worded returns the human-readable verb phrases for a skill ledger action and whether it is a recognized ledger action.
func Worded(action string) (Wording, bool) {
	switch action {
	case "create":
		return Wording{"created", "created"}, true
	case "edit":
		return Wording{"rewrote", "rewritten"}, true
	case "patch":
		return Wording{"patched", "patched"}, true
	case "write_file":
		return Wording{"wrote a file in", "written"}, true
	case "remove_file":
		return Wording{"removed a file from", "removed"}, true
	case "delete", "archive":
		return Wording{"archived", "archived"}, true
	case "restore":
		return Wording{"restored", "restored"}, true
	case "purge":
		return Wording{"permanently deleted", "permanently deleted"}, true
	case "rollback":
		return Wording{"rolled back", "rolled back"}, true
	case "pre-rollback":
		return Wording{"saved before rolling back", "saved before rollback"}, true
	case "install":
		return Wording{"installed", "installed"}, true
	case "uninstall":
		return Wording{"uninstalled", "uninstalled"}, true
	case "update":
		return Wording{"updated", "updated"}, true
	}
	spaced := strings.ReplaceAll(action, "_", " ")
	return Wording{Did: spaced, Done: spaced}, false
}

// change captures before/after state and metadata for a ledger entry.
type change struct {
	before   []Item
	captured bool
	// Directory snapshotted as the before state when it was not captured, and the package root a removal is completed under.
	beforeRoot string
	after      string
	actor      string
	evidence   map[string]any
}

// LogPath returns the path to the profile's skill ledger JSONL file.
func (s *Scope) LogPath() string {
	return filepath.Join(s.Dir(), ledgerRecord)
}

// BlobDir returns the directory storing content-addressed ledger blobs.
func (s *Scope) BlobDir() string {
	return filepath.Join(s.Home(), ".curator_backups", "blobs")
}

// logLock acquires the lock record file lock and then the ledger lock in a consistent order so ledger writes stay synchronized
// with locked-skill seal checks. Releasing posts the updated ledger to the seal.
func (s *Scope) logLock(ctx context.Context) (context.Context, func(), error) {
	ctx, done, err := s.Writing(ctx)
	if err != nil {
		return ctx, nil, err
	}
	ctx, release, err := hold(ctx, filepath.Join(s.Dir(), locksFolder, "ledger.lock"))
	if err != nil {
		done(s.LogPath())
		return ctx, nil, err
	}
	return ctx, func() {
		release()
		done(s.LogPath())
	}, nil
}

// logging reports whether skill ledger recording is enabled.
func (s *Scope) logging() bool {
	return s.Config.GetBool(skillsconfig.Ledger)
}

// blobs stages content-addressed blob files as one batch. A blob reaches its name only whole, so a blob file that exists is trusted
// without reading it, and the ledger names blobs only after commit put them on the disk.
type blobs struct {
	dir    string
	batch  *fsx.Batch
	staged map[string]bool
}

// blobs starts a batch of blobs for the ledger of s. The batch writes under the profile folder, so the blob folder made on the way is
// on the disk with the blobs.
func (s *Scope) blobs() *blobs {
	return &blobs{dir: s.BlobDir(), batch: fsx.NewBatch(s.Home()), staged: map[string]bool{}}
}

// store stages data as a blob unless that blob exists or is staged already, and returns its SHA-256 hex digest.
func (b *blobs) store(data []byte) (string, error) {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	dest := filepath.Join(b.dir, digest)
	if b.staged[digest] || fsx.Exists(dest) {
		return digest, nil
	}
	if err := b.batch.Write(dest, data, 0o644); err != nil {
		return "", err
	}
	b.staged[digest] = true
	return digest, nil
}

// commit puts every staged blob on the disk in one step. A commit that fails leaves none of the staged blobs under its name.
func (b *blobs) commit(ctx context.Context) error {
	return b.batch.Commit(ctx)
}

// drop removes every staged blob that never reached its name.
func (b *blobs) drop() {
	b.batch.Drop("")
}

// Blob returns the contents of a blob by digest, or false if invalid or missing.
func (s *Scope) Blob(digest string) ([]byte, bool) {
	if digest == "" || strings.Trim(digest, "0123456789abcdef") != "" {
		return nil, false
	}
	data, err := os.ReadFile(filepath.Join(s.BlobDir(), digest))
	return data, err == nil
}

// logFiles returns regular file paths under root, skipping transient subdirectories.
func logFiles(root string) []string {
	var out []string
	transient := snapshots.Transient()
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case d.IsDir() && p != root && transient[d.Name()]:
			return filepath.SkipDir
		case !d.IsDir() && fsx.IsFile(p):
			out = append(out, p)
		}
		return nil
	})
	return out
}

// snapshot stages all regular files under root as blobs in b and returns their Item descriptors, which hold once b is committed.
func (s *Scope) snapshot(b *blobs, root string) ([]Item, error) {
	if root == "" {
		return []Item{}, nil
	}
	root = filepath.Clean(root)
	var paths []string
	if info, err := os.Stat(root); err == nil {
		if info.Mode().IsRegular() {
			paths = []string{root}
		} else if info.IsDir() {
			paths = logFiles(root)
		}
	}
	items := []Item{}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		digest, err := b.store(data)
		if err != nil {
			return nil, err
		}
		items = append(items, Item{Path: p, SHA256: digest})
	}
	return items, nil
}

// changed filters before and after item lists to files with differing contents or presence.
func changed(before, after []Item) ([]Item, []Item) {
	was, is := map[string]string{}, map[string]string{}
	for _, item := range before {
		was[item.Path] = item.SHA256
	}
	for _, item := range after {
		is[item.Path] = item.SHA256
	}
	keep := func(items []Item) []Item {
		out := []Item{}
		for _, item := range items {
			if sha, ok := was[item.Path]; !ok || is[item.Path] != sha {
				out = append(out, item)
			}
		}
		return out
	}
	return keep(before), keep(after)
}

// capture snapshots root before a change if logging is enabled, logging a warning on failure. Its blobs are on the disk before it
// returns, so the change that follows never outlives the only copy of what it replaced.
func (s *Scope) capture(root, skill string) []Item {
	if !s.logging() {
		return nil
	}
	b := s.blobs()
	items, err := s.snapshot(b, root)
	if err != nil {
		b.drop()
	} else {
		err = b.commit(context.Background())
	}
	if err != nil {
		log.Warn().Str("skill", skill).AnErr("err", err).
			Msg("skills: failed to capture pre-change snapshot, proceeding anyway")
		return nil
	}
	return items
}

// log records a skill change entry after the operation, logging a warning on failure.
func (s *Scope) log(ctx context.Context, action, skill string, c change) string {
	if !s.logging() {
		return ""
	}
	id, err := s.record(ctx, action, skill, c)
	if err != nil {
		log.Warn().Str("skill", skill).Str("action", action).AnErr("err", err).
			Msg("skills: failed to write change to ledger")
	}
	return id
}

// record writes the ledger entry for a change. The entry names its blobs, so every blob it stages is on the disk before the entry is
// written, and a crash in between leaves blobs no entry names, which blob collection removes.
func (s *Scope) record(ctx context.Context, action, skill string, c change) (string, error) {
	b := s.blobs()
	before := c.before
	var err error
	if !c.captured {
		before, err = s.snapshot(b, c.beforeRoot)
	}
	if err != nil {
		b.drop()
		return "", err
	}
	if packageAction(action) {
		root := c.beforeRoot
		if parents := skillParents(before); root == "" && len(parents) > 0 {
			root = parents[0]
		}
		before = s.fill(b, root, before, skill)
	}
	after, err := s.snapshot(b, c.after)
	if err != nil {
		b.drop()
		return "", err
	}
	if err := b.commit(ctx); err != nil {
		return "", err
	}
	return s.write(ctx, action, skill, before, after, c.actor, c.evidence)
}

// write appends a ledger entry and trims the log if it exceeds the configured byte limit.
func (s *Scope) write(ctx context.Context, action, skill string, before, after []Item, who string, evidence map[string]any) (string, error) {
	if before == nil {
		before = []Item{}
	}
	if after == nil {
		after = []Item{}
	}
	if action != "pre-rollback" {
		before, after = changed(before, after)
	}
	if who != ActorAgent && who != ActorCurator && who != ActorUser {
		who = actor(ctx)
	}
	if evidence == nil {
		evidence = map[string]any{}
	}
	entry := LogEntry{ID: strs.Random(6), TS: now(), Actor: who, Action: action, Skill: skill, Evidence: evidence, Before: before, After: after}
	line, err := json.Marshal(entry)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(s.Dir(), 0o755); err != nil {
		return "", err
	}
	locked, release, err := s.logLock(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	// A line a process died partway through writing is closed off first, so this entry is read on its own.
	f, err := fsx.OpenRecords(s.LogPath(), 0o644, '\n')
	if err != nil {
		return "", err
	}
	_, err = f.Write(append(line, '\n'))
	if err := errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	if limit := int64(s.Config.GetInt(skillsconfig.LedgerMaxBytes)); limit > 0 {
		if err := s.bound(locked, limit); err != nil {
			log.Warn().AnErr("err", err).Msg("skills: failed to trim ledger to size limit")
		}
	}
	return entry.ID, nil
}

// bound compacts unchanged items and trims old entries until the ledger is within limit.
func (s *Scope) bound(ctx context.Context, limit int64) error {
	info, err := os.Stat(s.LogPath())
	if err != nil || info.Size() <= limit {
		return err
	}
	_, _, size, err := s.Compact(ctx)
	if err != nil {
		return err
	}
	if size <= int(float64(limit)*lowWater) {
		return nil
	}
	dropped, err := s.trim(ctx, int64(float64(limit)*lowWater))
	if err != nil || dropped == 0 {
		return err
	}
	_, _, err = s.Collect(ctx)
	return err
}

// errLedgerText means the ledger file holds bytes that are not UTF-8, so no entry in it can be trusted or rewritten.
var errLedgerText = errors.New("The skill history file is not valid UTF-8 text, so it was left untouched.")

// logLines reads all lines from the ledger file, returning nil if it does not exist and errLedgerText if it is not UTF-8.
func (s *Scope) logLines() ([]string, error) {
	data, err := os.ReadFile(s.LogPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) {
		return nil, errLedgerText
	}
	var out []string
	scanner := bufio.NewScanner(bytes.NewReader(bytes.TrimPrefix(data, []byte("\uFEFF"))))
	scanner.Buffer(nil, 64<<20)
	for scanner.Scan() {
		out = append(out, scanner.Text())
	}
	return out, scanner.Err()
}

// rewrite atomically replaces the ledger file with lines and returns the new byte size.
func (s *Scope) rewrite(lines []string) (int, error) {
	data := ""
	if len(lines) > 0 {
		data = strings.Join(lines, "\n") + "\n"
	}
	return len(data), fsx.Replace(s.LogPath(), []byte(data), 0o644)
}

// trim removes the oldest ledger lines until the file fits under limit, returning the count removed.
func (s *Scope) trim(ctx context.Context, limit int64) (int, error) {
	_, release, err := s.logLock(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	lines, err := s.logLines()
	if err != nil || len(lines) == 0 {
		return 0, err
	}
	var size int64
	start := len(lines)
	for i := len(lines) - 1; i >= 0; i-- {
		add := int64(len(lines[i]) + 1)
		if start < len(lines) && size+add > limit {
			break
		}
		start, size = i, size+add
	}
	if start == 0 {
		return 0, nil
	}
	_, err = s.rewrite(lines[start:])
	return start, err
}

// Compact strips unchanged file entries from the ledger and returns the retained entry count and sizes before and after.
func (s *Scope) Compact(ctx context.Context) (int, int, int, error) {
	_, release, err := s.logLock(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	defer release()
	lines, err := s.logLines()
	if err != nil {
		return 0, 0, 0, err
	}
	before := 0
	for _, line := range lines {
		before += len(line) + 1
	}
	var out []string
	kept := 0
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry LogEntry
		if json.Unmarshal([]byte(line), &entry) != nil {
			out = append(out, line)
			continue
		}
		if entry.Action != "pre-rollback" {
			entry.Before, entry.After = changed(entry.Before, entry.After)
			data, err := json.Marshal(entry)
			if err != nil {
				return 0, 0, 0, err
			}
			line = string(data)
		}
		out = append(out, line)
		kept++
	}
	if slices.Equal(out, lines) {
		return kept, before, before, nil
	}
	after, err := s.rewrite(out)
	return kept, before, after, err
}

// Collect deletes unreferenced blobs older than blobGrace and returns the deleted count and freed bytes. A missing, unreadable or
// malformed ledger keeps every blob, since an entry that cannot be read may still reference them.
func (s *Scope) Collect(ctx context.Context) (int, int64, error) {
	_, release, err := s.logLock(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer release()
	blobs, err := os.ReadDir(s.BlobDir())
	if err != nil {
		return 0, 0, nil
	}
	if !fsx.IsFile(s.LogPath()) {
		log.Warn().Str("ledger", s.LogPath()).Msg("skills: skill history is missing, so blob cleanup kept every blob")
		return 0, 0, nil
	}
	lines, err := s.logLines()
	if err != nil {
		return 0, 0, err
	}
	used := map[string]bool{}
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry LogEntry
		if json.Unmarshal([]byte(line), &entry) != nil {
			log.Warn().Str("ledger", s.LogPath()).Msg("skills: skill history has a malformed line, so blob cleanup kept every blob")
			return 0, 0, nil
		}
		for _, item := range append(entry.Before, entry.After...) {
			used[item.SHA256] = true
		}
	}
	deleted, freed := 0, int64(0)
	cutoff := time.Now().Add(-blobGrace)
	for _, blob := range blobs {
		p := filepath.Join(s.BlobDir(), blob.Name())
		info, err := os.Stat(p)
		if err != nil || !info.Mode().IsRegular() || used[blob.Name()] || info.ModTime().After(cutoff) || os.Remove(p) != nil {
			continue
		}
		deleted++
		freed += info.Size()
	}
	return deleted, freed, nil
}

// Entries returns ledger entries newest-first, optionally filtered by skill and capped at limit.
func (s *Scope) Entries(skill string, limit int) ([]LogEntry, error) {
	lines, err := s.logLines()
	if err != nil {
		return nil, err
	}
	var out []LogEntry
	for i := len(lines) - 1; i >= 0; i-- {
		var entry LogEntry
		if json.Unmarshal([]byte(lines[i]), &entry) != nil || skill != "" && entry.Skill != skill {
			continue
		}
		if limit >= 0 && len(out) == limit {
			break
		}
		out = append(out, entry)
	}
	return out, nil
}

// Entry looks up a ledger entry by ID.
func (s *Scope) Entry(id string) (LogEntry, bool, error) {
	entries, err := s.Entries("", -1)
	if err != nil || id == "" {
		return LogEntry{}, false, err
	}
	for _, entry := range entries {
		if entry.ID == id {
			return entry, true, nil
		}
	}
	return LogEntry{}, false, nil
}

// contained returns an error message if any item path lies outside the profile directory.
func (s *Scope) contained(items ...[]Item) string {
	home := filepath.Clean(s.Home())
	for _, list := range items {
		for _, item := range list {
			if p := filepath.Clean(item.Path); !fsx.Within(p, home) {
				return fmt.Sprintf("Change references %s outside %s; no files were modified.", p, home)
			}
		}
	}
	return ""
}

// Rolled describes a completed rollback: the change undone, how many files came back and went away, and the ledger entry holding
// the state from before the rollback so the rollback itself can be undone.
type Rolled struct {
	Action, Skill, Safety string
	Restored, Removed     int
}

// Message returns a sentence describing the rollback.
func (r Rolled) Message() string {
	did, _ := Worded(r.Action)
	return fmt.Sprintf("Rolled back the change that %s %s: %s restored and %s removed. Ledger entry %s holds the state from before "+
		"the rollback, so it can be undone too.", did.Did, r.Skill, strs.Count(r.Restored, "file"), strs.Count(r.Removed, "file"), r.Safety)
}

// Rollback restores files to an entry's before state after recording a pre-rollback safety snapshot.
func (s *Scope) Rollback(ctx context.Context, id string) (Rolled, error) {
	entry, ok, err := s.Entry(id)
	if err != nil {
		return Rolled{}, err
	}
	if !ok {
		return Rolled{}, fmt.Errorf("Ledger entry %s not found.", id)
	}
	if problem := s.contained(entry.Before, entry.After); problem != "" {
		return Rolled{}, errors.New(problem)
	}
	before := entry.Before
	// An entry for a removal may hold only SKILL.md when support files had moved away first; complete it from the newest curator
	// snapshot. Recorded hashes win, only absent paths are added, and the completed set is checked again.
	if packageAction(entry.Action) {
		root := ""
		if parents := skillParents(before); len(parents) > 0 {
			root = parents[0]
		}
		// The blobs the snapshot adds are on the disk before the check below reads them and the restore copies from them.
		filled := s.blobs()
		before = s.fill(filled, root, before, entry.Skill)
		if err := filled.commit(ctx); err != nil {
			return Rolled{}, fmt.Errorf("Failed to read the package of %s from the newest curator snapshot (%s); no files were modified.",
				entry.Skill, pathError(err))
		}
		if problem := s.contained(before, entry.After); problem != "" {
			return Rolled{}, errors.New(problem)
		}
	}
	for _, item := range before {
		if _, ok := s.Blob(item.SHA256); !ok {
			return Rolled{}, fmt.Errorf("Missing historical blob for %s; no files were modified.", item.Path)
		}
	}
	var touched []string
	for _, item := range append(slices.Clone(before), entry.After...) {
		if item.Path != "" && !slices.Contains(touched, item.Path) {
			touched = append(touched, item.Path)
		}
	}
	slices.Sort(touched)
	// Restore files under the lock record file lock so the locked-skill seal accepts icebath's own restore writes.
	ctx, done, err := s.Writing(ctx)
	if err != nil {
		return Rolled{}, err
	}
	defer done(touched...)
	safety := []Item{}
	b := s.blobs()
	for _, p := range touched {
		if !fsx.IsFile(p) {
			continue
		}
		data, err := os.ReadFile(p)
		if err == nil {
			var digest string
			if digest, err = b.store(data); err == nil {
				safety = append(safety, Item{Path: p, SHA256: digest})
				continue
			}
		}
		b.drop()
		return Rolled{}, fmt.Errorf("Failed to snapshot current state (%s); no files were modified.", pathError(err))
	}
	// The pre-rollback entry names the safety blobs, so they are on the disk before it is written.
	if err := b.commit(ctx); err != nil {
		return Rolled{}, fmt.Errorf("Failed to snapshot current state (%s); no files were modified.", pathError(err))
	}
	safetyID, err := s.write(ctx, "pre-rollback", entry.Skill, safety, safety, "", map[string]any{"rollback_target": id})
	if err != nil {
		return Rolled{}, fmt.Errorf("Failed to record pre-rollback state (%s); no files were modified.", err)
	}
	// The restored files reach the disk as one batch, each whole or not at all, before the files the change created are removed and the
	// rollback entry names them.
	restoring := fsx.NewBatch(s.Home())
	restored := map[string]bool{}
	for _, item := range before {
		p := filepath.Clean(item.Path)
		data, _ := s.Blob(item.SHA256)
		if err := restoring.Write(p, data, 0o644); err != nil {
			restoring.Drop("")
			return Rolled{}, fmt.Errorf("Failed to restore %s (%s); no files were modified. Ledger entry %s holds the state from before this "+
				"rollback.", p, pathError(err), safetyID)
		}
		restored[item.Path] = true
	}
	if err := restoring.Commit(ctx); err != nil {
		s.registry.Forget()
		return Rolled{}, fmt.Errorf("Failed to restore the files of %s (%s). Ledger entry %s holds the state from before this rollback.",
			entry.Skill, pathError(err), safetyID)
	}
	removed := 0
	for _, item := range entry.After {
		if item.Path == "" || restored[item.Path] || !fsx.IsFile(item.Path) {
			continue
		}
		if err := os.Remove(item.Path); err != nil {
			log.Warn().Str("path", item.Path).AnErr("err", err).Msg("skills: could not remove a file the rolled back change created")
			continue
		}
		removed++
	}
	// Refresh skill caches after restoring or removing skill files.
	s.registry.Forget()
	if _, err := s.write(ctx, "rollback", entry.Skill, safety, before, "", map[string]any{"rollback_target": id, "restored": len(before),
		"removed": removed}); err != nil {
		log.Warn().Str("id", id).AnErr("err", err).Msg("skills: failed to record rollback in ledger")
	}
	return Rolled{Action: entry.Action, Skill: entry.Skill, Safety: safetyID, Restored: len(before), Removed: removed}, nil
}

// packageAction reports whether rolling back the ledger action must restore a complete skill package, since consolidation may have
// moved support files away before the skill was removed.
func packageAction(action string) bool {
	return action == "delete" || action == "archive" || action == "purge"
}

// archiveStamp matches the timestamp suffix an archived skill folder carries after a name collision.
var archiveStamp = lazyRegexp(`^(.+)-\d{14}$`)

// nonPackage reports whether name is a top-level skills directory entry that never holds a skill package.
func nonPackage(name string) bool {
	return name == ".curator_backups" || name == ".hub" || name == ".archive" || name == ".locks"
}

// unstamped strips an archive collision suffix from name.
func unstamped(name string) string {
	if m := archiveStamp().FindStringSubmatch(name); m != nil {
		return m[1]
	}
	return name
}

// packageRel returns root's slash-separated path under the skills directory, or "" when root is outside it or under a metadata
// folder.
func (s *Scope) packageRel(root string) string {
	if root == "" {
		return ""
	}
	rel, err := filepath.Rel(filepath.Clean(s.Dir()), filepath.Clean(root))
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return ""
	}
	rel = filepath.ToSlash(rel)
	if top, _, _ := strings.Cut(rel, "/"); nonPackage(top) {
		return ""
	}
	return rel
}

// skillParents returns the directories of the SKILL.md files among items.
func skillParents(items []Item) []string {
	var out []string
	for _, item := range items {
		if filepath.Base(item.Path) == "SKILL.md" {
			out = append(out, filepath.Dir(item.Path))
		}
	}
	return out
}

// packagePrefixes returns the snapshot path prefixes of a skill package: its location under the skills directory, the packages
// holding captured SKILL.md files, the bare skill name, and the name without an archive suffix.
func (s *Scope) packagePrefixes(root, skill string, before []Item) []string {
	candidates := []string{s.packageRel(root)}
	for _, parent := range skillParents(before) {
		candidates = append(candidates, s.packageRel(parent))
	}
	candidates = append(candidates, skill, unstamped(skill))
	var out []string
	for _, candidate := range candidates {
		candidate = strings.Trim(candidate, "/")
		if candidate != "" && filepath.IsLocal(filepath.FromSlash(candidate)) && !slices.Contains(out, candidate) {
			out = append(out, candidate)
		}
	}
	return out
}

// fill adds the package files missing from items using the newest curator snapshot, so rolling back a removal restores the whole
// package. Files go under root when it is known (for a purge that is the archived copy), otherwise to their snapshot path in the
// skills directory. Only absent paths are added, every target stays inside the skills directory and the profile, and a snapshot that
// cannot be read leaves items unchanged. The blobs of added files are staged in b, which the caller commits before it uses them.
func (s *Scope) fill(b *blobs, root string, items []Item, skill string) []Item {
	out := slices.Clone(items)
	if out == nil {
		out = []Item{}
	}
	prefixes := s.packagePrefixes(root, skill, out)
	if len(prefixes) == 0 {
		return out
	}
	taken, err := s.Snapshots().List()
	if err != nil || len(taken) == 0 {
		return out
	}
	found, err := snapshots.PackageFiles(taken[0], prefixes)
	if err != nil {
		log.Debug().Str("skill", skill).AnErr("err", err).Msg("skills: could not read the curator snapshot to complete a package")
		return out
	}
	dir, home := filepath.Clean(s.Dir()), filepath.Clean(s.Home())
	have := map[string]bool{}
	for _, item := range out {
		have[filepath.Clean(item.Path)] = true
	}
	for _, rel := range slices.Sorted(maps.Keys(found)) {
		dest := filepath.Join(dir, filepath.FromSlash(rel))
		if root != "" {
			inner := packageInner(rel, prefixes)
			if inner == "" {
				continue
			}
			dest = filepath.Join(filepath.Clean(root), filepath.FromSlash(inner))
		}
		if !fsx.Within(dest, dir) || !fsx.Within(dest, home) || have[dest] {
			continue
		}
		digest, err := b.store(found[rel])
		if err != nil {
			log.Debug().Str("skill", skill).Str("path", rel).AnErr("err", err).Msg("skills: could not store a snapshot file for the ledger")
			continue
		}
		out = append(out, Item{Path: dest, SHA256: digest})
		have[dest] = true
	}
	return out
}

// packageInner returns rel's path inside the longest prefix it falls under, or "" when no prefix holds it.
func packageInner(rel string, prefixes []string) string {
	best := ""
	for _, prefix := range prefixes {
		if strings.HasPrefix(rel, prefix+"/") && len(prefix) > len(best) {
			best = prefix
		}
	}
	if best == "" {
		return ""
	}
	return strings.TrimPrefix(rel, best+"/")
}
