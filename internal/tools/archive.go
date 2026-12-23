package tools

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const (
	// PrunedDir is the profile subdirectory where originals of pruned tool results are archived.
	PrunedDir = "cache/pruned"
	// PrunedMarker is the path prefix used to quickly scan messages for archived result pointers.
	PrunedMarker = PrunedDir + "/"
	// Separator between a pruned summary line and its archived file path.
	pointerLead = " — full result: "
	// Maximum rune length for a pruned summary line containing an archive pointer.
	pointerLine = 2_000
	// Maximum filename collision retries per second (_1, _2, ...) when creating an archive.
	archiveNames = 1_000
	// UTC timestamp format used in archive filenames.
	archiveStamp = "20060102T150405Z"
	// Prefix of an appended skill safety rule, placed after the archive pointer.
	safetyRuleLead = "\n\n## Skill Safety Rule\n"
)

var (
	// Matches an archive pointer in a pruned summary line.
	archivePointer = lazyRegexp(` — full result: [^\n]*cache/pruned/[A-Za-z0-9_.-]+`)
	// Matches a .json or .txt path inside a cache/pruned directory.
	archiveFile = lazyRegexp(`(?:^|[/\\])cache[/\\]pruned[/\\][^/\\]+\.(?:json|txt)$`)
	// Extracts the archive filename from a cache/pruned pointer in text.
	prunedName = lazyRegexp(`cache/pruned/([A-Za-z0-9_.-]+)`)
	// Valid characters for an archive filename.
	archiveName = lazyRegexp(`^[A-Za-z0-9_.-]+$`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// ArchivePointer reports whether content is a pruned summary line pointing to an archived original.
// Pointer lines are never pruned again.
func ArchivePointer(content string) bool {
	return strings.Contains(content, pointerLead) && utf8.RuneCountInString(content) < pointerLine && archivePointer().MatchString(content)
}

// ArchivePruned archives pruned originals for a session that reads host files; see ArchiveOriginals.
func ArchivePruned(cfg *config.Config, session string, original, pruned []*sessionsv1.Message) ([]*sessionsv1.Message, []string, int) {
	return ArchiveOriginals(&Env{Config: cfg}, session, original, pruned)
}

// ArchiveOriginals saves the original text of each modified tool result to disk and updates the pruned message to point to it.
// Results that are unchanged, already pointed, or read from an existing archive skip archiving. A failed write, or a session whose
// read_file cannot open the archive folder, reverts the row to its full original. Returns the updated messages, written paths, and
// revert count.
func ArchiveOriginals(env *Env, session string, original, pruned []*sessionsv1.Message) ([]*sessionsv1.Message, []string, int) {
	view, reachable := archiveView(env)
	return archiveOriginals(env, view, reachable, session, original, pruned)
}

// archiveOriginals is ArchiveOriginals for the archive folder as the session's read_file sees it (view), and whether it can open it.
func archiveOriginals(env *Env, view string, reachable bool, session string, original, pruned []*sessionsv1.Message) ([]*sessionsv1.Message,
	[]string, int) {
	cfg := env.Config
	calls := answering(original)
	rows := slices.Clone(pruned)
	var written []string
	reverted := 0
	for i := range min(len(original), len(pruned)) {
		before, after := original[i], pruned[i]
		body := modelText(before)
		// Skip results that retain the full text (e.g., when only media was stripped).
		if before.GetRole() != sessionsv1.Role_ROLE_TOOL || after == nil || strings.Contains(modelText(after), strings.TrimSpace(body)) ||
			ArchivePointer(body) {
			continue
		}
		call := calls[i]
		// A read-back of an existing archive points at it again, which only a session reading host files can rely on.
		if env.Sandbox == nil && !env.Hosted() {
			if read := readArchive(cfg, call); read != "" {
				rows[i] = pointed(after, read)
				continue
			}
		}
		if !reachable {
			rows[i] = before
			reverted++
			continue
		}
		tool := cmp.Or(call.GetName(), before.GetToolName(), "unknown")
		path := writeArchive(cfg, body, cmp.Or(session, "session"), tool, before.GetToolCallId())
		if path == "" {
			rows[i] = before
			reverted++
			continue
		}
		written = append(written, path)
		rows[i] = pointed(after, view+"/"+filepath.Base(path))
	}
	if len(written) > 0 && env.Sandbox != nil && env.Visible != nil {
		// One mapping after the writes pushes every new archive into a sandbox that copies the profile cache rather than mounting it.
		env.Visible(written[len(written)-1])
	}
	return rows, written, reverted
}

// ArchiveDrops archives the originals of the tool results a compaction shortens (window prune, lean tail). A compaction must still
// reclaim where read_file cannot open an archive (a hosted sandbox, a sandbox the profile cache is not published into), so there the
// plain stubs stand and nothing is written. Elsewhere it behaves like ArchiveOriginals.
func ArchiveDrops(env *Env, session string, original, dropped []*sessionsv1.Message) ([]*sessionsv1.Message, []string, int) {
	view, reachable := archiveView(env)
	if !reachable {
		return dropped, nil, 0
	}
	return archiveOriginals(env, view, true, session, original, dropped)
}

// archiveView returns the slash-separated path at which read_file in the session's environment finds the profile's cache/pruned
// folder, and whether it can open files there: always on host files, and in a sandbox only when the profile cache is published into
// it. A hosted profile keeps nothing on this computer, whether or not the session's sandbox was handed over.
func archiveView(env *Env) (string, bool) {
	folder := archiveFolder(env.Config, PrunedDir)
	switch {
	case env.Sandbox == nil:
		return filepath.ToSlash(folder), !env.Hosted()
	case env.Visible == nil || env.Hosted():
		return filepath.ToSlash(folder), false
	}
	shown := env.Visible(folder)
	return filepath.ToSlash(shown), shown != folder
}

// ArchiveHeading introduces the list of archived originals a compaction appends to its summary.
const ArchiveHeading = "Archived tool output (exact originals; read_file a path to recover one):"

// Matches exactly the archive list blocks ArchiveList produces: the heading, then only "- <path>/cache/pruned/<name>" lines.
var archiveList = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?m)\n*` + regexp.QuoteMeta(ArchiveHeading) + `(?:\n- [^\n]*cache/pruned/[A-Za-z0-9_.-]+$)+`)
})

// StripArchiveList removes the archive list blocks a compaction appended to summary, leaving a quoted heading in the summary text
// alone. The lists stay on the stored rows the retention sweep reads.
func StripArchiveList(summary string) string {
	if !strings.Contains(summary, ArchiveHeading) {
		return summary
	}
	return strings.TrimRightFunc(archiveList().ReplaceAllString(summary, ""), unicode.IsSpace)
}

// PrunedRefs returns the cache/pruned archive names the messages point at, each as "cache/pruned/<name>".
func PrunedRefs(messages []*sessionsv1.Message) map[string]bool {
	texts := make([]string, len(messages))
	for i, m := range messages {
		texts[i] = modelText(m)
	}
	refs := map[string]bool{}
	for _, name := range SpillNames(texts...) {
		if strings.HasPrefix(name, PrunedMarker) {
			refs[name] = true
		}
	}
	return refs
}

// ArchiveList returns the named archives (each "cache/pruned/<name>") no message of kept points at, as a deterministic list to append
// to a committed compaction summary, or "" when none are missing. A generated summary may drop a pointer, so the list keeps the
// model's recovery path and the reference the retention sweep reads whatever the summarizer wrote.
func ArchiveList(env *Env, named map[string]bool, kept []*sessionsv1.Message) string {
	present := PrunedRefs(kept)
	var missing []string
	for name := range named {
		if !present[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	slices.Sort(missing)
	var b strings.Builder
	b.WriteString("\n\n")
	b.WriteString(ArchiveHeading)
	view, _ := archiveView(env)
	for _, name := range missing {
		b.WriteString("\n- ")
		b.WriteString(view + "/" + strings.TrimPrefix(name, PrunedMarker))
	}
	return b.String()
}

// DiscardArchives removes archive files created for an uncommitted prune; files that fail to delete are left for the sweep.
func DiscardArchives(paths []string) {
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Debug().Err(err).Msgf("Failed to remove uncommitted archive %s, leaving for cleanup sweep", path)
		}
	}
}

// PrunedArchive reports whether path points to a .json or .txt file in a cache/pruned directory.
func PrunedArchive(path string) bool {
	return archiveFile().MatchString(path)
}

// Archived resolves path to a regular file inside the profile's cache/pruned directory (expanding ~), or returns "" otherwise.
func Archived(cfg *config.Config, path string) string {
	if path == "" {
		return ""
	}
	named := filepath.Clean(fsx.ExpandHome(filepath.FromSlash(path)))
	if !filepath.IsAbs(named) || !archiveName().MatchString(filepath.Base(named)) {
		return ""
	}
	folder := fsx.Resolved(archiveFolder(cfg, PrunedDir))
	resolved := fsx.Resolved(named)
	if filepath.Dir(resolved) != folder || !archiveName().MatchString(filepath.Base(resolved)) {
		return ""
	}
	if info, err := os.Stat(resolved); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return resolved
}

// ArchiveText formats an archived result for offset/limit paging, wrapping lines to width runes and expanding top-level JSON arrays.
// Returns the formatted text and whether any line was wrapped.
func ArchiveText(raw, path string, width int) (string, bool) {
	text := raw
	if strings.HasSuffix(path, ".json") {
		text = jsonArchiveText(raw)
	}
	width = max(1, width)
	lines := strings.Split(text, "\n")
	if !slices.ContainsFunc(lines, func(line string) bool { return utf8.RuneCountInString(line) > width }) {
		return text, false
	}
	var out []string
	for _, line := range lines {
		runes := []rune(line)
		if len(runes) == 0 {
			out = append(out, "")
			continue
		}
		for start := 0; start < len(runes); start += width {
			out = append(out, string(runes[start:min(start+width, len(runes))]))
		}
	}
	return strings.Join(out, "\n"), true
}

// jsonArchiveText formats a JSON archive for reading: top-level arrays are indented with one item per line, and other objects use pageable layout.
func jsonArchiveText(raw string) string {
	if strings.HasPrefix(strings.TrimLeft(raw, " \t\r\n"), "[") {
		var items []json.RawMessage
		if json.Unmarshal([]byte(raw), &items) == nil {
			var out bytes.Buffer
			encoder := json.NewEncoder(&out)
			encoder.SetEscapeHTML(false)
			encoder.SetIndent("", "  ")
			if encoder.Encode(items) == nil {
				return strings.TrimSuffix(out.String(), "\n")
			}
		}
	}
	return pageable(raw).content()
}

// modelText returns the text sent to the model for m.
func modelText(m *sessionsv1.Message) string {
	return cmp.Or(m.GetSent(), m.GetText())
}

// pointed returns a cloned message with the archive pointer inserted before any appended skill safety rule.
func pointed(m *sessionsv1.Message, path string) *sessionsv1.Message {
	out := proto.Clone(m).(*sessionsv1.Message)
	line, pointer := modelText(m), pointerLead+path
	if head, rule, ruled := strings.Cut(line, safetyRuleLead); ruled {
		line = head + pointer + safetyRuleLead + rule
	} else {
		line += pointer
	}
	out.Sent, out.Carriers = line, nil
	return out
}

// answering maps each tool result message to its nearest preceding matching ToolCall (using exact or pairing ID).
func answering(messages []*sessionsv1.Message) []*sessionsv1.ToolCall {
	seen := map[string]*sessionsv1.ToolCall{}
	out := make([]*sessionsv1.ToolCall, len(messages))
	for i, m := range messages {
		if id := m.GetToolCallId(); id != "" {
			out[i] = cmp.Or(seen[id], seen[pairingID(id)])
		}
		if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
			continue
		}
		for _, call := range m.GetToolCalls() {
			seen[call.GetId()] = call
			seen[pairingID(call.GetId())] = call
		}
	}
	return out
}

// readArchive returns the resolved archive path if call read an existing pruned archive, or "" otherwise.
func readArchive(cfg *config.Config, call *sessionsv1.ToolCall) string {
	if call == nil {
		return ""
	}
	var args map[string]any
	if json.Unmarshal([]byte(call.GetArguments()), &args) != nil {
		return ""
	}
	path, _ := args["path"].(string)
	if file := Archived(cfg, strings.TrimSpace(path)); file != "" {
		return filepath.ToSlash(file)
	}
	return ""
}

// writeArchive writes content exclusively to a new .json or .txt file under PrunedDir and verifies it byte-for-byte on disk.
// Returns the written file path, or "" if writing or verification failed.
func writeArchive(cfg *config.Config, content, session, tool, callID string) string {
	ext := "txt"
	if json.Valid([]byte(content)) {
		ext = "json"
	}
	folder := archiveFolder(cfg, PrunedDir)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		log.Warn().Msgf("Archive write to %s failed for a %s result: %v", PrunedDir, tool, err)
		return ""
	}
	sum := sha256.Sum256([]byte(callID))
	stem := fmt.Sprintf("%s_%s_%s_%s", session, time.Now().UTC().Format(archiveStamp), tool, hex.EncodeToString(sum[:])[:8])
	data := []byte(content)
	for n := range archiveNames {
		name := stem
		if n > 0 {
			name += "_" + strconv.Itoa(n)
		}
		path := filepath.Join(folder, resultFile(name, ext))
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			log.Warn().Msgf("Archive write to %s failed for %s: %v", PrunedDir, filepath.Base(path), err)
			return ""
		}
		_, err = file.Write(data)
		if closed := file.Close(); err == nil {
			err = closed
		}
		if err == nil && !landed(path, data) {
			err = errors.New("written bytes do not match original")
		}
		if err != nil {
			if removed := os.Remove(path); removed != nil && !errors.Is(removed, fs.ErrNotExist) {
				log.Warn().Msgf("Partial archive cleanup failed for %s: %v", path, removed)
			}
			log.Warn().Msgf("Archive write to %s failed for %s, keeping full result: %v", PrunedDir, filepath.Base(path), err)
			return ""
		}
		return path
	}
	log.Warn().Msgf("Archive write to %s found no free filename for %s result, keeping full result", PrunedDir, tool)
	return ""
}

// landed reports whether path exists on disk with exact byte-for-byte contents matching data.
func landed(path string, data []byte) bool {
	info, err := os.Stat(path)
	if err != nil || info.Size() != int64(len(data)) {
		return false
	}
	read, err := os.ReadFile(path)
	return err == nil && bytes.Equal(read, data)
}
