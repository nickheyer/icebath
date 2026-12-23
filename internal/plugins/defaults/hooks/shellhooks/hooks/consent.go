package hooks

import (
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// AllowlistFile is the profile filename that stores approved shell hooks.
const AllowlistFile = "shell-hooks-allowlist.json"

// scripts lists file extensions recognized as hook scripts.
var scripts = []string{".sh", ".bash", ".zsh", ".fish", ".py", ".pyw", ".rb", ".pl", ".lua", ".js", ".mjs", ".cjs", ".ts"}

// pair identifies a hook approval by event and command. When the command references env vars, the expanded command digest follows a null
// byte so approvals never store expanded secret values.
type pair struct{ event, command string }

// consentOf encodes the configured command and optional expanded-command digest for an approval pair.
func consentOf(written, runs string) string {
	if written == runs {
		return written
	}
	return written + "\x00" + digest(runs)
}

// digest returns the SHA-256 hex digest of the expanded command.
func digest(runs string) string {
	sum := sha256.Sum256([]byte(runs))
	return hex.EncodeToString(sum[:])
}

// written returns the configured command without any trailing digest.
func (p pair) written() string {
	command, _, _ := strings.Cut(p.command, "\x00")
	return command
}

// approval parses an allowlist entry into a pair, returning false if malformed.
func approval(item any) (pair, bool) {
	entry, _ := item.(map[string]any)
	event, ok := entry["event"].(string)
	command, ok2 := entry["command"].(string)
	if !ok || !ok2 {
		return pair{}, false
	}
	if runs, _ := entry["runs"].(string); runs != "" {
		command += "\x00" + runs
	}
	return pair{event, command}, true
}

// Allowlist returns the path to the active profile shell hook allowlist file.
func Allowlist(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), AllowlistFile)
}

// read loads the allowlist JSON from path and reports whether the file is valid (missing files are valid and empty).
func read(path string) (map[string]any, bool) {
	empty := map[string]any{"approvals": []any{}}
	data, err := os.ReadFile(path)
	if err != nil {
		return empty, errors.Is(err, fs.ErrNotExist)
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(data) {
		return empty, false
	}
	var doc map[string]any
	if json.Unmarshal(data, &doc) != nil || doc == nil {
		return empty, false
	}
	if _, ok := doc["approvals"].([]any); !ok {
		doc["approvals"] = []any{}
		return doc, false
	}
	return doc, true
}

// approved indexes valid allowlist entries by pair, keeping the first entry for duplicates.
func approved(doc map[string]any) (map[pair]bool, map[pair]map[string]any) {
	out, first := map[pair]bool{}, map[pair]map[string]any{}
	list, _ := doc["approvals"].([]any)
	for _, item := range list {
		consent, ok := approval(item)
		if !ok {
			continue
		}
		out[consent] = true
		if _, seen := first[consent]; !seen {
			first[consent], _ = item.(map[string]any)
		}
	}
	return out, first
}

// matches reports whether item is an approval for command and optional event.
func matches(item any, event *string, command string) bool {
	consent, ok := approval(item)
	return ok && (event == nil || consent.event == *event) && consent.command == command
}

// errUnsaved is what save returns when the allowlist file cannot be written, so the change holds in memory alone.
var errUnsaved = errors.New("the shell hook allowlist could not be written")

// save writes the allowlist file with mode 0600, logging a warning and returning errUnsaved if the filesystem refuses the write.
func save(path string, doc map[string]any) error {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	err = fsx.Write(path, data, 0o600)
	var failure *fs.PathError
	var link *os.LinkError
	if errors.As(err, &failure) || errors.As(err, &link) {
		log.Warn().Msgf("Failed to persist shell hook allowlist to %s: %v. The approval holds for this server until it restarts. Other "+
			"processes skip the hook until it is approved again.", path, err)
		return errUnsaved
	}
	return err
}

// listed caches a parsed allowlist snapshot keyed by file path and fsx.Settled version.
type listed struct {
	path     string
	version  string
	present  bool
	pairs    map[pair]bool
	entries  map[pair]map[string]any
	readable bool
	// Latest approval entry for each hook folder, keyed by folder path.
	folders map[string]map[string]any
}

// current reports whether the cached allowlist matches the current settled file state.
func (l *listed) current(path, version string, settled bool, err error) bool {
	switch {
	case l == nil || l.path != path:
		return false
	case err == nil:
		return l.present && settled && version != "" && l.version == version
	default:
		return !l.present && errors.Is(err, fs.ErrNotExist)
	}
}

// allowlist returns the approved hook pairs and whether the allowlist file was readable.
func (r *Registrant) allowlist(cfg *config.Config) (map[pair]bool, bool) {
	list := r.list(cfg)
	return list.pairs, list.readable
}

// list returns the cached allowlist for the active profile, reloading it only when the file changes.
func (r *Registrant) list(cfg *config.Config) *listed {
	path := Allowlist(cfg)
	version, settled := fsx.Settled(path)
	_, err := os.Stat(path)
	r.mu.Lock()
	cached := r.state(cfg.Profile()).list
	r.mu.Unlock()
	if cached.current(path, version, settled, err) {
		return cached
	}
	doc, readable := read(path)
	fresh := &listed{path: path, readable: readable}
	fresh.pairs, fresh.entries = approved(doc)
	fresh.folders = folderApprovals(doc)
	switch {
	case err == nil && (!settled || version == ""):
		return fresh
	case err == nil:
		fresh.version, fresh.present = version, true
	case !errors.Is(err, fs.ErrNotExist):
		return fresh
	}
	r.mu.Lock()
	r.state(cfg.Profile()).list = fresh
	r.mu.Unlock()
	return fresh
}

// update mutates the allowlist file under a file lock, invalidates the in-memory cache and tells listeners. It reports whether the
// change reached the file: false with no error when the file cannot be written, so the caller holds the change in memory.
func (r *Registrant) update(cfg *config.Config, change func(doc map[string]any)) (bool, error) {
	path := Allowlist(cfg)
	defer func() {
		r.mu.Lock()
		r.state(cfg.Profile()).list = nil
		r.mu.Unlock()
		r.tell(cfg.Profile())
	}()
	release, err := fsx.Lock(context.Background(), path+".lock", -1)
	if err != nil {
		return false, err
	}
	defer release()
	doc, _ := read(path)
	change(doc)
	switch err := save(path, doc); {
	case errors.Is(err, errUnsaved):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

// unwritten is the refusal for a revocation the allowlist at path could not keep, so what it took back is still approved.
func unwritten(path, what string) error {
	return &Refusal{Message: "The allowlist at " + path + " could not be written, so " + what + " stays approved. Make the file writable " +
		"and revoke it again."}
}

// record writes or replaces an allowlist approval for event and written, storing the expanded command digest and current script
// metadata, and reports whether the approval reached the file. An approval the file cannot take is held in memory until the server
// restarts.
func (r *Registrant) record(cfg *config.Config, event, written, runs string) (bool, error) {
	entry := map[string]any{"event": event, "command": written, "approved_at": stamp(time.Now()), "script_mtime_at_approval": nil}
	if runs != written {
		entry["runs"] = digest(runs)
	}
	if mtime, ok := Mtime(runs); ok {
		entry["script_mtime_at_approval"] = mtime
	}
	if sum := ScriptDigest(runs); sum != "" {
		entry["script_digest_at_approval"] = sum
	}
	command := consentOf(written, runs)
	saved, err := r.update(cfg, func(doc map[string]any) {
		kept := []any{}
		list, _ := doc["approvals"].([]any)
		for _, item := range list {
			if !matches(item, &event, command) {
				kept = append(kept, item)
			}
		}
		doc["approvals"] = append(kept, entry)
	})
	if err != nil || saved {
		return saved, err
	}
	r.mu.Lock()
	r.state(cfg.Profile()).unsaved[pair{event, command}] = true
	r.mu.Unlock()
	r.tell(cfg.Profile())
	return false, nil
}

// Revoke removes the approvals of the configured command string on event, or on every event when event is empty, from the allowlist
// and from memory, and returns how many it removed.
func (r *Registrant) Revoke(cfg *config.Config, event, command string) (int, error) {
	ours := func(consent pair) bool {
		return consent.written() == command && (event == "" || consent.event == event)
	}
	r.mu.Lock()
	p := r.state(cfg.Profile())
	held := 0
	for consent := range p.unsaved {
		if ours(consent) {
			delete(p.unsaved, consent)
			held++
		}
	}
	for consent := range p.accepted {
		if ours(consent) {
			delete(p.accepted, consent)
		}
	}
	r.mu.Unlock()
	removed := 0
	saved, err := r.update(cfg, func(doc map[string]any) {
		list, _ := doc["approvals"].([]any)
		kept := []any{}
		for _, item := range list {
			if consent, ok := approval(item); !ok || !ours(consent) {
				kept = append(kept, item)
			}
		}
		removed = len(list) - len(kept)
		doc["approvals"] = kept
	})
	switch {
	case err != nil:
		return held, err
	case !saved && removed > 0:
		return held, unwritten(Allowlist(cfg), command)
	}
	return held + removed, nil
}

// moveConsent updates in-memory and allowlist approvals for commands moved from event from to event to. When the allowlist cannot be
// written, the approvals it holds for the moved commands are held in memory under event to.
func (r *Registrant) moveConsent(cfg *config.Config, from, to string, commands []string) error {
	if len(commands) == 0 {
		return nil
	}
	r.mu.Lock()
	p := r.state(cfg.Profile())
	for _, command := range commands {
		for _, held := range []map[pair]bool{p.unsaved, p.accepted} {
			if held[pair{from, command}] {
				delete(held, pair{from, command})
				held[pair{to, command}] = true
			}
		}
	}
	r.mu.Unlock()
	var moved []string
	saved, err := r.update(cfg, func(doc map[string]any) {
		list, _ := doc["approvals"].([]any)
		kept := []any{}
		for _, item := range list {
			consent, ok := approval(item)
			ours := ok && slices.Contains(commands, consent.command)
			switch {
			case ours && consent.event == from:
				entry, _ := item.(map[string]any)
				entry = maps.Clone(entry)
				entry["event"] = to
				kept = append(kept, entry)
				moved = append(moved, consent.command)
			case !ours || consent.event != to:
				kept = append(kept, item)
			}
		}
		doc["approvals"] = kept
	})
	if err != nil || saved {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, command := range moved {
		p.unsaved[pair{to, command}] = true
	}
	return nil
}

// stamp formats t in UTC RFC3339 with optional microseconds.
func stamp(t time.Time) string {
	t = t.UTC()
	out := t.Format("2006-01-02T15:04:05")
	if micro := t.Nanosecond() / 1000; micro != 0 {
		out += fmt.Sprintf(".%06d", micro)
	}
	return out + "Z"
}

// script extracts the primary script path or command token from command.
func script(command string) string {
	words, err := strs.Shell(command)
	if err != nil {
		return command
	}
	if len(words) == 0 {
		words = []string{command}
	}
	for _, word := range words {
		lower := strings.ToLower(word)
		for _, suffix := range scripts {
			if strings.HasSuffix(lower, suffix) {
				return word
			}
		}
	}
	for _, word := range words {
		if strings.Contains(word, "/") || strings.HasPrefix(word, "~") {
			return word
		}
	}
	return words[0]
}

// Mtime returns the formatted modification time of the command script, or false if missing.
func Mtime(command string) (string, bool) {
	path := script(command)
	if path == "" {
		return "", false
	}
	info, err := os.Stat(fsx.ExpandHome(path))
	if err != nil {
		return "", false
	}
	return stamp(info.ModTime()), true
}

// ScriptDigest returns the SHA-256 hex digest of the command script file, or "" if unreadable.
func ScriptDigest(command string) string {
	path := script(command)
	if path == "" {
		return ""
	}
	sum, err := fsx.Digest(fsx.ExpandHome(path))
	if err != nil {
		return ""
	}
	return sum
}

// Script returns the expanded path to the command script file if it exists, or "".
func Script(command string) string {
	path := fsx.ExpandHome(script(command))
	if path == "" || !fsx.IsFile(path) {
		return ""
	}
	return path
}

// Runnable reports whether the command target file exists and has the required execute or read permissions.
func Runnable(command string) bool {
	path := script(command)
	expanded := fsx.ExpandHome(path)
	if path == "" || !fsx.IsFile(expanded) {
		return false
	}
	words, err := strs.Shell(command)
	if err != nil {
		return false
	}
	return usable(expanded, len(words) > 0 && words[0] == path)
}
