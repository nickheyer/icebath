package tools

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Marks of the block that stands in for a tool result saved to a file
const (
	SpillTag      = "<persisted-output>"
	spillCloseTag = "</persisted-output>"
	// Folder of the profile results are saved in
	SpillDir = "cache/spillover"
	// Name of that folder, which every pointer at a saved result holds, so a scan of messages reads only the rows that hold it
	SpillMarker = "spillover"
)

const (
	defaultResultChars  = 100_000
	defaultTurnChars    = 200_000
	defaultPreviewChars = 1500
	// Shares of the window, in characters, one result and all the results of a reply may take, and the least each may
	resultWindowShare = 0.15
	turnWindowShare   = 0.30
	minResultChars    = 8000
	minTurnChars      = 16000
	charsPerToken     = 4
	// Characters of a result's call id a file name keeps
	maxStem = 120
	// Shortest time a saved result is kept
	spillAgeFloor = 24 * time.Hour
	// Least code points of a command's output the preview of its saved result ends with, and the room its line of what was left out takes
	previewTail  = 400
	previewSlack = 96
)

// Size of a result kept in the session whatever its size, as read_file has to avoid saving what it reads back from a saved result
const Unlimited = math.MaxInt

// What a file name of a saved result can't hold
var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// A file name a saved result can have, the only kind the collection removes
var spillSafe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// A pointer at a saved result in a text, with its file name: the folder name, then a slash or a run of backslashes, so a Windows path
// counts as it is and escaped inside JSON text, then the name
var spillName = regexp.MustCompile(SpillMarker + `(?:/|\\+)([A-Za-z0-9_.-]+)`)

// How much of its tool results a turn keeps in the session before the rest is saved to files: one result, all the results of a reply, the
// preview a saved one keeps, and one result of an MCP tool
type Budget struct {
	Result  int
	Turn    int
	Preview int
	MCP     int
}

// Budget for a window of that many tokens, the defaults capped to shares of it and floored. The defaults when the window is not known
func BudgetFor(cfg *config.Config, window int) Budget {
	mcp := cfg.GetInt(toolsconfig.BudgetMCPResult)
	if window <= 0 {
		return Budget{Result: defaultResultChars, Turn: defaultTurnChars, Preview: defaultPreviewChars, MCP: mcp}
	}
	chars := float64(window * charsPerToken)
	return Budget{
		Result:  max(minResultChars, min(int(chars*resultWindowShare), defaultResultChars)),
		Turn:    max(minTurnChars, min(int(chars*turnWindowShare), defaultTurnChars)),
		Preview: defaultPreviewChars,
		MCP:     mcp,
	}
}

// Largest result of the tool the session keeps: none for a tool that declares no limit, the MCP size for a tool of an MCP server, the
// tool's own when smaller
func (b Budget) Threshold(def Def) int {
	switch {
	case def.MaxResultChars < 0:
		return Unlimited
	case def.MCP != "":
		return min(b.MCP, b.Result)
	case def.MaxResultChars > 0:
		return min(def.MaxResultChars, b.Result)
	}
	return b.Result
}

// Folder the profile's saved results are in
func spillFolder(cfg *config.Config) string {
	return archiveFolder(cfg, SpillDir)
}

// Folder of the profile's files under the dir, SpillDir or PrunedDir
func archiveFolder(cfg *config.Config, dir string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(dir))
}

// File name of a result by its call id, made safe and short
func spillFile(id string) string {
	return resultFile(id, "txt")
}

// File name with the extension of a stem, such as a result's call id, made safe and short: a stem that had to change or is too long is
// cut and given the first 12 hex digits of its SHA-256
func resultFile(id, ext string) string {
	raw := cmp.Or(id, "tool_result")
	stem := strings.Trim(unsafeName.ReplaceAllString(raw, "_"), "._-")
	changed := stem != raw
	if stem == "" {
		stem = "tool_result"
	}
	if changed || len(stem) > maxStem {
		sum := sha256.Sum256([]byte(raw))
		stem = strings.TrimRight(stem[:min(len(stem), maxStem)], "._-")
		stem = cmp.Or(stem, "tool_result") + "_" + hex.EncodeToString(sum[:])[:12]
	}
	return stem + "." + ext
}

// Start of a text cut at its last line break within the limit, and whether more follows
func Excerpt(content string, limit int) (string, bool) {
	if utf8.RuneCountInString(content) <= limit {
		return content, false
	}
	head := strs.Head(content, limit)
	if cut := strings.LastIndex(head, "\n"); cut >= 0 && utf8.RuneCountInString(head[:cut]) > limit/2 {
		return head[:cut+1], true
	}
	return head, true
}

// A result as its saved file lays it out: the text it wraps, the metadata before and after it, and whether it is a command's output
type page struct {
	text, lead, trail string
	command           bool
}

// The saved file's whole text
func (p page) content() string {
	return p.lead + p.text + p.trail
}

// A result split into the text it wraps and its metadata, so a read by offset and limit pages through the text, nothing dropped. An MCP
// result envelope gives its text with the structured content and metadata after it. Any other JSON object gives its longest text value
// when that holds a line break and no NUL and is at least half the result, its other plain values in a block before it and its objects
// and lists in a block after it. Anything else is kept whole
func pageable(content string) page {
	keys, payload := objectOf(content)
	if len(keys) == 0 {
		return page{text: content}
	}
	if _, ok := payload["result"]; !ok || slices.ContainsFunc(keys, func(key string) bool {
		return key != "result" && key != "structuredContent" && key != "_meta"
	}) {
		return toolPage(content, keys, payload)
	}
	var text string
	if json.Unmarshal(payload["result"], &text) != nil || text == "" {
		return page{text: content}
	}
	extras := map[string]json.RawMessage{}
	for key, value := range payload {
		if key != "result" {
			extras[key] = value
		}
	}
	if len(extras) == 0 {
		return page{text: text}
	}
	metadata, ok := metadataJSON(extras)
	if !ok {
		return page{text: text}
	}
	return page{text: text, trail: "\n\n<mcp-result-metadata>\n" + metadata + "\n</mcp-result-metadata>\n"}
}

// The page of a JSON object a tool returned, the content whole when no text value of it is the body
func toolPage(content string, keys []string, payload map[string]json.RawMessage) page {
	body, text, found := "", "", false
	for _, key := range keys {
		value, ok := textOf(payload[key])
		if ok && (!found || utf8.RuneCountInString(value) > utf8.RuneCountInString(text)) {
			body, text, found = key, value, true
		}
	}
	if !found || !strings.Contains(text, "\n") || strings.Contains(text, "\x00") ||
		float64(utf8.RuneCountInString(text)) < float64(utf8.RuneCountInString(content))/2 {
		return page{text: content}
	}
	field, err := json.Marshal(body)
	if err != nil {
		return page{text: content}
	}
	header, trailer := map[string]json.RawMessage{"text_field": field}, map[string]json.RawMessage{}
	for _, key := range keys {
		if key == body {
			continue
		}
		if value := bytes.TrimSpace(payload[key]); len(value) > 0 && (value[0] == '{' || value[0] == '[') {
			trailer[key] = payload[key]
		} else {
			header[key] = payload[key]
		}
	}
	lead, ok := metadataJSON(header)
	if !ok {
		return page{text: content}
	}
	out := page{text: text, lead: "<tool-result-metadata>\n" + lead + "\n</tool-result-metadata>\n\n"}
	_, out.command = payload["exit_code"]
	if len(trailer) > 0 {
		trail, ok := metadataJSON(trailer)
		if !ok {
			return page{text: content}
		}
		out.trail = "\n\n<tool-result-metadata>\n" + trail + "\n</tool-result-metadata>\n"
	}
	return out
}

// The text a JSON value is, false for a value of any other kind, null included
func textOf(value json.RawMessage) (string, bool) {
	var text string
	trimmed := bytes.TrimSpace(value)
	if len(trimmed) == 0 || trimmed[0] != '"' || json.Unmarshal(trimmed, &text) != nil {
		return "", false
	}
	return text, true
}

// Keys of a JSON object in the order it gives them, each once, and its values by key. None for a text that is no JSON object or one of
// no key
func objectOf(content string) ([]string, map[string]json.RawMessage) {
	var payload map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &payload) != nil || len(payload) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(strings.NewReader(content))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, nil
	}
	var keys []string
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, nil
		}
		var skipped json.RawMessage
		if decoder.Decode(&skipped) != nil {
			return nil, nil
		}
		if key, _ := token.(string); !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys, payload
}

// Values as an indented JSON object, keys sorted, text left unescaped
func metadataJSON(values map[string]json.RawMessage) (string, bool) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", " ")
	if encoder.Encode(values) != nil {
		return "", false
	}
	return strings.TrimSuffix(out.String(), "\n"), true
}

// Preview of a saved result: for a command's output too long to show whole, its metadata, its start cut at a line break, a line of how
// much was left out and its end, so the error line a failed build ends with is shown. Otherwise the start of the file cut at its last line
// break within the limit. Whether more follows
func previewOf(p page, limit int) (string, bool) {
	whole := func() (string, bool) { return Excerpt(p.content(), limit) }
	if !p.command {
		return whole()
	}
	output, lead := []rune(p.text), utf8.RuneCountInString(p.lead)
	if len(output) <= limit-lead {
		return whole()
	}
	tail := output[len(output)-min(len(output), max(previewTail, (limit-lead)/5)):]
	if len(tail) == 0 {
		return whole()
	}
	if at := slices.Index(tail[:len(tail)-1], '\n'); at >= 0 {
		tail = tail[at+1:]
	}
	budget := limit - lead - len(tail) - previewSlack
	if budget <= 0 || len(output)-len(tail) <= budget {
		return whole()
	}
	head := output[:budget]
	last := -1
	for at, r := range head {
		if r == '\n' {
			last = at
		}
	}
	if last > budget/2 {
		head = head[:last+1]
	}
	hidden := len(output) - len(head) - len(tail)
	return p.lead + string(head) + fmt.Sprintf("\n[... %s chars elided ...]\n", strs.Thousands(hidden)) + string(tail), true
}

// spillSizeLead, spillPathLead and spillPreviewLead start the lines in a saved result's block that give its size, its file, and the start
// the model got
const (
	spillSizeLead    = "This tool result was too large ("
	spillPathLead    = "Full output saved to: "
	spillPreviewLead = "Preview (first "
)

// Saved returns a saved result's file, its size in words such as 1.2 MB, and the start the model got, all read from the block in its place.
// A result the session kept in full gives false.
func Saved(result string) (path, size, preview string, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(result), SpillTag+"\n")
	if !found {
		return "", "", "", false
	}
	for line := range strings.SplitSeq(rest, "\n") {
		if named, ok := strings.CutPrefix(line, spillPathLead); ok {
			path = strings.TrimSpace(named)
		}
		if sized, ok := strings.CutPrefix(line, spillSizeLead); ok {
			_, size, _ = strings.Cut(strings.TrimSuffix(sized, ")."), ", ")
		}
		if path != "" && size != "" {
			break
		}
	}
	if at := strings.Index(rest, "\n"+spillPreviewLead); at >= 0 {
		preview = rest[at+1:]
		if _, after, cut := strings.Cut(preview, "):\n"); cut {
			preview = after
		}
		preview = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(preview, spillCloseTag), "\n"), "\n...")
	}
	return path, size, preview, path != ""
}

// Block that stands in for a saved result: its size, where it is and how to read it, and its start
func spilledBlock(preview string, more bool, size int, path string) string {
	kb := float64(size) / 1024
	human := fmt.Sprintf("%.1f KB", kb)
	if kb >= 1024 {
		human = fmt.Sprintf("%.1f MB", kb/1024)
	}
	tail := ""
	if more {
		tail = "\n..."
	}
	return SpillTag + "\n" +
		fmt.Sprintf(spillSizeLead+"%s characters, %s).\n", strs.Thousands(size), human) +
		fmt.Sprintf(spillPathLead+"%s\n", path) +
		"Use the read_file tool with offset and limit to access specific sections of this output.\n" +
		"Recovery: page through the saved file with read_file (offset/limit) or " +
		"process it with execute_code. Do NOT re-request the same data from the " +
		"remote API: the archive is kept while this session's transcript references " +
		"it. If it is missing, inspect the current state before retrying, since the call " +
		"that produced it may already have taken effect.\n\n" +
		fmt.Sprintf(spillPreviewLead+"%d chars):\n", utf8.RuneCountInString(preview)) +
		preview + tail + "\n" + spillCloseTag
}

// Writes the text to the profile's folder of saved results, checked whole on disk. The path, empty when it could not be written
func writeSpill(cfg *config.Config, content, name string) string {
	dir := spillFolder(cfg)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Warn().Msgf("Spillover write failed for %s: %v", name, err)
		return ""
	}
	path := filepath.Join(dir, name)
	data := []byte(content)
	if err := fsx.Write(path, data, 0o644); err != nil {
		log.Warn().Msgf("Spillover write failed for %s: %v", name, err)
		return ""
	}
	if st, err := os.Stat(path); err != nil || st.Size() != int64(len(data)) {
		log.Warn().Msgf("The spillover write for %s lost bytes, so the archive is dropped", name)
		os.Remove(path)
		return ""
	}
	return path
}

// Saves a text a tool keeps aside for the model to page, such as the whole output of a script, in the profile's folder of saved results
// under the name, where the sweep deletes it once no transcript names it: its path, empty when it could not be written
func Save(cfg *config.Config, content, name string) string {
	return writeSpill(cfg, content, spillFile(name))
}

// Path of a saved result, of the tools' or of a command's spilled output, of an archived original of a pruned result, or of the folder
// results were saved to before
var archive = regexp.MustCompile(`(?:^|[/\\])(?:spillover|icebath-results|terminal-output|pruned)[/\\][^/\\]+$`)

// Hint for a path that is missing when it is that of a saved result or of an archived original, which the sweep pruned or its session took
// with it. Empty otherwise
func Expired(path string) string {
	if !archive.MatchString(path) {
		return ""
	}
	return "This was a persisted tool result archive and it has expired (pruned with its session or by the cache sweep), so the full output is no " +
		"longer recoverable. Inspect the current state before re-running the original tool, since the call that produced it may already have " +
		"taken effect."
}

// Spill returns the session's copy of a result for the model: the text when it fits the threshold, otherwise a block pointing at its saved
// file, with its start. The threshold and the preview are the Budget that keeps one result, and all of a reply's results, to a share of
// the model's context window. The block tells the model the full size, the file and how to page through it with read_file. A result that
// could not be saved keeps its start with a note that says it was cut.
func Spill(env *Env, content, tool, id string, threshold, preview int) string {
	if threshold == Unlimited || utf8.RuneCountInString(content) <= threshold {
		return content
	}
	laid := pageable(content)
	saved := laid.content()
	head, more := previewOf(laid, preview)
	if path := writeSpill(env.Config, saved, spillFile(id)); path != "" {
		shown := path
		if env.Visible != nil {
			shown = env.Visible(path)
		}
		suffix := ""
		if shown != path {
			suffix = " [host: " + path + "]"
		}
		log.Info().Msgf("Persisted large tool result: %s (%s, %d chars -> %s%s)", tool, id, utf8.RuneCountInString(saved), shown, suffix)
		return spilledBlock(head, more, utf8.RuneCountInString(saved), shown)
	}
	log.Info().Msgf("Inline-truncating large tool result: %s (%d chars, no sandbox write)", tool, utf8.RuneCountInString(content))
	return fmt.Sprintf("%s\n\n[Truncated: tool response was %s chars. Full output could not be saved to sandbox.]", head, strs.Thousands(utf8.RuneCountInString(content)))
}

// SpillNames returns the names of the saved results and of the archived originals of pruned results that the texts point at, each once,
// in the order they first appear: the file name of a saved result, and PrunedMarker with the file name of an archived original. A pointer
// at a command's output or at a result saved inside a sandbox's own folder names none, and a name that would step out of its folder is left
// out (upstream session_rules/media.py archive_refs_in_text and retirement_candidates_in_text). A row holds such a pointer only when its
// text holds SpillMarker or PrunedMarker.
func SpillNames(texts ...string) []string {
	type pointer struct {
		at         int
		file, name string
	}
	var names []string
	seen := map[string]bool{}
	for _, text := range texts {
		var found []pointer
		for _, match := range spillName.FindAllStringSubmatchIndex(text, -1) {
			file := text[match[2]:match[3]]
			found = append(found, pointer{at: match[0], file: file, name: file})
		}
		for _, match := range prunedName.FindAllStringSubmatchIndex(text, -1) {
			file := text[match[2]:match[3]]
			found = append(found, pointer{at: match[0], file: file, name: PrunedMarker + file})
		}
		slices.SortStableFunc(found, func(a, b pointer) int { return a.at - b.at })
		for _, p := range found {
			if p.file == "." || p.file == ".." || seen[p.name] {
				continue
			}
			seen[p.name] = true
			names = append(names, p.name)
		}
	}
	return names
}

// Archives is what the collection of saved results reads and writes in the session store: the names that the messages still point at,
// and the candidates that the deletes of sessions recorded.
type Archives interface {
	// SpillReferences returns the names SpillNames reads from every message of any session that points at a saved result or an archived
	// original, in its text or in the text sent for it, read over every row of every profile with no cap.
	SpillReferences(ctx context.Context) (map[string]bool, error)
	// RetiredSpill returns, by the key of each candidate, the name of each saved result that a removed session pointed at, which the
	// collection has not taken yet.
	RetiredSpill(ctx context.Context) (map[string]string, error)
	// ForgetSpill deletes the candidates with the keys, once the collection took them.
	ForgetSpill(ctx context.Context, keys []string) error
}

// CollectSpill removes the saved results that removed sessions pointed at and that no message of the store points at any more, then
// forgets their candidates. A candidate whose name a message still points at, in any letter case, is forgotten with its file kept, as a
// later delete of that message's session records it again. A result is saved under the profile its session was on, and a session moved
// to another profile still points there, so the file is removed from the folder of saved results of every profile, and a candidate that
// names an archived original, PrunedMarker and its file name, from the folder of archived originals of every profile. When the candidates,
// the names the messages point at or the profiles can't be read, every file and candidate stays, and a file that can't be removed keeps
// its candidate for the next collection (upstream session_retention.py collect_retired_spillover).
func CollectSpill(ctx context.Context, cfg *config.Config, store Archives) {
	retired, err := store.RetiredSpill(ctx)
	if err != nil {
		log.Debug().Err(err).Msg("The saved tool results of removed sessions were kept, because their records could not be read")
		return
	}
	if len(retired) == 0 {
		return
	}
	profiles, listed := profileFolders(cfg)
	if !listed {
		log.Debug().Msg("The saved tool results of removed sessions were kept, because the profile folders could not be listed")
		return
	}
	referenced, err := store.SpillReferences(ctx)
	if err != nil {
		log.Debug().Err(err).Msg("The saved tool results of removed sessions were kept, because the messages that point at them could not be read")
		return
	}
	named := anyCase(referenced)
	spilled, pruned := within(profiles, SpillDir), within(profiles, PrunedDir)
	var taken []string
	for _, key := range slices.Sorted(maps.Keys(retired)) {
		name := retired[key]
		folders, file := spilled, name
		if rest, ok := strings.CutPrefix(name, PrunedMarker); ok {
			folders, file = pruned, rest
		}
		if named[strings.ToLower(name)] || removeSpill(folders, file) {
			taken = append(taken, key)
		}
	}
	if err := store.ForgetSpill(ctx, taken); err != nil {
		log.Debug().Err(err).Msg("The records of collected tool results stay until the next collection, because they could not be deleted")
		return
	}
	if left := len(retired) - len(taken); left > 0 {
		log.Debug().Msgf("Collected the saved tool results of removed sessions, %s kept for the next collection", strs.Count(left, "file"))
	}
}

// anyCase returns the names in lower case. A file system that matches names in any letter case, as those of Windows and macOS do by
// default, opens one file for a name a message gives in other letters, so a file is kept while any message names it in any case
func anyCase(names map[string]bool) map[string]bool {
	out := make(map[string]bool, len(names))
	for name := range names {
		out[strings.ToLower(name)] = true
	}
	return out
}

// profileFolders returns the folder of every profile, and false when the profiles can't be listed. The folders of the profiles sit side by
// side, so they are listed from the parent of the folder of the profile of cfg, and none is there when that parent is missing
func profileFolders(cfg *config.Config) ([]string, bool) {
	profile := cfg.Profile()
	if profile == "" {
		return nil, false
	}
	entries, err := os.ReadDir(filepath.Dir(cfg.ProfileDir(profile)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, true
	}
	if err != nil {
		return nil, false
	}
	var folders []string
	for _, entry := range entries {
		if entry.IsDir() && config.Named(entry.Name()) {
			folders = append(folders, cfg.ProfileDir(entry.Name()))
		}
	}
	return folders, true
}

// The folder under the dir of each profile folder
func within(profiles []string, dir string) []string {
	folders := make([]string, len(profiles))
	for i, profile := range profiles {
		folders[i] = filepath.Join(profile, filepath.FromSlash(dir))
	}
	return folders
}

// removeSpill removes the saved result with the name from each folder and reports whether none is left behind. A missing file, a name no
// saved result can have and anything there that is neither a file nor a link leave nothing to remove; a file that can't be removed is left
// behind
func removeSpill(folders []string, name string) bool {
	if !spillSafe.MatchString(name) || name == "." || name == ".." {
		return true
	}
	gone := true
	for _, folder := range folders {
		path := filepath.Join(folder, name)
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			gone = false
			continue
		case !info.Mode().IsRegular() && info.Mode()&fs.ModeSymlink == 0:
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			gone = false
		}
	}
	return gone
}

// Collector runs CollectSpill in the background after sessions are removed, one run at a time: a removal that commits while a run goes
// asks for one more run once it ends, so a burst of deletes reads the store twice at most. The zero value is ready to use.
type Collector struct {
	mu sync.Mutex
	// A run goes now, and one more is asked for after it
	running, again bool
	// The settings and the store that the next run reads, the latest given
	cfg   *config.Config
	store Archives
	// Close ran, so no run starts again
	closed bool
	// The run that goes, which Close waits for
	runs sync.WaitGroup
}

// Collect starts a collection of the store's saved results of removed sessions in the background, or asks the run that goes for one
// more. The runs end early once ctx ends, and after Close it does nothing.
func (c *Collector) Collect(ctx context.Context, cfg *config.Config, store Archives) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || ctx.Err() != nil {
		return
	}
	c.cfg, c.store = cfg, store
	if c.running {
		c.again = true
		return
	}
	c.running = true
	c.runs.Add(1)
	go c.run(ctx)
}

// run collects until no run is asked for any more, Close ran or ctx ended
func (c *Collector) run(ctx context.Context) {
	defer c.runs.Done()
	for {
		c.mu.Lock()
		cfg, store := c.cfg, c.store
		c.again = false
		c.mu.Unlock()
		CollectSpill(ctx, cfg, store)
		c.mu.Lock()
		if !c.again || c.closed || ctx.Err() != nil {
			c.running = false
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()
	}
}

// Close keeps any collection from starting and waits for the one that goes.
func (c *Collector) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.runs.Wait()
	return nil
}

// Sweep deletes the profile's saved results and archived originals of pruned results older than the retention, at least a day, that no
// message of the store points at any more in any letter case, and returns how many went. The names the messages point at are read once for
// both folders, over every session, profile and row, and only when a file is old enough; when they can't be read every file stays
// (upstream tools/results.py cleanup_spillover_cache).
func Sweep(ctx context.Context, cfg *config.Config, retention time.Duration, store Archives) int {
	type file struct{ path, name string }
	cutoff := time.Now().Add(-max(retention, spillAgeFloor))
	var expired []file
	for _, dir := range []string{SpillDir, PrunedDir} {
		folder := archiveFolder(cfg, dir)
		entries, err := os.ReadDir(folder)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
				continue
			}
			name := entry.Name()
			if dir == PrunedDir {
				name = PrunedMarker + name
			}
			expired = append(expired, file{path: filepath.Join(folder, entry.Name()), name: name})
		}
	}
	if len(expired) == 0 {
		return 0
	}
	referenced, err := store.SpillReferences(ctx)
	if err != nil {
		log.Debug().Err(err).Msg("The expired saved tool results were kept, because the messages that point at them could not be read")
		return 0
	}
	named := anyCase(referenced)
	removed := 0
	for _, f := range expired {
		if !named[strings.ToLower(f.name)] && os.Remove(f.path) == nil {
			removed++
		}
	}
	if removed > 0 {
		log.Debug().Msgf("Pruned %s", strs.Count(removed, "expired spillover file"))
	}
	return removed
}
