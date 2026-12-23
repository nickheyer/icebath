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
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Spillover wrapper tags and profile cache directory constants.
const (
	SpillTag      = "<persisted-output>"
	spillCloseTag = "</persisted-output>"
	// Profile subdirectory for spilled tool outputs.
	SpillDir = "cache/spillover"
	// Substring marker used to scan messages for spillover file references.
	SpillMarker = "spillover"
)

const (
	defaultResultChars  = 100_000
	defaultTurnChars    = 200_000
	defaultPreviewChars = 1500
	// Context-window character shares and floors for single-result and per-turn budgets.
	resultWindowShare = 0.15
	turnWindowShare   = 0.30
	minResultChars    = 8000
	minTurnChars      = 16000
	charsPerToken     = 4
	// Maximum call-ID prefix length kept in spillover filenames.
	maxStem = 120
	// Minimum retention age for spillover cleanup.
	spillAgeFloor = 24 * time.Hour
	// Minimum trailing runes shown in command spillover previews and budget reserved for the ellipsis line.
	previewTail  = 400
	previewSlack = 96
)

// Unlimited disables spillover truncation (used for tools such as read_file that page archived results).
const Unlimited = math.MaxInt

// Characters disallowed in spillover filenames.
var unsafeName = lazyRegexp(`[^A-Za-z0-9_.-]+`)

// Valid spillover filename pattern permitted for deletion.
var spillSafe = lazyRegexp(`^[A-Za-z0-9_.-]+$`)

// Matches a spillover filename after the spillover directory marker (handling forward slashes and escaped backslashes).
var spillName = lazyRegexp(SpillMarker + `(?:/|\\+)([A-Za-z0-9_.-]+)`)

// Budget defines character thresholds for keeping tool results inline vs. spilling them to disk.
type Budget struct {
	Result  int
	Turn    int
	Preview int
	MCP     int
}

// BudgetFor computes tool-result spillover budgets scaled to window (or defaults if window <= 0).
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

// Threshold returns the maximum inline character count for def under this budget.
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

// spillFolder returns the spillover directory for cfg's profile.
func spillFolder(cfg *config.Config) string {
	return archiveFolder(cfg, SpillDir)
}

// archiveFolder returns the profile-scoped subdirectory for dir (SpillDir or PrunedDir).
func archiveFolder(cfg *config.Config, dir string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(dir))
}

// spillFile builds a sanitized .txt filename from a call ID.
func spillFile(id string) string {
	return resultFile(id, "txt")
}

// resultFile builds a sanitized filename "<stem>.<ext>", appending a 12-hex SHA-256 suffix when id was modified or exceeded maxStem.
func resultFile(id, ext string) string {
	raw := cmp.Or(id, "tool_result")
	stem := strings.Trim(unsafeName().ReplaceAllString(raw, "_"), "._-")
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

// Excerpt truncates content to limit runes, preferring a newline boundary in the second half, and reports whether text was cut.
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

// page holds a spillover result unwrapped into body text and optional metadata header/trailer blocks.
type page struct {
	text, lead, trail string
	command           bool
}

// content returns the complete text written to the spillover file.
func (p page) content() string {
	return p.lead + p.text + p.trail
}

// pageable extracts the primary text body and metadata blocks from MCP envelopes or large JSON objects so read_file can page cleanly.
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

// toolPage unwraps the longest multiline string field from a JSON tool object if it accounts for at least half the payload.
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

// textOf unmarshals a JSON string token, returning false for non-string values.
func textOf(value json.RawMessage) (string, bool) {
	var text string
	trimmed := bytes.TrimSpace(value)
	if len(trimmed) == 0 || trimmed[0] != '"' || json.Unmarshal(trimmed, &text) != nil {
		return "", false
	}
	return text, true
}

// objectOf parses content as a JSON object and returns its deduplicated keys in order alongside raw field values.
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

// metadataJSON encodes values as indented JSON with unescaped HTML.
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

// previewOf formats the inline preview for a spilled result; command outputs include both head and tail around an elided marker.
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

// Line prefixes in a spilled-output block used by Saved to parse path, size, and preview.
const (
	spillSizeLead    = "This tool result was too large ("
	spillPathLead    = "Full output saved to: "
	spillPreviewLead = "Preview (first "
)

// Saved parses a spilled-output wrapper block into its file path, formatted size, and preview text; returns false if inline.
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

// spilledBlock formats the model-facing notice pointing to a spilled output file.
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

// writeSpill writes content to SpillDir/name and reads it back byte for byte, returning "" on failure so a partially flushed file
// is never named as the full output.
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
	if !landed(path, data) {
		log.Warn().Msgf("Spillover write for %s is not lossless, removing the archive", name)
		os.Remove(path)
		return ""
	}
	return path
}

// Sandbox reaches the terminal environment a session's tools run in when that environment does not share the host's files.
type Sandbox interface {
	// Hosted returns the identity of the hosted sandbox the profile's agent owns, or "" outside a hosted profile.
	Hosted() string
	// Readable reports whether a file at path can be read inside the sandbox.
	Readable(ctx context.Context, path string) bool
	// Store writes content to name inside the sandbox's private results folder, verifies the size that landed, and returns the
	// path the sandbox reads it at.
	Store(ctx context.Context, name, content string) (string, error)
	// Fetch copies the regular file at path, which has to lie directly in the sandbox's private results folder where Store writes, to
	// local on this computer, at most max bytes. A path anywhere else, one the sandbox resolves through a link and a withheld file
	// are refused, and a file that is not there answers an error that matches fs.ErrNotExist.
	Fetch(ctx context.Context, path, local string, max int) error
}

// Longest a spillover spends probing or writing inside a sandbox before falling back to inline truncation.
const sandboxWait = 45 * time.Second

// Save writes content to a named file under SpillDir so tools (such as execute_code) can expose large outputs for paging.
func Save(cfg *config.Config, content, name string) string {
	return writeSpill(cfg, content, spillFile(name))
}

// Matches spillover or pruned-archive paths that may expire over time.
var archive = lazyRegexp(`(?:^|[/\\])(?:spillover|icebath-results|terminal-output|pruned)[/\\][^/\\]+$`)

// Expired returns a recovery hint if path looks like a missing spillover or pruned archive, or "" otherwise.
func Expired(path string) string {
	if !archive().MatchString(path) {
		return ""
	}
	return "This was a persisted tool result archive and it has expired (pruned with its session or by the cache sweep), so the full output is no " +
		"longer recoverable. Inspect the current state before re-running the original tool, since the call that produced it may already have " +
		"taken effect."
}

// Spill returns content unchanged if within threshold, or saves it and returns a preview wrapper block naming the saved file.
//
// A hosted profile writes straight into its agent's own sandbox, under a name that carries the sandbox identity, and nothing lands
// on this host. Otherwise the host copy under SpillDir is the canonical home: a session on host files references it directly, and a
// sandboxed session references the path the sandbox reads it at when a probe confirms it can, else writes a copy into the sandbox.
// Every path falls back to inline truncation when no write location succeeds.
func Spill(env *Env, content, tool, id string, threshold, preview int) string {
	return SpillContext(context.Background(), env, content, tool, id, threshold, preview)
}

// SpillContext is Spill bound to ctx: a cancelled call stops probing or writing inside the session's sandbox and falls back to inline
// truncation instead of finishing the sandbox work.
func SpillContext(ctx context.Context, env *Env, content, tool, id string, threshold, preview int) string {
	if threshold == Unlimited || utf8.RuneCountInString(content) <= threshold {
		return content
	}
	laid := pageable(content)
	saved := laid.content()
	head, more := previewOf(laid, preview)
	size := utf8.RuneCountInString(saved)
	persisted := func(path, suffix string) string {
		log.Info().Msgf("Persisted large tool result: %s (%s, %d chars -> %s%s)", tool, id, size, path, suffix)
		return spilledBlock(head, more, size, path)
	}
	inline := func() string {
		log.Info().Msgf("Inline-truncating large tool result: %s (%d chars, no sandbox write)", tool, utf8.RuneCountInString(content))
		return fmt.Sprintf("%s\n\n[Truncated: tool response was %s chars. Full output could not be saved to sandbox.]", head,
			strs.Thousands(utf8.RuneCountInString(content)))
	}
	ctx, cancel := context.WithTimeout(ctx, sandboxWait)
	defer cancel()
	if env.Hosted() {
		// Nothing lands on this computer for a hosted profile: without its own sandbox to write into, the result is truncated inline.
		key := ""
		if env.Sandbox != nil {
			key = env.Sandbox.Hosted()
		}
		if key == "" {
			log.Warn().Msgf("Refused to persist %s outside the hosted agent's own sandbox", id)
			return inline()
		}
		sum := sha256.Sum256([]byte(key))
		path, err := env.Sandbox.Store(ctx, hex.EncodeToString(sum[:])[:16]+"-"+spillFile(id), saved)
		if err != nil {
			log.Warn().Err(err).Msgf("Sandbox write failed for %s", id)
			return inline()
		}
		return persisted(path, "")
	}
	host := writeSpill(env.Config, saved, spillFile(id))
	shown := host
	if host != "" && env.Visible != nil {
		shown = env.Visible(host)
	}
	suffix := ""
	if shown != host {
		suffix = " [host: " + host + "]"
	}
	if env.Sandbox == nil {
		if host == "" {
			return inline()
		}
		return persisted(shown, suffix)
	}
	if host != "" && env.Sandbox.Readable(ctx, shown) {
		return persisted(shown, suffix)
	}
	path, err := env.Sandbox.Store(ctx, spillFile(id), saved)
	if err != nil {
		log.Warn().Err(err).Msgf("Sandbox write failed for %s", id)
		return inline()
	}
	return persisted(path, "")
}

// SpillNames extracts deduplicated spillover filenames and PrunedMarker-prefixed archive names referenced in texts,
// in first-appearance order, ignoring "." and "..".
func SpillNames(texts ...string) []string {
	type pointer struct {
		at         int
		file, name string
	}
	var names []string
	seen := map[string]bool{}
	prunedPattern := prunedName()
	spillPattern := spillName()
	for _, text := range texts {
		var found []pointer
		for _, match := range spillPattern.FindAllStringSubmatchIndex(text, -1) {
			file := text[match[2]:match[3]]
			found = append(found, pointer{at: match[0], file: file, name: file})
		}
		for _, match := range prunedPattern.FindAllStringSubmatchIndex(text, -1) {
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

// Archives provides session-store queries and cleanup hooks for spillover and pruned-archive garbage collection.
type Archives interface {
	// SpillReferences returns all archive names still referenced across all profiles and messages.
	SpillReferences(ctx context.Context) (map[string]bool, error)
	// RetiredSpill returns pending archive filenames from deleted sessions, keyed by retirement record ID.
	RetiredSpill(ctx context.Context) (map[string]string, error)
	// ForgetSpill deletes processed retirement records by key.
	ForgetSpill(ctx context.Context, keys []string) error
}

// CollectSpill deletes retired spillover and pruned-archive files across all profiles when no remaining message references them
// (case-insensitively), then removes their retirement records. Failed reads or removals leave files and records intact for the next run.
func CollectSpill(ctx context.Context, cfg *config.Config, store Archives) {
	retired, err := store.RetiredSpill(ctx)
	if err != nil {
		log.Debug().Err(err).Msg("Keeping retired spillover files: failed to read retired records")
		return
	}
	if len(retired) == 0 {
		return
	}
	profiles, listed := profileFolders(cfg)
	if !listed {
		log.Debug().Msg("Keeping retired spillover files: failed to list profile directories")
		return
	}
	referenced, err := store.SpillReferences(ctx)
	if err != nil {
		log.Debug().Err(err).Msg("Keeping retired spillover files: failed to read session references")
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
		log.Debug().Err(err).Msg("Retaining collected spillover records for next sweep: delete failed")
		return
	}
	if left := len(retired) - len(taken); left > 0 {
		log.Debug().Msgf("Collected retired spillover files (%s retained for next sweep)", strs.Count(left, "file"))
	}
}

// anyCase lowercases all keys in names for case-insensitive matching on Windows/macOS filesystems.
func anyCase(names map[string]bool) map[string]bool {
	out := make(map[string]bool, len(names))
	for name := range names {
		out[strings.ToLower(name)] = true
	}
	return out
}

// profileFolders returns all valid profile directories adjacent to cfg's profile directory, or false on error.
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

// within joins dir onto each profile directory.
func within(profiles []string, dir string) []string {
	folders := make([]string, len(profiles))
	for i, profile := range profiles {
		folders[i] = filepath.Join(profile, filepath.FromSlash(dir))
	}
	return folders
}

// removeSpill removes safe regular files or symlinks named name from each folder, returning false if any removal failed.
func removeSpill(folders []string, name string) bool {
	if !spillSafe().MatchString(name) || name == "." || name == ".." {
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

// Collector serializes background CollectSpill runs, coalescing concurrent triggers into at most one follow-up pass.
type Collector struct {
	mu sync.Mutex
	// Whether a collection pass is active and whether another pass was requested during it.
	running, again bool
	// Latest config and store used for the next pass.
	cfg   *config.Config
	store Archives
	// Prevents new passes after Close.
	closed bool
	// Tracks the active background goroutine for Close.
	runs sync.WaitGroup
}

// Collect schedules a background CollectSpill pass or queues one follow-up pass if already running.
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

// run loops CollectSpill passes until no follow-up is requested, Close is called, or ctx is canceled.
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

// Close prevents new collection runs and waits for any active pass to finish.
func (c *Collector) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.runs.Wait()
	return nil
}

// Sweep deletes unreferenced spillover and pruned-archive files older than max(retention, 24h) in cfg's profile
// and returns the count of removed files. Store reference lookups occur only if expired candidate files exist.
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
		log.Debug().Err(err).Msg("Keeping expired spillover files: failed to read session references")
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
