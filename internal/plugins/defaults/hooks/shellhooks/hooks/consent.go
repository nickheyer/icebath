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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// File of the profile's folder that holds the hooks the user allowed
const AllowlistFile = "shell-hooks-allowlist.json"

// Script suffixes a command's script is found by
var scripts = []string{".sh", ".bash", ".zsh", ".fish", ".py", ".pyw", ".rb", ".pl", ".lua", ".js", ".mjs", ".cjs", ".ts"}

// Event and command of a hook, which consent is given to: the command as the settings write it, and where it names variables the digest
// of what it runs once they are put in, after a zero byte, so a consent holds only while the hook runs what was allowed and the allowlist
// never keeps what a variable holds
type pair struct{ event, command string }

// Command a consent is given to of a hook written so that runs what runs, as a pair holds it
func consentOf(written, runs string) string {
	if written == runs {
		return written
	}
	return written + "\x00" + digest(runs)
}

// Digest of what a command runs, as an approval of the allowlist keeps it beside the command as written
func digest(runs string) string {
	sum := sha256.Sum256([]byte(runs))
	return hex.EncodeToString(sum[:])
}

// The command of the pair as the settings write it
func (p pair) written() string {
	command, _, _ := strings.Cut(p.command, "\x00")
	return command
}

// approval reads an allowlist approval as a pair: its event, and its command joined with the digest of the script it runs, when the
// approval has a digest. It returns false for a malformed approval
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

// Allowlist of the profile
func Allowlist(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), AllowlistFile)
}

// The allowlist read, and whether it can be trusted: a missing file can and a broken one cannot. Either way its approvals are a list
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

// Pairs the well formed approvals of the allowlist hold, and the approval of each hook: the first of the pair in the allowlist's order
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

// Whether an approval is of the command as a pair holds it, and of the event when one is given
func matches(item any, event *string, command string) bool {
	consent, ok := approval(item)
	return ok && (event == nil || consent.event == *event) && consent.command == command
}

// Writes the allowlist whole, readable by the user alone. A write the system refuses is warned about and the approval holds for this
// process only
func save(path string, doc map[string]any) error {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	err = fsx.Write(path, data, 0o600)
	var failure *fs.PathError
	var link *os.LinkError
	if errors.As(err, &failure) || errors.As(err, &link) {
		log.Warn().Msgf("Failed to persist shell hook allowlist to %s: %v. The approval holds for this process only (a server keeps a "+
			"launch's --accept-hooks until it restarts); other processes skip the hook, and the next run asks again.", path, err)
		return nil
	}
	return err
}

// The profile's allowlist as last read, known by its path and its version just before it was read (fsx.Settled), kept only from a settled
// file. With its pairs and the first approval of each
type listed struct {
	path     string
	version  string
	present  bool
	pairs    map[pair]bool
	entries  map[pair]map[string]any
	readable bool
	// Approval of each hook folder, by the folder, the last one given
	folders map[string]map[string]any
}

// Whether the allowlist file as it stands now is the one read: the same version, the file settled, as one changed a moment ago may change
// again without its version moving, and an approval taken out must never stand on a read from before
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

// Pairs of the profile's allowlist and whether it could be read, the file read again only when it changed, so asking on every stream delta
// costs one stat
func (r *Registrant) allowlist(cfg *config.Config) (map[pair]bool, bool) {
	list := r.list(cfg)
	return list.pairs, list.readable
}

// The profile's allowlist as it stands, read again only when it changed: its pairs and the first approval of each, shared by every caller,
// which changes neither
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

// Changes the allowlist under its lock file, so writes of several processes never lose one another's approvals. The profile's cached
// allowlist is let go, so a write never hides behind a time of change the file system did not move
func (r *Registrant) update(cfg *config.Config, change func(doc map[string]any)) error {
	path := Allowlist(cfg)
	defer func() {
		r.mu.Lock()
		r.state(cfg.Profile()).list = nil
		r.mu.Unlock()
	}()
	release, err := fsx.Lock(context.Background(), path+".lock", -1)
	if err != nil {
		return err
	}
	defer release()
	doc, _ := read(path)
	change(doc)
	return save(path, doc)
}

// Puts the hook of the event written so that runs what runs on the allowlist, in place of any approval of it, with the time of its script
// now: its command as written, and where that names variables the digest of what it runs
func (r *Registrant) record(cfg *config.Config, event, written, runs string) error {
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
	return r.update(cfg, func(doc map[string]any) {
		kept := []any{}
		list, _ := doc["approvals"].([]any)
		for _, item := range list {
			if !matches(item, &event, command) {
				kept = append(kept, item)
			}
		}
		doc["approvals"] = append(kept, entry)
	})
}

// Takes every approval of the command as the settings write it off the allowlist, whatever it ran, how many went
func (r *Registrant) Revoke(cfg *config.Config, command string) (int, error) {
	removed := 0
	err := r.update(cfg, func(doc map[string]any) {
		list, _ := doc["approvals"].([]any)
		kept := []any{}
		for _, item := range list {
			if consent, ok := approval(item); !ok || consent.written() != command {
				kept = append(kept, item)
			}
		}
		removed = len(list) - len(kept)
		doc["approvals"] = kept
	})
	return removed, err
}

// Moves the consent given to the hooks of the event from of the commands, as pairs hold them, to the event to, where those hooks went: each
// approval kept as it was given, its time and the time its script had then, in place of any approval of the same command there. And the
// approvals a launch or Run without asking gave in this process alone
func (r *Registrant) moveConsent(cfg *config.Config, from, to string, commands []string) error {
	if len(commands) == 0 {
		return nil
	}
	r.mu.Lock()
	p := r.state(cfg.Profile())
	for _, command := range commands {
		for _, held := range []map[pair]bool{p.launched, p.accepted} {
			if held[pair{from, command}] {
				delete(held, pair{from, command})
				held[pair{to, command}] = true
			}
		}
	}
	r.mu.Unlock()
	return r.update(cfg, func(doc map[string]any) {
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
			case !ours || consent.event != to:
				kept = append(kept, item)
			}
		}
		doc["approvals"] = kept
	})
}

// Instant in UTC as the allowlist writes it, its microseconds only when it has some
func stamp(t time.Time) string {
	t = t.UTC()
	out := t.Format("2006-01-02T15:04:05")
	if micro := t.Nanosecond() / 1000; micro != 0 {
		out += fmt.Sprintf(".%06d", micro)
	}
	return out + "Z"
}

// Script a command runs: its first word with a script's suffix, otherwise its first word that looks like a path, otherwise its first word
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

// Time the command's script was last changed as the allowlist writes it, false when the script is missing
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

// Digest of the bytes of the command's script, which tells any change of it since it was allowed whatever its time says. Empty when the
// script is missing or can't be read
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

// File of the script the command runs, as Mtime and Runnable find it, its ~ written out. Empty when it names no file that is there
func Script(command string) string {
	path := fsx.ExpandHome(script(command))
	if path == "" || !fsx.IsFile(path) {
		return ""
	}
	return path
}

// Whether the command can run as it is set: a script it runs directly must be executable, one an interpreter runs readable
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
