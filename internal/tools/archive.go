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
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const (
	// PrunedDir is the folder of the profile that the originals of pruned tool results are archived in.
	PrunedDir = "cache/pruned"
	// PrunedMarker is what every pointer at an archived original holds, so a scan of messages reads only the rows that hold it.
	PrunedMarker = PrunedDir + "/"
	// What stands between the line a pruned result is kept as and the path of its archived original
	pointerLead = " — full result: "
	// Code points a pruned line that points at its archive stays under
	pointerLine = 2_000
	// Names one archived original may take in one second: the stem, then the stem with a suffix from _1, the first free one taken
	archiveNames = 1_000
	// Stamp of the time an original was archived, in UTC
	archiveStamp = "20060102T150405Z"
	// Start of the skill safety rule a prune attaches to a pruned line, which the pointer goes before
	safetyRuleLead = "\n\n## Skill Safety Rule\n"
)

var (
	// A pointer at an archived original in a pruned line: the lead, then a path that ends in the folder and the file
	archivePointer = regexp.MustCompile(` — full result: [^\n]*cache/pruned/[A-Za-z0-9_.-]+`)
	// Path of an archived original, the only files a read pages as one
	archiveFile = regexp.MustCompile(`(?:^|[/\\])cache[/\\]pruned[/\\][^/\\]+\.(?:json|txt)$`)
	// A pointer at an archived original in a text, with its file name, the form every pointer is shown in
	prunedName = regexp.MustCompile(`cache/pruned/([A-Za-z0-9_.-]+)`)
	// File name an archived original can have
	archiveName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

// ArchivePointer reports whether a tool result is the line of a pruned result that names its archived original. Such a line is never
// pruned again, as the pointer is the only way back to the body.
func ArchivePointer(content string) bool {
	return strings.Contains(content, pointerLead) && utf8.RuneCountInString(content) < pointerLine && archivePointer.MatchString(content)
}

// ArchivePruned writes the original of every tool result that the prune changed, the text the model read, to the profile's folder of
// archived originals, checked byte for byte on disk, and points the pruned line at the file, before the skill safety rule when the line
// carries it. A result whose original already names its archive stays as the prune made it, and so does one whose pruned line still holds
// its whole text. A result of a call that read an archive points at that archive again. A result whose archive could not be written is put
// back whole, so no pruned line stands without its original on disk. It returns the rows, the paths written, which DiscardArchives removes
// when the prune is not committed, and how many results were put back.
func ArchivePruned(cfg *config.Config, session string, original, pruned []*sessionsv1.Message) ([]*sessionsv1.Message, []string, int) {
	calls := answering(original)
	rows := slices.Clone(pruned)
	var written []string
	reverted := 0
	for i := range min(len(original), len(pruned)) {
		before, after := original[i], pruned[i]
		body := modelText(before)
		// A pruned line that still holds the whole text, such as a result whose pictures alone were taken out, lost nothing to archive
		if before.GetRole() != sessionsv1.Role_ROLE_TOOL || after == nil || strings.Contains(modelText(after), strings.TrimSpace(body)) ||
			ArchivePointer(body) {
			continue
		}
		call := calls[i]
		if read := readArchive(cfg, call); read != "" {
			rows[i] = pointed(after, read)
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
		rows[i] = pointed(after, filepath.ToSlash(path))
	}
	return rows, written, reverted
}

// DiscardArchives removes the archived originals written for a prune that was not committed, which nothing points at. A file that can't be
// removed is left for the sweep, which takes it once it is old enough.
func DiscardArchives(paths []string) {
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Debug().Err(err).Msgf("The archived original %s stays for the sweep, because it could not be removed", path)
		}
	}
}

// PrunedArchive reports whether a path names an archived original, a .json or .txt file in a cache/pruned folder, which a read pages as
// ArchiveText lays it out.
func PrunedArchive(path string) bool {
	return archiveFile.MatchString(path)
}

// Archived returns the file of the profile's archived originals that a path names, ~ standing for the home folder: an absolute path to a
// file right in the folder, with a name an archive can have. Empty for any other path.
func Archived(cfg *config.Config, path string) string {
	if path == "" {
		return ""
	}
	named := filepath.Clean(fsx.ExpandHome(filepath.FromSlash(path)))
	if !filepath.IsAbs(named) || !archiveName.MatchString(filepath.Base(named)) {
		return ""
	}
	folder := fsx.Resolved(archiveFolder(cfg, PrunedDir))
	resolved := fsx.Resolved(named)
	if filepath.Dir(resolved) != folder || !archiveName.MatchString(filepath.Base(resolved)) {
		return ""
	}
	if info, err := os.Stat(resolved); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return resolved
}

// ArchiveText returns an archived original as a read pages it, nothing left out, and whether a long line was broken: a JSON archive as the
// text it wraps, a top-level array one item per line, and every line longer than width code points broken into lines of that width, so a
// read by offset and limit reaches every character of a one-line original.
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

// Text a JSON archive is read as: a top-level array printed one item per line with an indent of two, anything else laid out as its saved
// file would be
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

// Text of a message the model reads
func modelText(m *sessionsv1.Message) string {
	return cmp.Or(m.GetSent(), m.GetText())
}

// Copy of a pruned row whose line names the archived original at the path, the pointer before an attached skill safety rule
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

// The call each row answers, by its place: the nearest call before it of a reply with the row's call id, matched whole or by the half a
// result pairs on. A resumed history can repeat an id, so an older result never takes the arguments of a later call. nil for a row that
// answers none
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

// Shown path of the archive a call read back, when its path argument names one of the profile's archived originals: the original of its
// result is on disk already, so the pruned line points there again rather than at a copy of what was read. Empty for any other call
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

// Writes an original to the profile's folder of archived originals under the session, the time, the tool and a short sum of the call id,
// .json when it reads as JSON and .txt otherwise, created new so no earlier original is ever written over, then read back and compared
// byte for byte. The path, empty when it could not be written whole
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
			err = errors.New("the bytes on disk differ from the original")
		}
		if err != nil {
			if removed := os.Remove(path); removed != nil && !errors.Is(removed, fs.ErrNotExist) {
				log.Warn().Msgf("Partial archive cleanup failed for %s: %v", path, removed)
			}
			log.Warn().Msgf("Archive write to %s failed for %s, so the result is kept whole: %v", PrunedDir, filepath.Base(path), err)
			return ""
		}
		return path
	}
	log.Warn().Msgf("Archive write to %s found no free name for a %s result, so the result is kept whole", PrunedDir, tool)
	return ""
}

// Whether the file holds exactly the bytes: its size first, then the bytes
func landed(path string, data []byte) bool {
	info, err := os.Stat(path)
	if err != nil || info.Size() != int64(len(data)) {
		return false
	}
	read, err := os.ReadFile(path)
	return err == nil && bytes.Equal(read, data)
}
