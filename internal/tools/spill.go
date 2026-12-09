package tools

import (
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

// Tools whose results are never saved to files
var pinned = map[string]bool{"read_file": true}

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

// Largest result of the tool the session keeps: none for the pinned tools, the MCP size for an MCP tool, the tool's own when smaller
func (b Budget) Threshold(def Def) int {
	switch {
	case pinned[def.Name]:
		return Unlimited
	case strings.HasPrefix(def.Name, "mcp_"):
		return min(b.MCP, b.Result)
	case def.MaxResultChars < 0:
		return Unlimited
	case def.MaxResultChars > 0:
		return min(def.MaxResultChars, b.Result)
	}
	return b.Result
}

// Folder the profile's saved results are in
func spillFolder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(SpillDir))
}

// File name of a result by its call id, made safe and short
func spillFile(id string) string {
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
	return stem + ".txt"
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

// Text an MCP result envelope wraps with its metadata after it, the content as it is for anything else
func pageable(content string) string {
	var payload map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &payload) != nil || len(payload) == 0 {
		return content
	}
	extras := map[string]json.RawMessage{}
	for key, value := range payload {
		switch key {
		case "result":
		case "structuredContent", "_meta":
			extras[key] = value
		default:
			return content
		}
	}
	var text string
	if json.Unmarshal(payload["result"], &text) != nil || text == "" {
		return content
	}
	if len(extras) == 0 {
		return text
	}
	metadata, err := json.MarshalIndent(extras, "", " ")
	if err != nil {
		return text
	}
	return fmt.Sprintf("%s\n\n<mcp-result-metadata>\n%s\n</mcp-result-metadata>\n", text, metadata)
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

// Path of a saved result, of the tools' or of a command's spilled output, or of the folder results were saved to before
var archive = regexp.MustCompile(`(?:^|[/\\])(?:spillover|icebath-results|terminal-output)[/\\][^/\\]+$`)

// Hint for a path that is missing when it is that of a saved result, which the sweep pruned or its session took with it. Empty otherwise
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
	saved := pageable(content)
	head, more := Excerpt(saved, preview)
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

// SpillNames returns the file names of the saved results that the texts point at, each once, in the order they first appear. A pointer
// at a command's output or at a result saved inside a sandbox's own folder names no saved result, and a name that would step out of the
// folder is left out (upstream session_rules/media.py retirement_candidates_in_text and spillover_names_in_text)
func SpillNames(texts ...string) []string {
	var names []string
	seen := map[string]bool{}
	for _, text := range texts {
		for _, match := range spillName.FindAllStringSubmatch(text, -1) {
			name := match[1]
			if name == "." || name == ".." || seen[name] {
				continue
			}
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

// Archives is what the collection of saved results reads and writes in the session store: the names that the messages still point at,
// and the candidates that the deletes of sessions recorded.
type Archives interface {
	// SpillReferences returns the names of the saved results that any message of any session points at, in its text or in the text sent
	// for it, read over every row of every profile with no cap.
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
// to another profile still points there, so the file is removed from the folder of saved results of every profile. When the candidates,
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
	folders, listed := spillFolders(cfg)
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
	var taken []string
	for _, key := range slices.Sorted(maps.Keys(retired)) {
		if name := retired[key]; named[strings.ToLower(name)] || removeSpill(folders, name) {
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

// spillFolders returns the folder of saved results of every profile, and false when the profiles can't be listed. The folders of the
// profiles sit side by side, so they are listed from the parent of the folder of the profile of cfg, and none is there when that parent is
// missing
func spillFolders(cfg *config.Config) ([]string, bool) {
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
			folders = append(folders, filepath.Join(cfg.ProfileDir(entry.Name()), filepath.FromSlash(SpillDir)))
		}
	}
	return folders, true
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

// Sweep deletes the profile's saved results older than the retention, at least a day, that no message of the store points at any more
// in any letter case, and returns how many went. The names the messages point at are read once, over every session, profile and row, and
// only when a file is old enough; when they can't be read every file stays (upstream tools/results.py cleanup_spillover_cache).
func Sweep(ctx context.Context, cfg *config.Config, retention time.Duration, store Archives) int {
	folder := spillFolder(cfg)
	entries, err := os.ReadDir(folder)
	if err != nil {
		return 0
	}
	cutoff := time.Now().Add(-max(retention, spillAgeFloor))
	var expired []string
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
			continue
		}
		expired = append(expired, entry.Name())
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
	for _, name := range expired {
		if !named[strings.ToLower(name)] && os.Remove(filepath.Join(folder, name)) == nil {
			removed++
		}
	}
	if removed > 0 {
		log.Debug().Msgf("Pruned %s", strs.Count(removed, "expired spillover file"))
	}
	return removed
}
