package tools

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	notes "github.com/lotekrelay/icebath/v2/internal/memory"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	filesconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/document"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const toolset = "file"

// Group heading for file tools in the Tools screen.
const group = "Files"

// Tool names.
const (
	ReadFile    = "read_file"
	WriteFile   = "write_file"
	Patch       = "patch"
	SearchFiles = "search_files"
)

// Preview configuration for transcript rendering: edits render whole, while reads and searches truncate body fields.
var (
	changePreview = tools.Preview{Whole: true}
	readPreview   = tools.Preview{Long: true, Bodies: []string{"content"}, Scalars: []string{"total_lines", "file_size", "path", "truncated",
		"next_offset", "is_binary"}}
	searchPreview = tools.Preview{Long: true, Bodies: []string{"matches_text"}, Scalars: []string{"total_count", "count", "truncated"}}
)

type registrant struct {
	terminal  *terminal.Terminal
	web       *web.Registry
	skills    *skills.Registry
	documents *document.Reader
	memory    *memory
	walks     *walks
	// commands caches environment command availability keyed by lease key.
	mu       sync.Mutex
	commands map[string]*commands
	// checkers provides language server and guard integrations.
	checkers *tools.Registry
	// packages supplies managed ripgrep and Node.js binaries.
	packages *packages.Packages
	// models provides main-model metadata used to tailor the patch tool description.
	models *models.Registry
	// notes routes writes targeting managed memory files through the memory store gate.
	notes *notes.Registry
	// landed maps call argument pointers to modified directories until Worked consumes them.
	landed sync.Map
}

// Register registers the file tools with the tool and profile registries.
func Register(registry *tools.Registry, profiles *profile.Registry, host *terminal.Terminal, backends *web.Registry, sources *skills.Registry,
	pm *packages.Packages, models *models.Registry, writes *notes.Registry) {
	r := &registrant{terminal: host, web: backends, skills: sources, documents: document.New(), memory: newMemory(), walks: newWalks(),
		commands: map[string]*commands{}, packages: pm, checkers: registry, models: models, notes: writes}
	registry.Register(r)
	profiles.Register(r)
}

// Delete clears tracked session state for a deleted profile.
func (r *registrant) Delete(named string) error {
	r.memory.drop(named)
	return nil
}

// Stop clears tracked session reads before a profile directory is renamed.
func (r *registrant) Stop(named string) error {
	r.memory.drop(named)
	return nil
}

// KnownReads returns all paths read or written by the session.
func (r *registrant) KnownReads(cfg *config.Config, session string) []string {
	return r.memory.knownReads(cfg, session)
}

// WritesSince returns paths from the given list modified after since by sessions other than exclude.
func (r *registrant) WritesSince(cfg *config.Config, exclude string, since time.Time, paths []string) map[string][]string {
	return r.memory.writesSince(cfg, exclude, since, paths)
}

// Dispatched resets consecutive read/search counters when a non-read/search tool runs.
func (r *registrant) Dispatched(_ context.Context, call *tools.Call) {
	if call.Name == ReadFile || call.Name == SearchFiles {
		return
	}
	for _, t := range r.memory.tracksFor(call.Env.Config, call.SessionID) {
		r.memory.other(t)
	}
}

// Compacted invalidates read-deduplication state after context compaction so future reads return full content.
func (r *registrant) Compacted(cfg *config.Config, session string) {
	for _, t := range r.memory.tracksFor(cfg, session) {
		r.memory.compacted(t)
	}
}

// Outdated invalidates cached read state for externally modified paths or directories.
func (r *registrant) Outdated(cfg *config.Config, session, folder string, paths []string) {
	for _, t := range r.memory.tracksFor(cfg, session) {
		r.memory.outdated(t, folder, paths)
	}
}

// available reports whether the profile's terminal backend is ready.
func (r *registrant) available(env *tools.Env) bool { return r.terminal.CheckFor(env) == nil }

// lacks returns the terminal backend error explaining why file tools are unavailable.
func (r *registrant) lacks(env *tools.Env) string {
	if err := r.terminal.CheckFor(env); err != nil {
		return err.Error()
	}
	return ""
}

func (r *registrant) Tools() []tools.Def {
	return []tools.Def{
		{Name: ReadFile, Toolset: toolset, Title: "Read", About: "Read a file, including PDFs and office documents", Group: group, Icon: tools.IconRead, Subject: "path", Line: "offset", ViewKind: tools.ViewFileRead, Returns: readReturns(), Schema: r.readSchema(nil), Dynamic: r.readSchema,
			Handler: r.read, Check: r.available, Lacks: r.lacks, MaxResultChars: -1, Effect: tools.ReadOnly, Paths: paths(false), Search: tools.Listed,
			Preview: readPreview, Summary: readSummary, Sandboxed: true, Device: &tools.DeviceUse{Describe: describeRead}},
		{Name: WriteFile, Toolset: toolset, Title: "Write", About: "Create or overwrite a file", Group: group, Icon: tools.IconWrite, Subject: "path", ViewKind: tools.ViewDiff, ReplacesFile: true, Risks: []string{sshConfigRisk, shellStartupRisk, autoRunRisk}, Schema: writeSchema(),
			Returns: writeReturns(tools.Shape(writeResult{})), Handler: r.write, Check: r.available, Lacks: r.lacks, MaxResultChars: 100_000, Effect: tools.Mutates, Paths: paths(true), Search: tools.Listed,
			Preview: changePreview, Worked: r.worked, Summary: writeSummary,
			// The handler explains a dropped path or content itself, and cross_profile is the guard bypass it reads.
			Accepts: []string{"cross_profile"}, Guides: []string{"path", "content"}, Sandboxed: true, Lands: wroteBytes,
			Device: &tools.DeviceUse{Describe: describeWrite}, Starts: true},
		{Name: Patch, Toolset: toolset, Title: "Edit", About: "Edit parts of one or more files", Group: group, Icon: tools.IconEdit, Subject: "path", ViewKind: tools.ViewDiff, Risks: []string{sshConfigRisk, shellStartupRisk, autoRunRisk}, Schema: patchSchema(""),
			Dynamic: r.patchSchema, Returns: writeReturns(tools.Shape(patchResult{})), Handler: r.patch, Check: r.available, Lacks: r.lacks, MaxResultChars: 100_000, Effect: tools.Mutates, Paths: paths(true),
			Search: tools.Listed, Preview: changePreview, Worked: r.worked, Summary: patchSummary, Accepts: []string{"cross_profile"}, Sandboxed: true,
			// A call without mode edits in replace mode, and the handler names whatever that mode or patch mode still lacks.
			Guides: []string{"mode"}, Lands: patchLanded, Device: &tools.DeviceUse{Describe: describePatch}, Starts: true},
		{Name: SearchFiles, Toolset: toolset, Title: "Search", About: "Search file contents or find files by name", Group: group, Icon: tools.IconSearch, Subject: "pattern", ViewKind: tools.ViewSearchResults, Schema: searchSchema(), Returns: searchReturns(), Handler: r.search,
			Check: r.available, Lacks: r.lacks, MaxResultChars: 100_000, Effect: tools.ReadOnly, Paths: paths(false), Search: tools.Listed, Preview: searchPreview,
			// A files listing takes no pattern, and the handler refuses a content search without one.
			Summary: searchSummary, Guides: []string{"pattern"}, Sandboxed: true, Device: &tools.DeviceUse{Describe: describeSearch}},
	}
}

// describeRead is the consent card for reading a file on the user's computer.
func describeRead(args map[string]any) (string, string) {
	path := text(args, "path", "")
	return "Read " + path, path
}

// describeWrite is the consent card for writing a file on the user's computer: the path, and the whole content in the detail.
func describeWrite(args map[string]any) (string, string) {
	return "Write " + text(args, "path", ""), text(args, "content", "")
}

// describePatch is the consent card for editing files on the user's computer, read the way the patch tool applies the call: a patch-mode
// call shows its patch, a replace shows both strings.
func describePatch(args map[string]any) (string, string) {
	if text(args, "mode", "replace") == "patch" {
		return "Apply a patch", text(args, "patch", "")
	}
	return "Edit " + text(args, "path", ""), "--- replace ---\n" + text(args, "old_string", "") + "\n--- with ---\n" + text(args, "new_string", "")
}

// describeSearch is the consent card for searching files on the user's computer, with every argument in the detail.
func describeSearch(args map[string]any) (string, string) {
	return "Search " + text(args, "path", ".") + " for " + text(args, "pattern", ""), tools.JSON(args)
}

// wroteBytes reports that a write_file result proves the file landed: it names the bytes written.
func wroteBytes(result map[string]any) bool {
	_, ok := result["bytes_written"]
	return ok
}

// patchLanded reports that a patch result proves the edit landed: it reports success.
func patchLanded(result map[string]any) bool {
	return result["success"] == true
}

// readSummary formats a one-line summary for pruned read_file results.
func readSummary(args map[string]any, content string, length, _ int) string {
	return fmt.Sprintf("[read_file] read %s from line %s (%s chars)", tools.SummaryText(args, "path", "?"), tools.SummaryText(args, "offset", "1"),
		strs.Thousands(length)) + tools.SummaryFailure(content)
}

// writeSummary formats a one-line summary for pruned write_file results.
func writeSummary(args map[string]any, content string, _, _ int) string {
	path := tools.SummaryText(args, "path", "?")
	if failed := tools.SummaryFailure(content); failed != "" {
		return "[write_file] " + path + failed
	}
	written := "?"
	if config.Truthy(args["content"]) {
		written = strconv.Itoa(strings.Count(tools.SummaryText(args, "content", ""), "\n") + 1)
	}
	return "[write_file] wrote to " + path + " (" + written + " lines)"
}

// totalCount extracts total_count from serialized search output, compiled on first use.
var totalCount = lazyRegexp(`"total_count"\s*:\s*(\d+)`)

// searchSummary formats a one-line summary for pruned search_files results.
func searchSummary(args map[string]any, content string, _, _ int) string {
	count := "?"
	if m := totalCount().FindStringSubmatch(content); m != nil {
		count = m[1]
	}
	return "[search_files] " + tools.SummaryText(args, "target", "content") + " search for '" + tools.SummaryText(args, "pattern", "?") + "' in " +
		tools.SummaryText(args, "path", ".") + " -> " + count + " matches"
}

// patchSummary formats a one-line summary for pruned patch results.
func patchSummary(args map[string]any, content string, length, _ int) string {
	return fmt.Sprintf("[patch] %s in %s (%s chars result)", tools.SummaryText(args, "mode", "replace"), tools.SummaryText(args, "path", "?"),
		strs.Thousands(length)) + tools.SummaryFailure(content)
}

// paths returns the file or directory paths accessed by a call for concurrency scheduling.
func paths(writes bool) func(env *tools.Env, args map[string]any) ([]string, bool) {
	return func(_ *tools.Env, args map[string]any) ([]string, bool) {
		if mode, _ := args["mode"].(string); mode == "patch" {
			text, _ := args["patch"].(string)
			all, _, _, failed := headerPaths(text)
			if failed != "" {
				return nil, writes
			}
			return all, writes
		}
		if path, _ := args["path"].(string); strings.TrimSpace(path) != "" {
			return []string{path}, writes
		}
		if _, search := args["pattern"]; search && !writes {
			return []string{"."}, false
		}
		return nil, writes
	}
}

// readSchema builds read_file's JSON schema, noting scanned PDF support when OCR is available.
func (r *registrant) readSchema(env *tools.Env) map[string]any {
	budget, lines, pdfs := filesconfig.ReadChars, readLimit, "PDF (text layer)"
	if env != nil {
		budget, lines = env.Config.GetInt(filesconfig.ReadMaxChars), env.Config.GetInt(toolsconfig.OutputMaxLines)
		if r.web.Parse(env.Config) != nil || document.LocalOCR(env.Client.Toolchain(map[string]string{"PATH": env.Config.Getenv("PATH")})) {
			pdfs = "PDF (scanned or text)"
		}
	}
	chars := fmt.Sprintf("~%dK", max(budget/1000, 1))
	return tools.Schema("Read a text file with line numbers and pagination. Use this instead of cat/head/tail in terminal. Output format: "+
		"'LINE_NUM|CONTENT'. Suggests similar filenames if not found. Use offset and limit for large files. Reads exceeding "+chars+" characters are "+
		"truncated on a line boundary and return a next_offset. Continue with offset to read the rest. Documents auto-extract to readable text, "+
		"recognized by their content regardless of file name: .ipynb, Office (.docx/.xlsx/.pptx and legacy .doc/.ppt/.xls), "+pdfs+", OpenDocument, "+
		"RTF, EPUB, SQLite (.db/.sqlite: schema, row counts, first rows). Other binary files read as a hex view of 16 byte rows, offset and limit "+
		"counting rows. Use vision_analyze for images.", []string{"path"}, map[string]any{
		"path":   tools.Property("string", "Path to the file to read (absolute, relative, or ~/path)"),
		"offset": map[string]any{"type": "integer", "description": "Line number to start reading from (1-indexed, default: 1)", "default": 1, "minimum": 1},
		"limit": map[string]any{"type": "integer", "description": fmt.Sprintf("Maximum number of lines to read (default: %d, max: %d). Reads are "+
			"additionally capped at a %s-character budget with a next_offset continuation.", min(readLimit, lines), lines, chars),
			"default": min(readLimit, lines), "maximum": lines},
	})
}

// writeSchema is write_file's JSON schema, built on first use.
var writeSchema = sync.OnceValue(func() map[string]any {
	return tools.Schema("Write content to a file, completely replacing existing content. Use this instead of echo/cat heredoc in terminal. "+
		"Creates parent directories automatically. OVERWRITES the entire file, so use 'patch' for targeted edits. For an EXISTING file, call "+
		"read_file first: write_file refuses (file untouched) when this task has not fully read or written the current file, or the file changed on "+
		"disk since. On refusal, read_file, merge, then retry. Auto-runs syntax checks on .py/.json/.yaml/.toml and other linted languages, and only "+
		"NEW errors introduced by this write are surfaced (pre-existing errors are filtered out). The result's verified:true means the on-disk "+
		"content hash was confirmed, so do NOT re-read the file to check the write landed.", []string{"path", "content"}, map[string]any{
		"path":    tools.Property("string", "Path to the file to write (will be created if it doesn't exist, overwritten if it does)"),
		"content": tools.Property("string", "Complete content to write to the file"),
	})
})

// patchSchema builds the patch tool schema with model-specific mode guidance.
func (r *registrant) patchSchema(env *tools.Env) map[string]any {
	if env == nil {
		return patchSchema("")
	}
	if env.Keep != nil {
		return patchSchema(env.Keep("patch.guidance", func() string { return r.patchGuidance(env) }))
	}
	return patchSchema(r.patchGuidance(env))
}

// patchGuidance returns mode guidance for the active main model based on parse failure history and provider metadata.
func (r *registrant) patchGuidance(env *tools.Env) string {
	main := env.Main()
	if main.Model == "" {
		return ""
	}
	if record := patchRecords.Get(env.Config, patchKey(main)); record.Failed >= patchFailures && record.Failed > record.Applied {
		return fmt.Sprintf("Patch mode failed to parse for this model %s, so prefer replace mode.", strs.Count(record.Failed, "time"))
	}
	host := r.models.Host()
	if host == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), factsWait)
	defer cancel()
	if kind, _ := host.Facts(ctx, env.Config, main).Extra[applyPatchKind].(string); strings.TrimSpace(kind) != "" {
		return "Patch mode is this model's trained edit format, so prefer it for changes in several places or files."
	}
	return ""
}

const (
	// applyPatchKind is the provider metadata key for a model's trained apply-patch format.
	applyPatchKind = "apply_patch_tool_type"
	// patchFailures is the failed V4A parse threshold before recommending replace mode.
	patchFailures = 3
	// factsWait bounds how long patchGuidance waits for model metadata.
	factsWait = 3 * time.Second
)

// patchRecord tracks applied and failed V4A patch counts per model.
type patchRecord struct {
	Applied int `json:"applied,omitempty"`
	Failed  int `json:"failed,omitempty"`
}

// patchRecords persists V4A patch outcomes in the profile cache.
var patchRecords = listing.Learned[patchRecord]{File: "patch_outcomes.json"}

// patchKey returns the storage key for a route model's patch outcomes.
func patchKey(route provider.Route) string {
	return listing.Key(route.Provider, route.Model, route.BaseURL)
}

// recordPatch increments applied or failed V4A patch counters for the main model.
func recordPatch(env *tools.Env, applied bool) {
	main := env.Main()
	if main.Model == "" {
		return
	}
	patchRecords.Update(env.Config, patchKey(main), func(record *patchRecord) {
		if applied {
			record.Applied++
		} else {
			record.Failed++
		}
	})
}

// patchSchema constructs the patch schema with optional model guidance.
func patchSchema(guidance string) map[string]any {
	properties := map[string]any{
		"path":       tools.Property("string", "File path to edit."),
		"old_string": tools.Property("string", "Exact text to find and replace. Must be unique in the file unless replace_all=true. Include surrounding context lines to ensure uniqueness."),
		"new_string": tools.Property("string", "Changed replacement text, which must differ from old_string. Pass empty string '' to delete the matched text."),
		"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences instead of requiring a unique match (default: false)",
			"default": false},
	}
	lead := "Targeted find-and-replace edits in files. Use this instead of sed/awk in terminal. Uses fuzzy matching (9 strategies) so minor " +
		"whitespace/indentation differences won't break it. Returns a unified diff. Auto-runs syntax checks after editing."
	all := maps.Clone(properties)
	all["mode"] = map[string]any{"type": "string", "enum": []string{"replace", "patch"}, "default": "replace",
		"description": "Edit mode. 'replace' (default): requires path + old_string + new_string. 'patch': requires patch content only."}
	all["patch"] = tools.Property("string", "REQUIRED when mode='patch'. V4A format patch content. Format:\n*** Begin Patch\n*** Update File: "+
		"path/to/file\n@@ context hint @@\n context line\n-removed line\n+added line\n*** End Patch")
	description := lead + "\n\nREPLACE MODE (mode='replace', default): find a unique string and replace it. REQUIRED PARAMETERS: mode, path, " +
		"old_string, new_string.\nPATCH MODE (mode='patch'): apply V4A multi-file patches for bulk changes. REQUIRED PARAMETERS: mode, patch."
	if guidance != "" {
		description += "\n" + guidance
	}
	return tools.Schema(description, []string{"mode"}, all)
}

// macNote returns a macOS-specific note about skipping TCC-protected folders in broad searches.
func macNote() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	return " On macOS, broad searches above the user home automatically skip TCC-protected folders (Desktop, Documents, Downloads, Library, " +
		"Movies, Music, Pictures). Target one directly when access is intentional."
}

// searchSchema is search_files's JSON schema, built on first use.
var searchSchema = sync.OnceValue(func() map[string]any {
	return tools.Schema("Search file contents or find files by name. Use this instead of grep/rg/find/ls in terminal. Ripgrep-backed, "+
		"faster than shell equivalents."+macNote()+"\n\nContent search (target='content'): Regex search inside files. Output modes: full matches "+
		"with line numbers, file paths only, or match counts.\n\nFile search (target='files'): Find files by glob pattern (e.g., '*.py', "+
		"'*config*'). Also use this instead of ls. Discovery order is the fast bounded default, and exact global newest-first order is an explicit "+
		"opt-in that may scan the full tree.", []string{"pattern"}, map[string]any{
		"pattern": tools.Property("string", "Regex pattern for content search, or glob pattern (e.g., '*.py') for file search"),
		"target": map[string]any{"type": "string", "enum": []string{"content", "files"}, "default": "content",
			"description": "'content' searches inside file contents, 'files' searches for files by name"},
		"path":      map[string]any{"type": "string", "default": ".", "description": "Directory or file to search in (default: current working directory)"},
		"file_glob": tools.Property("string", "Filter files by pattern in grep mode (e.g., '*.py' to only search Python files)"),
		"limit":     map[string]any{"type": "integer", "default": searchLimit, "description": "Maximum number of results to return (default: 50)"},
		"offset":    map[string]any{"type": "integer", "default": 0, "description": "Skip first N results for pagination (default: 0)"},
		"order": map[string]any{"type": "string", "enum": []string{"discovery", "modified"}, "default": "discovery",
			"description": "File-search order: 'discovery' is fast bounded traversal order, and 'modified' is exact global newest-first and may " +
				"scan the full tree. Ignored for content"},
		"output_mode": map[string]any{"type": "string", "enum": []string{"content", "files_only", "count"}, "default": "content",
			"description": "Output format for grep mode: 'content' shows matching lines with line numbers, 'files_only' lists file paths, " +
				"'count' shows match counts per file"},
		"context": map[string]any{"type": "integer", "default": 0, "description": "Number of context lines before and after each match (grep mode only)"},
	})
})

// cacheFor returns the cached command state for lease, resetting if the underlying environment changed.
func (r *registrant) cacheFor(lease *terminal.Lease) *commands {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.commands[lease.Key]
	if c == nil || c.env != lease.Env {
		c = &commands{env: lease.Env, found: map[string]bool{}, ordered: map[string]*string{}}
		r.commands[lease.Key] = c
	}
	return c
}

// sweepCaches drops trackers and cached command probes for leased terminal environments that have closed.
func (r *registrant) sweepCaches() {
	r.memory.sweep(func(t *track) bool {
		if t.lease != "" {
			return len(r.terminal.Sessions(t.lease)) > 0
		}
		return r.terminal.Kept(t.cfg, t.session)
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.commands {
		if len(r.terminal.Sessions(key)) == 0 {
			delete(r.commands, key)
		}
	}
}

// with acquires a terminal lease for call, sweeps stale session trackers, and runs work.
func (r *registrant) with(ctx context.Context, call *tools.Call, work func(o *ops) string) string {
	cfg := call.Env.Config
	r.sweepCaches()
	lease, err := r.terminal.Acquire(ctx, cfg, call.SessionID, call.Env.Cwd)
	if err != nil {
		return failure(err.Error())
	}
	defer lease.Release()
	host := lease.Env.HostFiles()
	base := lease.Folder("")
	if host && !filepath.IsAbs(base) {
		if abs, err := filepath.Abs(base); err == nil {
			base = abs
		}
	}
	o := &ops{r: r, ctx: ctx, call: call, cfg: cfg, lease: lease, env: lease.Env, host: host, base: base, cache: r.cacheFor(lease),
		native: host && !windows && cfg.GetBool(filesconfig.NativeRead)}
	// A hosted agent's ~ working directory means the home its sandbox declared, or anchors nothing when it declared none.
	if !host && o.hosted() && strings.HasPrefix(o.base, "~") {
		o.base = o.sandboxPath(o.base)
	}
	r.memory.mu.Lock()
	o.track = r.memory.track(cfg, call.SessionID, lease.Key)
	r.memory.mu.Unlock()
	out := work(o)
	if o.err != nil {
		log.Error().Str("tool", call.Name).Str("backend", lease.Backend.Name).Err(o.err).Msg("file tool failed in terminal environment")
		if _, broken := errors.AsType[*terminal.ConnectionError](o.err); broken {
			lease.Evict()
		}
		return failure(o.err.Error())
	}
	return out
}

// optional returns a string pointer for args[key], or nil if missing or null.
func optional(args map[string]any, key string) *string {
	v, ok := args[key]
	if !ok || v == nil {
		return nil
	}
	s, ok := v.(string)
	if !ok {
		s = fmt.Sprint(v)
	}
	return &s
}

// text returns args[key] as a string, or fallback if missing or null.
func text(args map[string]any, key, fallback string) string {
	v, ok := args[key]
	if !ok || v == nil {
		return fallback
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func (r *registrant) read(ctx context.Context, call *tools.Call) string {
	path := ""
	if v, ok := call.Args["path"]; ok {
		s, isText := v.(string)
		if !isText {
			return failure("the path is " + kind(v) + ", expected text")
		}
		path = s
	}
	offset := max(1, paging(call.Args["offset"], 1))
	limit := max(1, min(paging(call.Args["limit"], readLimit), call.Env.Config.GetInt(toolsconfig.OutputMaxLines)))
	if refusal := ntRefusal(path, "Read"); refusal != "" {
		return failure(refusal)
	}
	return r.with(ctx, call, func(o *ops) string {
		if why := o.unresolvable(path); why != "" {
			return failure(why)
		}
		return o.read(path, offset, limit)
	})
}

func (r *registrant) write(ctx context.Context, call *tools.Call) string {
	path, isText := call.Args["path"].(string)
	if !isText || path == "" {
		return failure("write_file: missing required field 'path'. Re-emit the tool call with both 'path' and 'content' set.")
	}
	raw, present := call.Args["content"]
	if !present {
		return failure("write_file: missing required field 'content'. The tool call included a path but no content argument, which is almost " +
			"always a dropped-arg bug under context pressure. Re-emit the tool call with the full content payload.")
	}
	content, isText := raw.(string)
	if !isText {
		return failure("write_file: 'content' must be text, got " + kind(raw) + ".")
	}
	crossProfile := truthy(call.Args["cross_profile"])
	var dirs []string
	out := r.with(ctx, call, func(o *ops) string {
		if why := o.unresolvable(path); why != "" {
			return failure(why)
		}
		out := o.write(path, content, crossProfile)
		dirs = o.landedIn(out)
		return out
	})
	r.keepWorked(call, out, dirs)
	return out
}

func (r *registrant) patch(ctx context.Context, call *tools.Call) string {
	c := patchCall{mode: text(call.Args, "mode", "replace"), old: optional(call.Args, "old_string"), new: optional(call.Args, "new_string"),
		all: truthy(call.Args["replace_all"]), crossProfile: truthy(call.Args["cross_profile"])}
	switch v := call.Args["patch"].(type) {
	case string:
		c.patch = v
	case nil:
	default:
		if c.mode == "patch" && truthy(v) {
			return failure("the patch is " + kind(v) + ", expected text")
		}
	}
	switch v := call.Args["path"].(type) {
	case string:
		c.path = v
	case nil:
	default:
		if truthy(v) {
			return failure("the path is " + kind(v) + ", expected text")
		}
	}
	var dirs []string
	out := r.with(ctx, call, func(o *ops) string {
		named := []string{c.path}
		if c.mode == "patch" {
			named, _, _, _ = headerPaths(c.patch)
		}
		if why := o.unresolvable(named...); why != "" {
			return failure(why)
		}
		out := o.patch(c)
		dirs = o.landedIn(out)
		return out
	})
	r.keepWorked(call, out, dirs)
	return out
}

// landedIn returns host parent directories for files modified by a call, or nil for remote or container backends.
func (o *ops) landedIn(out string) []string {
	if !o.host || o.lease.Backend.Remote || o.lease.Backend.Container {
		return nil
	}
	var dirs []string
	for _, path := range tools.Landed(tools.Def{Paths: paths(true)}, o.call, out) {
		if !filepath.IsAbs(path) {
			path = filepath.Join(o.base, path)
		}
		dirs = append(dirs, filepath.Dir(filepath.Clean(path)))
	}
	return dirs
}

// keepWorked stores modified directories for Worked when a mutating call succeeds.
func (r *registrant) keepWorked(call *tools.Call, out string, dirs []string) {
	if len(dirs) == 0 || call.Env == nil || call.Env.Worked == nil || call.Args == nil || tools.Failed(out) {
		return
	}
	r.landed.Store(argsKey(call.Args), dirs)
}

// worked returns and clears the directories modified by a completed call.
func (r *registrant) worked(_ *tools.Env, args map[string]any, _ string) []string {
	kept, ok := r.landed.LoadAndDelete(argsKey(args))
	if !ok {
		return nil
	}
	return kept.([]string)
}

// argsKey returns the pointer identity of args to correlate handlers with Worked.
func argsKey(args map[string]any) uintptr {
	return reflect.ValueOf(args).Pointer()
}

func (r *registrant) search(ctx context.Context, call *tools.Call) string {
	target := text(call.Args, "target", "content")
	switch target {
	case "grep":
		target = "content"
	case "find":
		target = "files"
	}
	path := "."
	if v, ok := call.Args["path"]; ok && v != nil {
		s, isText := v.(string)
		if !isText {
			return failure("the path is " + kind(v) + ", expected text")
		}
		if strings.TrimSpace(s) != "" {
			path = s
		}
	}
	pattern, isText := call.Args["pattern"].(string)
	if raw := call.Args["pattern"]; raw != nil && !isText {
		return failure("the search pattern is " + kind(raw) + ", expected text")
	}
	// Every line matches an empty pattern, so a content search needs one, while a files listing takes none. Whitespace is a real
	// search (a tab, trailing spaces), so only emptiness is refused.
	if target != "files" && pattern == "" {
		return failure("search_files is missing required argument(s): pattern. The tool was NOT invoked. A content search needs text or a " +
			"regex to look for; to list files use target='files'.")
	}
	c := searchCall{pattern: pattern, target: target, path: path, glob: text(call.Args, "file_glob", ""),
		limit: max(1, paging(call.Args["limit"], searchLimit)), offset: max(0, paging(call.Args["offset"], 0)),
		mode: text(call.Args, "output_mode", "content"), context: max(0, paging(call.Args["context"], 0)), order: text(call.Args, "order", "discovery")}
	return r.with(ctx, call, func(o *ops) string {
		if why := o.unresolvable(path); why != "" {
			return failure(why)
		}
		return o.searchTool(c)
	})
}

// serverHandles reports whether a language server accepts files with the extension.
func (o *ops) serverHandles(extension string) bool {
	return extension != "" && o.host && o.r.checkers.Handles(o.cfg, extension)
}

// serverChecks reports whether a language server checks path.
func (o *ops) serverChecks(path string) bool {
	return o.host && o.r.checkers.Checks(o.cfg, path)
}

// diagnostics collects language-server diagnostics introduced by a write.
func (o *ops) diagnostics(path string, before, after *string, started time.Time) string {
	if !o.serverChecks(path) {
		return ""
	}
	owner := o.call.SessionID
	if owner == "" {
		owner = "default"
	}
	return o.r.checkers.Check(o.ctx, o.cfg, o.full(path), before, after, owner, started)
}

// Groups returns the Files tool group metadata.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: group, Sections: []string{filesconfig.Key}, Order: 10}}
}
