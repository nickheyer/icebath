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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/skills/snapshots"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// blobGrace is how long unreferenced blobs are retained before garbage collection to protect in-flight writes.
const blobGrace = time.Hour

// lowWater is the target fraction of the ledger size limit when trimming oversized logs.
const lowWater = 0.8

// transient lists directories excluded from snapshots and ledger captures.
var transient = snapshots.Transient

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

// wordings maps skill ledger action names to human-readable verb phrases.
var wordings = map[string]Wording{
	"create":       {"created", "created"},
	"edit":         {"rewrote", "rewritten"},
	"patch":        {"patched", "patched"},
	"write_file":   {"wrote a file in", "written"},
	"remove_file":  {"removed a file from", "removed"},
	"delete":       {"archived", "archived"},
	"archive":      {"archived", "archived"},
	"restore":      {"restored", "restored"},
	"purge":        {"permanently deleted", "permanently deleted"},
	"rollback":     {"rolled back", "rolled back"},
	"pre-rollback": {"saved before rolling back", "saved before rollback"},
	"install":      {"installed", "installed"},
	"uninstall":    {"uninstalled", "uninstalled"},
	"update":       {"updated", "updated"},
}

// Worded returns the verb phrases for action and whether it is a recognized ledger action.
func Worded(action string) (Wording, bool) {
	if wording, ok := wordings[action]; ok {
		return wording, true
	}
	spaced := strings.ReplaceAll(action, "_", " ")
	return Wording{Did: spaced, Done: spaced}, false
}

// change captures before/after state and metadata for a ledger entry.
type change struct {
	before     []Item
	captured   bool
	beforeRoot string
	after      string
	actor      string
	evidence   map[string]any
}

// LogPath returns the path to the profile's skill ledger JSONL file.
func (s *Scope) LogPath() string {
	return filepath.Join(s.Dir(), ".curator_ledger.jsonl")
}

// BlobDir returns the directory storing content-addressed ledger blobs.
func (s *Scope) BlobDir() string {
	return filepath.Join(s.Home(), ".curator_backups", "blobs")
}

func (s *Scope) logLock(ctx context.Context) (context.Context, func(), error) {
	return hold(ctx, filepath.Join(s.Dir(), ".locks", "ledger.lock"))
}

// logging reports whether skill ledger recording is enabled.
func (s *Scope) logging() bool {
	return s.Config.GetBool(skillsconfig.Ledger)
}

// store writes data to a content-addressed blob file and returns its SHA-256 hex digest.
func (s *Scope) store(data []byte) (string, error) {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	dest := filepath.Join(s.BlobDir(), digest)
	if fsx.Exists(dest) {
		return digest, nil
	}
	return digest, fsx.Write(dest, data, 0o644)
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

// snapshot stores all regular files under root as blobs and returns their Item descriptors.
func (s *Scope) snapshot(root string) ([]Item, error) {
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
		digest, err := s.store(data)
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

// capture snapshots root before a change if logging is enabled, logging a warning on failure.
func (s *Scope) capture(root, skill string) []Item {
	if !s.logging() {
		return nil
	}
	items, err := s.snapshot(root)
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

func (s *Scope) record(ctx context.Context, action, skill string, c change) (string, error) {
	before := c.before
	var err error
	if !c.captured {
		before, err = s.snapshot(c.beforeRoot)
	}
	if err != nil {
		return "", err
	}
	after, err := s.snapshot(c.after)
	if err != nil {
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
	f, err := os.OpenFile(s.LogPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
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

// logLines reads all lines from the ledger file, returning nil if it does not exist.
func (s *Scope) logLines() ([]string, error) {
	data, err := os.ReadFile(s.LogPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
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

// Collect deletes unreferenced blobs older than blobGrace and returns the deleted count and freed bytes.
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

// Rollback restores files to an entry's before state after recording a pre-rollback safety snapshot.
func (s *Scope) Rollback(ctx context.Context, id string) error {
	entry, ok, err := s.Entry(id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("Ledger entry %s not found.", id)
	}
	if problem := s.contained(entry.Before, entry.After); problem != "" {
		return errors.New(problem)
	}
	before := entry.Before
	for _, item := range before {
		if _, ok := s.Blob(item.SHA256); !ok {
			return fmt.Errorf("Missing historical blob for %s; no files were modified.", item.Path)
		}
	}
	var touched []string
	for _, item := range append(slices.Clone(before), entry.After...) {
		if item.Path != "" && !slices.Contains(touched, item.Path) {
			touched = append(touched, item.Path)
		}
	}
	slices.Sort(touched)
	safety := []Item{}
	for _, p := range touched {
		if !fsx.IsFile(p) {
			continue
		}
		data, err := os.ReadFile(p)
		if err == nil {
			var digest string
			if digest, err = s.store(data); err == nil {
				safety = append(safety, Item{Path: p, SHA256: digest})
				continue
			}
		}
		return fmt.Errorf("Failed to snapshot current state (%s); no files were modified.", pathError(err))
	}
	if _, err := s.write(ctx, "pre-rollback", entry.Skill, safety, safety, "", map[string]any{"rollback_target": id}); err != nil {
		return fmt.Errorf("Failed to record pre-rollback state (%s); no files were modified.", err)
	}
	restored := map[string]bool{}
	for _, item := range before {
		p := filepath.Clean(item.Path)
		data, _ := s.Blob(item.SHA256)
		if err := fsx.Write(p, data, 0o644); err != nil {
			return err
		}
		restored[item.Path] = true
	}
	removed := 0
	for _, item := range entry.After {
		if item.Path == "" || restored[item.Path] || !fsx.IsFile(item.Path) {
			continue
		}
		if err := os.Remove(item.Path); err != nil {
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
	return nil
}
