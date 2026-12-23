// Package memory integrates RetainDB as an external memory service with semantic recall, exchange ingestion, and file tools.
package memory

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	retaindbconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/retaindb/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	name  = "retaindb"
	title = "RetainDB"
	site  = "https://retaindb.com"
	// Maximum character count returned when reading a stored file before setting truncated.
	readChars = 32000
	// Retry delay after a failed queue flush.
	retryWait = 30 * time.Second
	// Lock acquisition timeout for modifying the persistent send queue.
	queueWait = 10 * time.Second
	// Maximum time Close waits for background flush and seed tasks.
	closeWait = 5 * time.Second
	// Maximum length for a plain-text error response to be included directly.
	refusalChars = 300
	// Maximum JSON response body size accepted from RetainDB.
	maxReply = 8 << 20
	// Maximum local file size accepted for upload to RetainDB.
	maxUpload = 100 << 20
)

// RetainDB tool names.
const (
	Profile  = "retaindb_profile"
	Search   = "retaindb_search"
	Context  = "retaindb_context"
	Remember = "retaindb_remember"
	Forget   = "retaindb_forget"
	Upload   = "retaindb_upload_file"
	Files    = "retaindb_list_files"
	Read     = "retaindb_read_file"
	Ingest   = "retaindb_ingest_file"
	Delete   = "retaindb_delete_file"
)

// unrelated is the message a retaindb_context result carries when nothing relevant turned up.
const unrelated = "No relevant memories found."

// File extensions always treated as text regardless of MIME type.
var textExtensions = []string{".txt", ".md", ".csv", ".json", ".yaml", ".yml", ".xml", ".html", ".py", ".js", ".ts", ".go", ".rs", ".sh",
	".toml", ".ini", ".log"}

type kinds struct {
	// Tool registry used to enforce file-read guards on uploads.
	guard *tools.Registry
}

func Register(registry *memory.Registry, guard *tools.Registry) {
	registry.Register(kinds{guard: guard})
}

func (k kinds) Kinds() []memory.Kind {
	return []memory.Kind{{
		Name: name, Title: title, About: "Hosted memory that recalls by meaning and stores files", Site: site,
		Settings: []string{retaindbconfig.APIKey, retaindbconfig.Project, retaindbconfig.User, retaindbconfig.Agent, retaindbconfig.BaseURL},
		Tools:    defs(),
		Lacks: func(cfg *config.Config) string {
			if strings.TrimSpace(cfg.GetString(retaindbconfig.APIKey)) == "" {
				return "Requires a RetainDB API key."
			}
			return ""
		},
		Prompt: func(cfg *config.Config) string {
			return fmt.Sprintf("# RetainDB memory\nEnabled, project %s. Search memories with retaindb_search, save facts with retaindb_remember, "+
				"read the user profile with retaindb_profile, and recall task context with retaindb_context.", project(cfg))
		},
		Open: func(cfg *config.Config) (memory.Service, error) { return open(cfg, k.guard) },
	}}
}

func schema(tool, description string, properties map[string]any, required ...string) map[string]any {
	if properties == nil {
		properties = map[string]any{}
	}
	listed := make([]any, len(required))
	for i, field := range required {
		listed[i] = field
	}
	return map[string]any{"name": tool, "description": description,
		"parameters": map[string]any{"type": "object", "properties": properties, "required": listed}}
}

func prop(description, kind string, extra map[string]any) map[string]any {
	out := tools.Property(cmp.Or(kind, "string"), description)
	for key, value := range extra {
		out[key] = value
	}
	return out
}

func defs() []tools.Def {
	def := func(id, title, about string, effect tools.Effect, icon string, view tools.ViewKind, description string, properties map[string]any,
		returns map[string]any, needed ...string) tools.Def {
		return tools.Def{Name: id, Title: title, About: about, Effect: effect, Icon: icon, ViewKind: view,
			Schema: schema(id, description, properties, needed...), Returns: result(returns), Untrusted: effect == tools.ReadOnly}
	}
	return []tools.Def{
		def(Profile, "RetainDB profile", "Read your RetainDB user profile", tools.ReadOnly, tools.IconRead, tools.ViewFileRead,
			"Get the user's long-term profile: preferences, facts, and patterns.", nil,
			map[string]any{"memories": list("Memories RetainDB keeps about the user.", memoryItem)}),
		def(Search, "RetainDB search", "Search memories stored in RetainDB", tools.ReadOnly, tools.IconSearch, tools.ViewSearchResults,
			"Search stored memories semantically and return ranked results.",
			map[string]any{"query": prop("What to search for.", "", nil), "top_k": prop("Maximum results (default 8, max 20).", "integer", nil)},
			map[string]any{"results": list("Matching memories, best first.", memoryItem)}, "query"),
		def(Context, "RetainDB context", "Recall memories relevant to the task", tools.ReadOnly, tools.IconSearch, tools.ViewSearchResults,
			"Return the user profile and memories most relevant to the current task.",
			map[string]any{"query": prop("The current task or question.", "", nil)},
			map[string]any{"profile": list("Facts known about the user.", tools.Property("string", "One fact.")),
				"relevant": list("Memories relevant to the task.", tools.Property("string", "One memory.")),
				"message":  tools.Property("string", "Set when neither list holds anything: "+unrelated)}, "query"),
		def(Remember, "RetainDB remember", "Save a fact in RetainDB", tools.Mutates, tools.IconRecord, tools.ViewUnspecified,
			"Store a fact, preference, or decision in long-term memory.",
			map[string]any{"content": prop("The fact to remember.", "", nil),
				"memory_type": prop("Memory type (default factual).", "", map[string]any{"enum": []any{"factual", "preference",
					"goal", "instruction", "event", "opinion"}}),
				"importance": prop("Importance score from 0 to 1 (default 0.7).", "number", nil)}, nil, "content"),
		opaque(def(Forget, "RetainDB forget", "Delete a memory from RetainDB", tools.Mutates, tools.IconKill, tools.ViewUnspecified,
			"Delete a memory by ID.", map[string]any{"memory_id": prop("Memory ID to delete.", "", nil)}, nil, "memory_id")),
		def(Upload, "RetainDB upload", "Upload a file to RetainDB", tools.Mutates, tools.IconWrite, tools.ViewUnspecified,
			"Upload a local file to RetainDB and return its rdb:// URI.",
			map[string]any{"local_path": prop("Local file path (absolute or relative to the working directory).", "", nil),
				"remote_path": prop("Destination path in RetainDB, such as /reports/q1.pdf.", "", nil),
				"scope":       prop("Access scope (default PROJECT).", "", map[string]any{"enum": []any{"USER", "PROJECT", "ORG"}}),
				"ingest":      prop("Extract memories from the file after upload (default false).", "boolean", nil)},
			map[string]any{"file": fileItem, "ingest": map[string]any{"type": "object",
				"description": "RetainDB's answer to making the file searchable, present when the call asked for it."}}, "local_path"),
		def(Files, "RetainDB files", "List files stored in RetainDB", tools.ReadOnly, tools.IconFind, tools.ViewSearchResults,
			"List files in the RetainDB file store.",
			map[string]any{"prefix": prop("Path prefix filter, such as /reports/.", "", nil),
				"limit": prop("Maximum files to return (default 50).", "integer", nil)},
			map[string]any{"files": list("Stored files.", fileItem)}),
		opaque(def(Read, "RetainDB read file", "Read a file stored in RetainDB", tools.ReadOnly, tools.IconRead, tools.ViewFileRead,
			"Read the text content of a stored file by ID.",
			map[string]any{"file_id": prop("File ID from an upload or file listing.", "", nil)},
			map[string]any{"file_id": tools.Property("string", "The file's ID."),
				"rdb_uri": tools.Property("string", "The file's address in RetainDB."),
				"name":    tools.Property("string", "Name of the file."),
				"content": map[string]any{"type": []any{"string", "null"},
					"description": fmt.Sprintf("Text of the file, at most %d characters, or null for a binary file.", readChars)},
				"note":      tools.Property("string", "Why content is null."),
				"truncated": tools.Property("boolean", "True when the file holds more text than content.")}, "file_id")),
		opaque(def(Ingest, "RetainDB ingest", "Make a stored file searchable", tools.Mutates, tools.IconRecord, tools.ViewUnspecified,
			"Extract memories from a stored file so its contents are searchable.", map[string]any{"file_id": prop("File ID.", "", nil)},
			nil, "file_id")),
		opaque(def(Delete, "RetainDB delete file", "Delete a file from RetainDB", tools.Mutates, tools.IconKill, tools.ViewUnspecified,
			"Delete a stored file.", map[string]any{"file_id": prop("File ID to delete.", "", nil)}, nil, "file_id")),
	}
}

// opaque drops the memory and file IDs from the arguments clients are shown, so a label never previews an internal ID.
func opaque(def tools.Def) tools.Def {
	def.Shown = func(_ *config.Config, args map[string]any) map[string]any {
		delete(args, "memory_id")
		delete(args, "file_id")
		return args
	}
	return def
}

// memoryItem is one memory in a RetainDB result.
var memoryItem = map[string]any{"type": "object", "properties": map[string]any{
	"id":          tools.Property("string", "The memory's ID."),
	"content":     tools.Property("string", "The memory."),
	"memory_type": tools.Property("string", "Kind of memory, such as factual or preference."),
}}

// fileItem is one stored file in a RetainDB result.
var fileItem = map[string]any{"type": "object", "properties": map[string]any{
	"id":      tools.Property("string", "The file's ID."),
	"rdb_uri": tools.Property("string", "The file's address in RetainDB."),
	"path":    tools.Property("string", "The file's path in RetainDB."),
	"name":    tools.Property("string", "Name of the file."),
	"size":    tools.Property("integer", "Size of the file in bytes."),
}}

// list is a JSON Schema array of item.
func list(description string, item map[string]any) map[string]any {
	return map[string]any{"type": "array", "description": description, "items": item}
}

// result is the JSON Schema for a RetainDB tool result: fields on success, which may carry more from RetainDB's answer, or the
// failure fields.
func result(fields map[string]any) map[string]any {
	properties := map[string]any{
		"error": tools.Property("string", "Why the call failed. The other fields are absent."),
		"hint":  tools.Property("string", "The argument the call was missing."),
		"text":  tools.Property("string", "RetainDB's answer when it was not JSON."),
	}
	for key, value := range fields {
		properties[key] = value
	}
	return map[string]any{"type": "object", "properties": properties, "additionalProperties": true}
}

// service implements RetainDB recall, file tools, and a cross-process persistent exchange queue.
type service struct {
	cfg    *config.Config
	guard  *tools.Registry
	client *http.Client
	queue  string
	wake   chan struct{}
	stop   chan struct{}
	done   chan struct{}
	seeded sync.WaitGroup
	// Prefetched recall strings keyed by session ID, consumed on the next Recall.
	readyMu sync.Mutex
	ready   map[string]string
}

func open(cfg *config.Config, guard *tools.Registry) (memory.Service, error) {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "memory")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &service{cfg: cfg, guard: guard, client: web.Client(cfg, 0, true), queue: filepath.Join(dir, "retaindb-queue.json"),
		wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}), ready: map[string]string{}}
	go s.drain()
	s.seed()
	return s, nil
}

func (s *service) base() string {
	return strings.TrimRight(cmp.Or(strings.TrimSpace(s.cfg.GetString(retaindbconfig.BaseURL)), retaindbconfig.DefaultBaseURL), "/")
}

func (s *service) project() string { return project(s.cfg) }

// project returns the configured RetainDB project or defaults to icebath-<profile>.
func project(cfg *config.Config) string {
	return cmp.Or(strings.TrimSpace(cfg.GetString(retaindbconfig.Project)), "icebath-"+cfg.Profile())
}

func (s *service) user() string {
	return cmp.Or(strings.TrimSpace(s.cfg.GetString(retaindbconfig.User)), "default")
}

func (s *service) agent() string {
	return cmp.Or(strings.TrimSpace(s.cfg.GetString(retaindbconfig.Agent)), "icebath")
}

// do sends an HTTP request with an optional JSON body and decodes the response.
func (s *service) do(ctx context.Context, method, path string, query url.Values, body any, timeout time.Duration) (any, error) {
	var reader io.Reader
	contentType := ""
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader, contentType = bytes.NewReader(data), "application/json"
	}
	data, err := s.send(ctx, method, path, query, reader, contentType, timeout, maxReply)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, nil
	}
	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		return map[string]any{"text": string(data)}, nil
	}
	return decoded, nil
}

func (s *service) send(ctx context.Context, method, path string, query url.Values, body io.Reader, contentType string,
	timeout time.Duration, limit int64) ([]byte, error) {
	target := s.base() + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s.cfg.GetString(retaindbconfig.APIKey)), "Bearer "))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("X-API-Key", token)
	request.Header.Set("Accept", "application/json")
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := s.client.Do(request)
	if err != nil {
		return nil, unreached(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, unreached(err)
	}
	oversized := int64(len(data)) > limit
	if oversized {
		data = data[:limit]
	}
	if response.StatusCode >= 400 {
		return nil, &refusal{status: response.StatusCode, said: reason(response.StatusCode, data)}
	}
	if oversized {
		return data, &tooLarge{limit: limit}
	}
	return data, nil
}

// tooLarge reports that RetainDB sent a response body exceeding the read cap.
type tooLarge struct {
	limit int64
}

func (e *tooLarge) Error() string {
	return "RetainDB sent a reply larger than " + strs.Bytes(e.limit) + "."
}

// refusal represents an HTTP 4xx/5xx error response from RetainDB.
type refusal struct {
	status int
	said   string
}

func (r *refusal) Error() string {
	return "RetainDB refused the request: " + strs.Sentence(r.said)
}

// lasting reports whether the refusal indicates a permanent payload error that should not be retried.
func (r *refusal) lasting() bool {
	switch r.status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// unreached formats a network or context error without exposing the endpoint URL.
func unreached(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("RetainDB timed out.")
	case errors.Is(err, context.Canceled):
		return errors.New("The RetainDB request was canceled.")
	}
	if failed, ok := errors.AsType[*url.Error](err); ok {
		err = failed.Err
	}
	// Strip the base URL (which may use an env variable) from the error message.
	return fmt.Errorf("RetainDB could not be reached: %s", strs.Sentence(httpx.Unaddressed(err).Error()))
}

// reason extracts a concise error summary from a JSON or short plain-text response, falling back to the HTTP status text.
func reason(status int, data []byte) string {
	var answer map[string]any
	if json.Unmarshal(data, &answer) == nil {
		for _, value := range []any{answer["error"], answer["message"], answer["detail"]} {
			switch v := value.(type) {
			case string:
				if text := strs.Line(v); text != "" {
					return text
				}
			case map[string]any:
				if text, _ := v["message"].(string); strs.Line(text) != "" {
					return strs.Line(text)
				}
			}
		}
	} else if text := strs.Line(string(data)); text != "" && len(text) <= refusalChars && !strings.HasPrefix(text, "<") {
		return text
	}
	return cmp.Or(http.StatusText(status), fmt.Sprintf("status %d", status))
}

func (s *service) scoped(session string, extra map[string]any) map[string]any {
	out := map[string]any{"project": s.project(), "user_id": s.user(), "session_id": session}
	for key, value := range extra {
		out[key] = value
	}
	return out
}

func (s *service) profile(ctx context.Context) (any, error) {
	return s.do(ctx, http.MethodGet, "/v1/memory/profile/"+url.PathEscape(s.user()), url.Values{"project": {s.project()},
		"include_pending": {"true"}}, nil, 8*time.Second)
}

func (s *service) query(ctx context.Context, session, query string) (any, error) {
	return s.do(ctx, http.MethodPost, "/v1/context/query", nil, s.scoped(session, map[string]any{"query": query, "include_memories": true,
		"max_tokens": 1200}), 8*time.Second)
}

func (s *service) remember(ctx context.Context, session, content, kind string, importance float64) (any, error) {
	return s.do(ctx, http.MethodPost, "/v1/memory", nil, s.scoped(session, map[string]any{"content": content, "memory_type": kind,
		"importance": importance, "write_mode": "sync"}), 5*time.Second)
}

// seed uploads the profile's SOUL.md identity file if present.
func (s *service) seed() {
	data, err := os.ReadFile(filepath.Join(s.cfg.ProfileDir(s.cfg.Profile()), "SOUL.md"))
	soul := strings.TrimSpace(strings.TrimPrefix(string(data), "\xef\xbb\xbf"))
	if err != nil || soul == "" {
		return
	}
	s.seeded.Go(func() {
		_, _ = s.do(context.Background(), http.MethodPost, "/v1/memory/agent/"+url.PathEscape(s.agent())+"/seed", nil,
			map[string]any{"project": s.project(), "content": soul, "source": "soul_md"}, 20*time.Second)
	})
}

// compact returns value as a single-line string, or empty if not a string.
func compact(value any) string {
	text, _ := value.(string)
	return strs.Line(text)
}

// fresh returns up to five unseen memory contents from items, updating seen.
func fresh(items any, seen map[string]bool) []string {
	list, _ := items.([]any)
	var out []string
	for _, item := range list {
		if len(out) == 5 {
			break
		}
		fields, _ := item.(map[string]any)
		content := compact(fields["content"])
		key := strings.ToLower(content)
		if content != "" && !seen[key] {
			seen[key] = true
			out = append(out, content)
		}
	}
	return out
}

func bullets(items []string) []string {
	if len(items) == 0 {
		return []string{"- None"}
	}
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = "- " + item
	}
	return out
}

// recalled fetches up to five unique profile and relevant memories for query.
func (s *service) recalled(ctx context.Context, session, query string) (known, relevant []string, err error) {
	found, err := s.query(ctx, session, query)
	if err != nil {
		return nil, nil, err
	}
	profile, err := s.profile(ctx)
	if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	profileFields, _ := profile.(map[string]any)
	queryFields, _ := found.(map[string]any)
	return fresh(profileFields["memories"], seen), fresh(queryFields["results"], seen), nil
}

// overlay formats recalled profile and relevant memories into a single context block.
func (s *service) overlay(ctx context.Context, session, query string) (string, error) {
	known, relevant, err := s.recalled(ctx, session, query)
	if err != nil || len(known) == 0 && len(relevant) == 0 {
		return "", err
	}
	lines := append([]string{"[RetainDB context]", "Profile:"}, bullets(known)...)
	lines = append(lines, "Relevant memories:")
	return strings.Join(append(lines, bullets(relevant)...), "\n"), nil
}

// reasoning selects synthesis effort based on query length.
func reasoning(query string) string {
	switch n := len([]rune(query)); {
	case n < 120:
		return "low"
	case n < 400:
		return "medium"
	}
	return "high"
}

// Recall returns prefetched context for session if available, or queries RetainDB directly.
func (s *service) Recall(ctx context.Context, session string, ask memory.Ask) (string, error) {
	s.readyMu.Lock()
	readied, ok := s.ready[session]
	delete(s.ready, session)
	s.readyMu.Unlock()
	if ok && readied != "" {
		return readied, nil
	}
	return s.recall(ctx, session, ask.Query)
}

// Queue prefetches RetainDB context in the background for the next turn.
func (s *service) Queue(ctx context.Context, session string, ask memory.Ask) error {
	recalled, err := s.recall(ctx, session, ask.Query)
	if err != nil {
		return err
	}
	s.readyMu.Lock()
	defer s.readyMu.Unlock()
	if len(s.ready) >= mostReady {
		clear(s.ready)
	}
	s.ready[session] = recalled
	return nil
}

// Maximum number of sessions cached in ready.
const mostReady = 256

// recall fetches the context overlay and user synthesis concurrently.
func (s *service) recall(ctx context.Context, session, query string) (string, error) {
	var wait sync.WaitGroup
	var overlay, synthesis string
	var overlayErr error
	wait.Go(func() { overlay, overlayErr = s.overlay(ctx, session, query) })
	wait.Go(func() {
		answer, err := s.do(ctx, http.MethodPost, "/v1/memory/profile/"+url.PathEscape(s.user())+"/ask", nil,
			map[string]any{"project": s.project(), "query": query, "reasoning_level": reasoning(query)}, 8*time.Second)
		if err == nil {
			fields, _ := answer.(map[string]any)
			synthesis = strings.TrimSpace(cmp.Or(compact(fields["answer"]), compact(fields["response"])))
		}
	})
	wait.Wait()
	var parts []string
	if overlay != "" {
		parts = append(parts, overlay)
	}
	if synthesis != "" {
		parts = append(parts, "[RetainDB synthesis about the user]\n"+synthesis)
	}
	if len(parts) == 0 {
		return "", overlayErr
	}
	return strings.Join(parts, "\n\n"), nil
}

// queued represents a pending exchange waiting to be uploaded.
type queued struct {
	ID       string           `json:"id"`
	Session  string           `json:"session"`
	Messages []map[string]any `json:"messages"`
}

func (s *service) read() []queued {
	var waiting []queued
	if data, err := os.ReadFile(s.queue); err == nil {
		_ = json.Unmarshal(data, &waiting)
	}
	return waiting
}

// change updates the persistent send queue while holding the cross-process file lock.
func (s *service) change(fn func(waiting []queued) []queued) error {
	release, err := fsx.Lock(context.Background(), s.queue+".lock", queueWait)
	if err != nil {
		return err
	}
	defer release()
	waiting := fn(s.read())
	if len(waiting) == 0 {
		if err := os.Remove(s.queue); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	data, err := json.Marshal(waiting)
	if err != nil {
		return err
	}
	return fsx.Replace(s.queue, data, 0o600)
}

func (s *service) enqueue(item queued) error {
	item.ID = strs.Random(8)
	err := s.change(func(waiting []queued) []queued { return append(waiting, item) })
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return err
}

// drain uploads queued exchanges sequentially, backing off on failures or lock contention.
func (s *service) drain() {
	defer close(s.done)
	for {
		wait := retryWait
		if s.flush() {
			wait = 0
		}
		var timer <-chan time.Time
		if wait > 0 {
			timer = time.After(wait)
		}
		select {
		case <-s.stop:
			return
		case <-timer:
		case <-s.wake:
		}
	}
}

// flush drains queued exchanges under a lease lock, dropping entries permanently rejected by the server.
func (s *service) flush() bool {
	release, held, err := fsx.TryLock(s.queue + ".lease")
	if err != nil || !held {
		return false
	}
	defer release()
	for {
		select {
		case <-s.stop:
			return true
		default:
		}
		waiting := s.read()
		if len(waiting) == 0 {
			return true
		}
		item := waiting[0]
		if _, err := s.do(context.Background(), http.MethodPost, "/v1/memory/ingest/session", nil,
			s.scoped(item.Session, map[string]any{"messages": item.Messages, "write_mode": "sync"}), 15*time.Second); err != nil {
			refused, ok := errors.AsType[*refusal](err)
			if !ok || !refused.lasting() {
				return false
			}
			log.Warn().Str("profile", s.cfg.Profile()).Str("session", item.Session).Err(err).
				Msg("Dropped queued exchange permanently rejected by RetainDB")
		}
		if err := s.change(func(waiting []queued) []queued {
			out := waiting[:0]
			for _, other := range waiting {
				if other.ID != item.ID {
					out = append(out, other)
				}
			}
			return out
		}); err != nil {
			return false
		}
	}
}

func (s *service) Sync(_ context.Context, session string, turn memory.Exchange) error {
	now := time.Now().UTC().Format(time.RFC3339)
	return s.enqueue(queued{Session: session, Messages: []map[string]any{
		{"role": "user", "content": turn.User, "timestamp": now},
		{"role": "assistant", "content": turn.Assistant, "timestamp": now},
	}})
}

// Exchanges are synced at turn end, so session end requires no action.
func (s *service) Ended(context.Context, string, []memory.Exchange) error { return nil }

func (s *service) Compacted(context.Context, string, []memory.Exchange) error { return nil }

// Wrote mirrors newly added memory entries into RetainDB.
func (s *service) Wrote(ctx context.Context, session string, write memory.Write) error {
	if write.Action != memory.OpAdd || write.Content == "" {
		return nil
	}
	kind := "factual"
	if write.Target == memory.User {
		kind = "preference"
	}
	_, err := s.remember(ctx, session, write.Content, kind, 0.7)
	return err
}

func (s *service) Close() error {
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	ended := make(chan struct{})
	go func() {
		<-s.done
		s.seeded.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(closeWait):
	}
	s.client.CloseIdleConnections()
	return nil
}

func number(value any, fallback float64) float64 {
	switch v := value.(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case string:
		var parsed float64
		if _, err := fmt.Sscan(v, &parsed); err == nil {
			return parsed
		}
	}
	return fallback
}

func text(value any) string {
	s, _ := value.(string)
	return strings.TrimSpace(s)
}

// requirement is the string field a tool requires and how a refusal names it.
type requirement struct{ field, said string }

// Required string fields per tool, built on first use.
var required = sync.OnceValue(func() map[string]requirement {
	return map[string]requirement{
		Search: {"query", "search query"}, Context: {"query", "task or question"}, Remember: {"content", "content to remember"},
		Forget: {"memory_id", "memory ID"}, Upload: {"local_path", "local file path"}, Read: {"file_id", "file ID"},
		Ingest: {"file_id", "file ID"}, Delete: {"file_id", "file ID"},
	}
})

// Handle executes a RetainDB tool call.
func (s *service) Handle(ctx context.Context, call *tools.Call) string {
	args := call.Args
	if needed, ok := required()[call.Name]; ok && text(args[needed.field]) == "" {
		return tools.JSON(map[string]any{"error": "Missing required parameter: " + needed.said + ".", "hint": needed.field + " is required."})
	}
	var out any
	var err error
	switch call.Name {
	case Profile:
		out, err = s.profile(ctx)
	case Search:
		out, err = s.do(ctx, http.MethodPost, "/v1/memory/search", nil, s.scoped(call.SessionID, map[string]any{"query": text(args["query"]),
			"top_k": min(int(number(args["top_k"], 8)), 20), "include_pending": true}), 8*time.Second)
	case Context:
		var known, relevant []string
		known, relevant, err = s.recalled(ctx, call.SessionID, text(args["query"]))
		recalled := map[string]any{"profile": strs.List(known), "relevant": strs.List(relevant)}
		if len(known)+len(relevant) == 0 {
			recalled["message"] = unrelated
		}
		out = recalled
	case Remember:
		out, err = s.remember(ctx, call.SessionID, text(args["content"]), cmp.Or(text(args["memory_type"]), "factual"),
			number(args["importance"], 0.7))
	case Forget:
		out, err = s.do(ctx, http.MethodDelete, "/v1/memory/"+url.PathEscape(text(args["memory_id"])), nil, nil, 5*time.Second)
	case Upload:
		out, err = s.upload(ctx, call)
	case Files:
		query := url.Values{"project": {s.project()}, "limit": {fmt.Sprint(int(number(args["limit"], 50)))}}
		if prefix := text(args["prefix"]); prefix != "" {
			query.Set("prefix", prefix)
		}
		out, err = s.do(ctx, http.MethodGet, "/v1/files", query, nil, 8*time.Second)
	case Read:
		out, err = s.readFile(ctx, text(args["file_id"]))
	case Ingest:
		out, err = s.ingest(ctx, text(args["file_id"]))
	case Delete:
		out, err = s.do(ctx, http.MethodDelete, "/v1/files/"+url.PathEscape(text(args["file_id"])), nil, nil, 5*time.Second)
	default:
		return tools.JSON(map[string]any{"error": "Unknown RetainDB tool: " + call.Name + "."})
	}
	if err != nil {
		return tools.JSON(map[string]any{"error": tools.BoundError(err.Error())})
	}
	return tools.JSON(out)
}

func (s *service) ingest(ctx context.Context, id string) (any, error) {
	return s.do(ctx, http.MethodPost, "/v1/files/"+url.PathEscape(id)+"/ingest", nil, map[string]any{"project": s.project(),
		"user_id": s.user(), "agent_id": s.agent()}, 60*time.Second)
}

// upload streams a local file (checked against tool read guards and the upload size cap) to RetainDB.
func (s *service) upload(ctx context.Context, call *tools.Call) (any, error) {
	local := fsx.ExpandHome(text(call.Args["local_path"]))
	if !filepath.IsAbs(local) {
		local = filepath.Join(call.Env.Cwd, local)
	}
	local = filepath.Clean(local)
	if s.guard != nil {
		if refusal := s.guard.Unreadable(call.Env.Config, local); refusal != "" {
			return map[string]any{"error": refusal}, nil
		}
	}
	info, err := os.Stat(local)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{"error": "File not found: " + local + "."}, nil
	}
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return map[string]any{"error": "Cannot upload a folder: " + local + "."}, nil
	}
	if info.Size() > maxUpload {
		return map[string]any{"error": "File exceeds the " + strs.Bytes(maxUpload) + " upload limit: " + local + "."}, nil
	}
	f, err := os.Open(local)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{"error": "File not found: " + local + "."}, nil
	}
	if err != nil {
		return nil, err
	}
	if openInfo, err := f.Stat(); err != nil {
		_ = f.Close()
		return nil, err
	} else if openInfo.IsDir() {
		_ = f.Close()
		return map[string]any{"error": "Cannot upload a folder: " + local + "."}, nil
	} else if openInfo.Size() > maxUpload {
		_ = f.Close()
		return map[string]any{"error": "File exceeds the " + strs.Bytes(maxUpload) + " upload limit: " + local + "."}, nil
	}
	base := filepath.Base(local)
	remote := cmp.Or(text(call.Args["remote_path"]), "/"+base)
	scope := strings.ToUpper(cmp.Or(text(call.Args["scope"]), "PROJECT"))
	kind := "application/octet-stream"
	if found := mime.TypeByExtension(filepath.Ext(base)); found != "" {
		kind, _, _ = strings.Cut(found, ";")
	}
	pr, pw := io.Pipe()
	form := multipart.NewWriter(pw)
	contentType := form.FormDataContentType()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer f.Close()
		write := func() error {
			if err := form.WriteField("path", remote); err != nil {
				return err
			}
			if err := form.WriteField("scope", scope); err != nil {
				return err
			}
			part, err := form.CreatePart(map[string][]string{
				"Content-Disposition": {fmt.Sprintf(`form-data; name="file"; filename="%s"`, strings.ReplaceAll(base, `"`, `%22`))},
				"Content-Type":        {kind}})
			if err != nil {
				return err
			}
			n, err := io.Copy(part, io.LimitReader(f, maxUpload+1))
			if err != nil {
				return err
			}
			if n > maxUpload {
				return fmt.Errorf("File exceeds the %s upload limit.", strs.Bytes(maxUpload))
			}
			return form.Close()
		}
		_ = pw.CloseWithError(write())
	}()
	defer func() {
		_ = pr.Close()
		<-done
	}()
	answer, err := s.send(ctx, http.MethodPost, "/v1/files", nil, pr, contentType, 30*time.Second, maxReply)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(answer, &result); err != nil {
		return map[string]any{"text": string(answer)}, nil
	}
	if ingest, _ := call.Args["ingest"].(bool); ingest {
		file, _ := result["file"].(map[string]any)
		if id := text(file["id"]); id != "" {
			result["ingest"], _ = s.ingest(ctx, id)
		}
	}
	return result, nil
}

// readFile fetches a stored file's text up to readChars, or reports why binary content is omitted.
func (s *service) readFile(ctx context.Context, id string) (any, error) {
	info, err := s.do(ctx, http.MethodGet, "/v1/files/"+url.PathEscape(id), nil, nil, 8*time.Second)
	if err != nil {
		return nil, err
	}
	fields, _ := info.(map[string]any)
	file, _ := fields["file"].(map[string]any)
	out := map[string]any{"file_id": id, "rdb_uri": file["rdb_uri"], "name": file["name"]}
	kind := strings.ToLower(text(file["mime_type"]))
	isText := strings.HasPrefix(kind, "text/") || strings.Contains(kind, "json")
	for _, extension := range textExtensions {
		isText = isText || strings.HasSuffix(strings.ToLower(text(file["name"])), extension)
	}
	if !isText {
		out["content"] = nil
		out["note"] = fmt.Sprintf("Binary file (%s) cannot be displayed as text.", cmp.Or(kind, "unknown type"))
		return out, nil
	}
	data, err := s.send(ctx, http.MethodGet, "/v1/files/"+url.PathEscape(id)+"/content", nil, nil, "", 30*time.Second, readChars*4+1)
	truncated := false
	if _, big := errors.AsType[*tooLarge](err); big {
		truncated, err = true, nil
		// Trailing incomplete UTF-8 bytes are trimmed if the byte limit split a multi-byte rune.
		if r, size := utf8.DecodeLastRune(data); r == utf8.RuneError && size == 1 {
			for i := 1; i < utf8.UTFMax && i <= len(data); i++ {
				if utf8.RuneStart(data[len(data)-i]) {
					if !utf8.FullRune(data[len(data)-i:]) {
						data = data[:len(data)-i]
					}
					break
				}
			}
		}
	}
	if err != nil {
		return nil, err
	}
	content := string(data)
	if utf8.RuneCountInString(content) > readChars {
		content, truncated = strs.Head(content, readChars), true
	}
	out["content"] = content
	if truncated {
		out["truncated"] = true
	}
	return out, nil
}
