package tools

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	notes "github.com/nickheyer/icebath/v2/internal/memory"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/packages"
	filesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/document"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const toolset = "file"

// Heading the Tools screen lists the file tools under
const group = "Files"

// Tool names
const (
	ReadFile    = "read_file"
	WriteFile   = "write_file"
	Patch       = "patch"
	SearchFiles = "search_files"
)

// How a read of a transcript with previews cuts the results of the file tools. A write and an edit draw the change they made, so they stay
// whole. A read and a search are long text, cut inside their JSON object: the text cut short, the counts, flags and path kept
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
	// commands has each environment's command facts, by the environment's key
	mu       sync.Mutex
	commands map[string]*commands
	// checkers is the tools' registry. Its checkers, including the language servers, check the writes
	checkers *tools.Registry
	// packages is the package manager. search_files prefers its ripgrep, and the JavaScript and TypeScript checks run on its Node
	packages *packages.Packages
	// models reaches the session's main model facts, which the patch tool's description follows
	models *models.Registry
	// The agent's notes of each profile, whose files the tools write only through the store and its gate
	notes *notes.Registry
	// Folders the files of a write or an edit that did not fail landed in, by the identity of the call's arguments, until Worked takes them
	landed sync.Map
}

// Register registers the file tools. models reaches the facts that the patch tool's description reads for the session's main model, and
// writes the agent's notes, whose host is read when a tool runs, since nesting sets it after registration.
func Register(registry *tools.Registry, profiles *profile.Registry, host *terminal.Terminal, backends *web.Registry, sources *skills.Registry,
	pm *packages.Packages, models *models.Registry, writes *notes.Registry) {
	r := &registrant{terminal: host, web: backends, skills: sources, documents: document.New(), memory: newMemory(), walks: newWalks(),
		commands: map[string]*commands{}, packages: pm, checkers: registry, models: models, notes: writes}
	registry.Register(r)
	profiles.Register(r)
}

// Delete forgets a deleted profile's sessions.
func (r *registrant) Delete(named string) error {
	r.memory.drop(named)
	return nil
}

// Stop forgets a profile's session reads before its folder is renamed, because the paths it read are no longer valid.
func (r *registrant) Stop(named string) error {
	r.memory.drop(named)
	return nil
}

// KnownReads returns the paths that the session read through the file tools, with its own writes counted as reads.
func (r *registrant) KnownReads(cfg *config.Config, session string) []string {
	return r.memory.knownReads(cfg, session)
}

// Paths among those given that a session besides the one left out wrote last since the time, by that session
func (r *registrant) WritesSince(cfg *config.Config, exclude string, since time.Time, paths []string) map[string][]string {
	return r.memory.writesSince(exclude, since, paths)
}

// Another tool is about to run: the session's reads and searches in a row start counting again
func (r *registrant) Dispatched(call *tools.Call) {
	if call.Name == ReadFile || call.Name == SearchFiles {
		return
	}
	r.memory.mu.Lock()
	t := r.memory.sessions[sessionKey(call.Env.Config, call.SessionID)]
	r.memory.mu.Unlock()
	if t != nil {
		r.memory.other(t)
	}
}

// Compacted is called when the session's context was compacted. Its earlier reads are no longer in the model's context, so a read of the
// same region again is not answered with the note that the file is unchanged.
func (r *registrant) Compacted(cfg *config.Config, session string) {
	r.memory.mu.Lock()
	t := r.memory.sessions[sessionKey(cfg, session)]
	r.memory.mu.Unlock()
	if t != nil {
		r.memory.compacted(t)
	}
}

// Outdated is called when files changed under the session from outside it, such as a restored checkpoint. The session's earlier reads
// for those files are stale.
func (r *registrant) Outdated(cfg *config.Config, session, folder string, paths []string) {
	r.memory.mu.Lock()
	t := r.memory.sessions[sessionKey(cfg, session)]
	r.memory.mu.Unlock()
	if t != nil {
		r.memory.outdated(t, folder, paths)
	}
}

// available reports whether a file tool can run, which needs a working terminal backend for the profile.
func (r *registrant) available(env *tools.Env) bool { return r.terminal.CheckFor(env) == nil }

// lacks returns the reason that the profile's terminal backend can't run a file tool.
func (r *registrant) lacks(env *tools.Env) string {
	if err := r.terminal.CheckFor(env); err != nil {
		return err.Error()
	}
	return ""
}

func (r *registrant) Tools() []tools.Def {
	return []tools.Def{
		{Name: ReadFile, Toolset: toolset, Title: "Read", About: "Read a file, including PDFs and office documents", Group: group, Icon: tools.IconRead, Subject: "path", Line: "offset", Schema: r.readSchema(nil), Dynamic: r.readSchema,
			Handler: r.read, Check: r.available, Lacks: r.lacks, MaxResultChars: -1, Effect: tools.ReadOnly, Paths: paths(false), Search: tools.Listed,
			Preview: readPreview, Summary: readSummary},
		{Name: WriteFile, Toolset: toolset, Title: "Write", About: "Create a file, or replace everything in one", Group: group, Icon: tools.IconWrite, Subject: "path", Risks: []string{sshConfigRisk, shellStartupRisk}, Schema: writeSchema,
			Handler: r.write, Check: r.available, Lacks: r.lacks, MaxResultChars: 100_000, Effect: tools.Mutates, Paths: paths(true), Search: tools.Listed,
			Preview: changePreview, Worked: r.worked, Summary: writeSummary},
		{Name: Patch, Toolset: toolset, Title: "Edit", About: "Change part of one or more files", Group: group, Icon: tools.IconEdit, Subject: "path", Risks: []string{sshConfigRisk, shellStartupRisk}, Schema: patchSchema(""),
			Dynamic: r.patchSchema, Handler: r.patch, Check: r.available, Lacks: r.lacks, MaxResultChars: 100_000, Effect: tools.Mutates, Paths: paths(true),
			Search: tools.Listed, Preview: changePreview, Worked: r.worked, Summary: patchSummary},
		{Name: SearchFiles, Toolset: toolset, Title: "Search", About: "Search inside files, or find files by their name", Group: group, Icon: tools.IconSearch, Subject: "pattern", Schema: searchSchema, Handler: r.search,
			Check: r.available, Lacks: r.lacks, MaxResultChars: 100_000, Effect: tools.ReadOnly, Paths: paths(false), Search: tools.Listed, Preview: searchPreview,
			Summary: searchSummary},
	}
}

// Line a pruned result of a read is kept as: the file, the line the read started at and the size of what came back
func readSummary(args map[string]any, content string, length, _ int) string {
	return fmt.Sprintf("[read_file] read %s from line %s (%s chars)", tools.SummaryText(args, "path", "?"), tools.SummaryText(args, "offset", "1"),
		strs.Thousands(length)) + tools.SummaryFailure(content)
}

// Line a pruned result of a write is kept as: the file and how many lines were written to it, or how the write failed, which changed
// nothing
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

// The match count a search's result gives, read in its text so a result cut short still gives it
var totalCount = regexp.MustCompile(`"total_count"\s*:\s*(\d+)`)

// Line a pruned result of a search is kept as: what was searched for where, and how many matches it found
func searchSummary(args map[string]any, content string, _, _ int) string {
	count := "?"
	if m := totalCount.FindStringSubmatch(content); m != nil {
		count = m[1]
	}
	return "[search_files] " + tools.SummaryText(args, "target", "content") + " search for '" + tools.SummaryText(args, "pattern", "?") + "' in " +
		tools.SummaryText(args, "path", ".") + " -> " + count + " matches"
}

// Line a pruned result of an edit is kept as: the mode, the file and the size of what came back
func patchSummary(args map[string]any, content string, length, _ int) string {
	return fmt.Sprintf("[patch] %s in %s (%s chars result)", tools.SummaryText(args, "mode", "replace"), tools.SummaryText(args, "path", "?"),
		strs.Thousands(length)) + tools.SummaryFailure(content)
}

// paths returns the paths that a call reads or writes, so calls in the same reply that touch them wait: the requested path, a search's
// starting folder, every file in a V4A patch. A call without paths gets nil and runs alone.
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

// readSchema returns read_file's schema from the session's settings. It lists scanned PDFs when hosted or local OCR can read them.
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

var writeSchema = tools.Schema("Write content to a file, completely replacing existing content. Use this instead of echo/cat heredoc in terminal. "+
	"Creates parent directories automatically. OVERWRITES the entire file, so use 'patch' for targeted edits. For an EXISTING file, call read_file "+
	"first: write_file refuses (file untouched) when this task has not fully read or written the current file, or the file changed on disk since. On "+
	"refusal, read_file, merge, then retry. Auto-runs syntax checks on .py/.json/.yaml/.toml and other linted languages, and only NEW errors introduced "+
	"by this write are surfaced (pre-existing errors are filtered out). The result's verified:true means the on-disk content hash was confirmed, so do "+
	"NOT re-read the file to check the write landed.", []string{"path", "content"}, map[string]any{
	"path":    tools.Property("string", "Path to the file to write (will be created if it doesn't exist, overwritten if it does)"),
	"content": tools.Property("string", "Complete content to write to the file"),
})

// patchSchema returns the patch tool's schema for the session, with the guidance from its main model's facts.
func (r *registrant) patchSchema(env *tools.Env) map[string]any {
	if env == nil {
		return patchSchema("")
	}
	if env.Keep != nil {
		return patchSchema(env.Keep("patch.guidance", func() string { return r.patchGuidance(env) }))
	}
	return patchSchema(r.patchGuidance(env))
}

// patchGuidance returns the patch tool's added sentence for the session's main model. It is empty when no fact gives a sentence. When
// the model's V4A patches failed to parse more often than they applied on this profile, the sentence prefers replace mode. When the
// provider's listing states an apply-patch tool type for the model, the sentence says that patch mode is its trained edit format.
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
	// applyPatchKind is the listing field that states a model's trained apply-patch tool type.
	applyPatchKind = "apply_patch_tool_type"
	// patchFailures is how many failed V4A parses a model needs before the patch tool steers it to replace mode.
	patchFailures = 3
	// factsWait is how long the patch tool's description waits for the main model's facts.
	factsWait = 3 * time.Second
)

// patchRecord counts a model's V4A patches on a profile: those that applied, and those that failed to parse.
type patchRecord struct {
	Applied int `json:"applied,omitempty"`
	Failed  int `json:"failed,omitempty"`
}

// patchRecords saves each model's V4A patch outcomes in the profile's cache folder.
var patchRecords = listing.Learned[patchRecord]{File: "patch_outcomes.json"}

// patchKey returns the storage key for a route model's patch outcomes.
func patchKey(route provider.Route) string {
	return listing.Key(route.Provider, route.Model, route.BaseURL)
}

// recordPatch saves the session's main model's V4A patch outcome: applied, or failed to parse.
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

// patchSchema returns the patch tool's schema with both modes, and the guidance sentence when there is one.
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

// macNote returns the search description's macOS note. On macOS, broad searches skip the folders that privacy prompts guard.
func macNote() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	return " On macOS, broad searches above the user home automatically skip TCC-protected folders (Desktop, Documents, Downloads, Library, " +
		"Movies, Music, Pictures). Target one directly when access is intentional."
}

var searchSchema = tools.Schema("Search file contents or find files by name. Use this instead of grep/rg/find/ls in terminal. Ripgrep-backed, "+
	"faster than shell equivalents."+macNote()+"\n\nContent search (target='content'): Regex search inside files. Output modes: full matches with "+
	"line numbers, file paths only, or match counts.\n\nFile search (target='files'): Find files by glob pattern (e.g., '*.py', '*config*'). Also "+
	"use this instead of ls. Discovery order is the fast bounded default, and exact global newest-first order is an explicit opt-in that may scan the "+
	"full tree.", []string{"pattern"}, map[string]any{
	"pattern": tools.Property("string", "Regex pattern for content search, or glob pattern (e.g., '*.py') for file search"),
	"target": map[string]any{"type": "string", "enum": []string{"content", "files"}, "default": "content",
		"description": "'content' searches inside file contents, 'files' searches for files by name"},
	"path":      map[string]any{"type": "string", "default": ".", "description": "Directory or file to search in (default: current working directory)"},
	"file_glob": tools.Property("string", "Filter files by pattern in grep mode (e.g., '*.py' to only search Python files)"),
	"limit":     map[string]any{"type": "integer", "default": searchLimit, "description": "Maximum number of results to return (default: 50)"},
	"offset":    map[string]any{"type": "integer", "default": 0, "description": "Skip first N results for pagination (default: 0)"},
	"order": map[string]any{"type": "string", "enum": []string{"discovery", "modified"}, "default": "discovery",
		"description": "File-search order: 'discovery' is fast bounded traversal order, and 'modified' is exact global newest-first and may scan the " +
			"full tree. Ignored for content"},
	"output_mode": map[string]any{"type": "string", "enum": []string{"content", "files_only", "count"}, "default": "content",
		"description": "Output format for grep mode: 'content' shows matching lines with line numbers, 'files_only' lists file paths, 'count' shows " +
			"match counts per file"},
	"context": map[string]any{"type": "integer", "default": 0, "description": "Number of context lines before and after each match (grep mode only)"},
})

// cacheFor returns the environment's command facts, recreated when the key has a new environment.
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

// with runs one call's operations in the session's terminal environment, created when missing and held until they end. First, the file
// tools forget their records for sessions with a removed environment, the same way an environment cleanup does.
func (r *registrant) with(ctx context.Context, call *tools.Call, work func(o *ops) string) string {
	cfg := call.Env.Config
	r.memory.sweep(r.terminal.Kept)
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
	r.memory.mu.Lock()
	o.track = r.memory.track(cfg, call.SessionID)
	r.memory.mu.Unlock()
	out := work(o)
	if o.err != nil {
		log.Error().Str("tool", call.Name).Str("backend", lease.Backend.Name).Err(o.err).Msg("file tool failed in its terminal environment")
		if _, broken := errors.AsType[*terminal.ConnectionError](o.err); broken {
			lease.Evict()
		}
		return failure(o.err.Error())
	}
	return out
}

// Text of an optional text argument, nil when it is absent or null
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

// Text argument with a default when it is absent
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
	return r.with(ctx, call, func(o *ops) string { return o.read(path, offset, limit) })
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
		out := o.patch(c)
		dirs = o.landedIn(out)
		return out
	})
	r.keepWorked(call, out, dirs)
	return out
}

// Folders of the files a write or an edit landed in, as its result names them, in the order it names them. None on a sandbox or another
// machine, whose paths mean nothing to this one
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

// Keeps the folders a write or an edit that did not fail landed in for Worked, which takes them as the call ends
func (r *registrant) keepWorked(call *tools.Call, out string, dirs []string) {
	if len(dirs) == 0 || call.Env == nil || call.Env.Worked == nil || call.Args == nil || tools.Failed(out) {
		return
	}
	r.landed.Store(argsKey(call.Args), dirs)
}

// Folders a finished write or edit landed its files in
func (r *registrant) worked(_ *tools.Env, args map[string]any, _ string) []string {
	kept, ok := r.landed.LoadAndDelete(argsKey(args))
	if !ok {
		return nil
	}
	return kept.([]string)
}

// Identity of the arguments of a call: the one map both its handler and its Worked are handed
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
	if !isText {
		return failure("the search pattern is " + kind(call.Args["pattern"]) + ", expected text")
	}
	c := searchCall{pattern: pattern, target: target, path: path, glob: text(call.Args, "file_glob", ""),
		limit: max(1, paging(call.Args["limit"], searchLimit)), offset: max(0, paging(call.Args["offset"], 0)),
		mode: text(call.Args, "output_mode", "content"), context: max(0, paging(call.Args["context"], 0)), order: text(call.Args, "order", "discovery")}
	return r.with(ctx, call, func(o *ops) string { return o.searchTool(c) })
}

// serverHandles reports whether a language server accepts files with the extension.
func (o *ops) serverHandles(extension string) bool {
	return extension != "" && o.host && o.r.checkers.Handles(o.cfg, extension)
}

// Whether a language server checks the file
func (o *ops) serverChecks(path string) bool {
	return o.host && o.r.checkers.Checks(o.cfg, path)
}

// Diagnostics a write brought in, from a language server that checks the file, late ones going to the session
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

// Groups returns the file tools' group, with the files section as its options.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: group, Sections: []string{filesconfig.Key}, Order: 10}}
}
