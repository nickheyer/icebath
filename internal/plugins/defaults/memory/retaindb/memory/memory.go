// RetainDB as an outside memory service: it recalls what matters for each message, keeps every exchange and the agent's notes, and gives
// the agent tools to search, remember, forget and keep files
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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	retaindbconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/retaindb/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	name  = "retaindb"
	title = "RetainDB"
	site  = "https://retaindb.com"
	// Most text of a stored file the model is handed
	readChars = 32000
	// Longest a queued exchange waits before it is sent again after a failure
	retryWait = 30 * time.Second
	// Longest a change of the queue waits for another process holding it
	queueWait = 10 * time.Second
	// Longest Close waits for the exchange being sent
	closeWait = 5 * time.Second
	// Most characters of a refusal the service answers with that are kept
	refusalChars = 300
)

// Names of the tools of RetainDB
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

// What retaindb_context answers when memory holds nothing that bears on the task
const Unrelated = "Nothing in memory bears on this."

// Extensions read as text whatever the type the service gives
var textExtensions = []string{".txt", ".md", ".csv", ".json", ".yaml", ".yml", ".xml", ".html", ".py", ".js", ".ts", ".go", ".rs", ".sh",
	".toml", ".ini", ".log"}

type kinds struct {
	// Tools whose guards refuse the files a model may not upload, such as credential stores
	guard *tools.Registry
}

func Register(registry *memory.Registry, guard *tools.Registry) {
	registry.Register(kinds{guard: guard})
}

func (k kinds) Kinds() []memory.Kind {
	return []memory.Kind{{
		Name: name, Title: title, About: "Hosted memory that recalls by meaning and keeps files", Site: site,
		Settings: []string{retaindbconfig.APIKey, retaindbconfig.Project, retaindbconfig.User, retaindbconfig.Agent, retaindbconfig.BaseURL},
		Tools:    defs(),
		Lacks: func(cfg *config.Config) string {
			if strings.TrimSpace(cfg.GetString(retaindbconfig.APIKey)) == "" {
				return "It needs a RetainDB API key."
			}
			return ""
		},
		Prompt: func(cfg *config.Config) string {
			return fmt.Sprintf("# RetainDB memory\nOn, project %s. Find memories with retaindb_search, keep facts with retaindb_remember, read "+
				"what is known of the user with retaindb_profile, and recall what matters for the task with retaindb_context.", project(cfg))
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
	def := func(id, title, about string, effect tools.Effect, icon, description string, properties map[string]any, needed ...string) tools.Def {
		return tools.Def{Name: id, Title: title, About: about, Effect: effect, Icon: icon, Schema: schema(id, description, properties, needed...),
			Untrusted: effect == tools.ReadOnly}
	}
	return []tools.Def{
		def(Profile, "RetainDB profile", "Read what RetainDB knows of you", tools.ReadOnly, tools.IconRead,
			"Get the lasting profile of the user from long term memory: preferences, facts and patterns.", nil),
		def(Search, "RetainDB search", "Search the memories kept in RetainDB", tools.ReadOnly, tools.IconSearch,
			"Search the memories kept by meaning. Answers ranked results with how relevant each is.",
			map[string]any{"query": prop("What to search for.", "", nil), "top_k": prop("Most results, 8 when not given, 20 at most.", "integer", nil)},
			"query"),
		def(Context, "RetainDB context", "Recall what matters for the task in hand", tools.ReadOnly, tools.IconSearch,
			"What long term memory holds that matters most for the task in hand: what is known of the user, and the memories relevant to the task.",
			map[string]any{"query": prop("The task or question in hand.", "", nil)}, "query"),
		def(Remember, "RetainDB remember", "Keep a fact in RetainDB", tools.Mutates, tools.IconRecord,
			"Keep a fact, preference or decision in long term memory.",
			map[string]any{"content": prop("The fact to remember.", "", nil),
				"memory_type": prop("What kind of memory it is, factual when not given.", "", map[string]any{"enum": []any{"factual", "preference",
					"goal", "instruction", "event", "opinion"}}),
				"importance": prop("How much it matters, from 0 to 1, 0.7 when not given.", "number", nil)}, "content"),
		def(Forget, "RetainDB forget", "Delete a memory from RetainDB", tools.Mutates, tools.IconKill,
			"Delete one memory by its id.", map[string]any{"memory_id": prop("Id of the memory to delete.", "", nil)}, "memory_id"),
		def(Upload, "RetainDB upload", "Keep a file in RetainDB", tools.Mutates, tools.IconWrite,
			"Upload a file of this machine to the RetainDB file store. Answers an rdb:// address any agent can refer to.",
			map[string]any{"local_path": prop("Path of the file to upload, relative to the session's folder or absolute.", "", nil),
				"remote_path": prop("Where it goes in the store, such as /reports/q1.pdf.", "", nil),
				"scope":       prop("Who may read it, PROJECT when not given.", "", map[string]any{"enum": []any{"USER", "PROJECT", "ORG"}}),
				"ingest":      prop("Also take memories from the file once it is uploaded, false when not given.", "boolean", nil)}, "local_path"),
		def(Files, "RetainDB files", "List the files kept in RetainDB", tools.ReadOnly, tools.IconFind,
			"List the files in the store.",
			map[string]any{"prefix": prop("Start of the paths to list, such as /reports/.", "", nil),
				"limit": prop("Most files, 50 when not given.", "integer", nil)}),
		def(Read, "RetainDB read file", "Read a file kept in RetainDB", tools.ReadOnly, tools.IconRead,
			"Read the text of a stored file by its id.",
			map[string]any{"file_id": prop("Id of the file, as an upload or the list gave it.", "", nil)}, "file_id"),
		def(Ingest, "RetainDB ingest", "Make a kept file searchable", tools.Mutates, tools.IconRecord,
			"Take memories from a stored file and make what it holds searchable.", map[string]any{"file_id": prop("Id of the file.", "", nil)},
			"file_id"),
		def(Delete, "RetainDB delete file", "Delete a file kept in RetainDB", tools.Mutates, tools.IconKill,
			"Delete a stored file.", map[string]any{"file_id": prop("Id of the file to delete.", "", nil)}, "file_id"),
	}
}

// RetainDB for one profile: its own settings, the client that checks every address it reaches, and the exchanges waiting to be sent, kept
// in the profile's cache so a restart sends them still. Every icebath of the profile shares the queue: a change of it holds its lock, and
// one icebath at a time sends what waits, the one holding the lease
type service struct {
	cfg    *config.Config
	guard  *tools.Registry
	client *http.Client
	queue  string
	wake   chan struct{}
	stop   chan struct{}
	done   chan struct{}
	seeded sync.WaitGroup
	// Recall readied after the last turn of each session for its next one, which the next recall hands out and forgets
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

// Project the memories of the profile are kept under: the one its settings name, otherwise icebath and the profile's name
func project(cfg *config.Config) string {
	return cmp.Or(strings.TrimSpace(cfg.GetString(retaindbconfig.Project)), "icebath-"+cfg.Profile())
}

func (s *service) user() string {
	return cmp.Or(strings.TrimSpace(s.cfg.GetString(retaindbconfig.User)), "default")
}

func (s *service) agent() string {
	return cmp.Or(strings.TrimSpace(s.cfg.GetString(retaindbconfig.Agent)), "icebath")
}

// Sends one request with a JSON body when given, answering the decoded reply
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
	data, err := s.send(ctx, method, path, query, reader, contentType, timeout)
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
	timeout time.Duration) ([]byte, error) {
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
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, unreached(err)
	}
	if response.StatusCode >= 400 {
		return nil, &refusal{status: response.StatusCode, said: reason(response.StatusCode, data)}
	}
	return data, nil
}

// A request the service answered with an error status, and why in its words
type refusal struct {
	status int
	said   string
}

func (r *refusal) Error() string {
	return "RetainDB refused the request: " + strs.Sentence(r.said)
}

// Whether the service refused what the request holds, which sending it again never changes: not a key, an address or a moment it refused
func (r *refusal) lasting() bool {
	switch r.status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// Why the service could not be reached, as a sentence: the address it was asked at left out
func unreached(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("RetainDB did not answer in time.")
	case errors.Is(err, context.Canceled):
		return errors.New("The request to RetainDB was stopped.")
	}
	if failed, ok := errors.AsType[*url.Error](err); ok {
		err = failed.Err
	}
	// The address of the service, which its settings may name by a variable, is left out of the sentence as well
	return fmt.Errorf("RetainDB could not be reached: %s", strs.Sentence(httpx.Unaddressed(err).Error()))
}

// Why the service refused a request in its own words: the message of the error it answered with, otherwise its answer when that is short
// text, otherwise the name of the status, never the body of a reply as it came
func reason(status int, data []byte) string {
	var answer map[string]any
	if json.Unmarshal(data, &answer) == nil {
		for _, value := range []any{answer["error"], answer["message"], answer["detail"]} {
			switch v := value.(type) {
			case string:
				if text := strs.Line(v); text != "" {
					return strs.Clip(text, refusalChars)
				}
			case map[string]any:
				if text, _ := v["message"].(string); strs.Line(text) != "" {
					return strs.Clip(strs.Line(text), refusalChars)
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

// Hands the service the agent's SOUL.md, the identity its model of the agent starts from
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

// Text of a decoded value on one line, empty when it is not text
func compact(value any) string {
	text, _ := value.(string)
	return strs.Line(text)
}

// Up to five memories of the list not shown yet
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

// What is known of the user and the memories relevant to the query, up to five of each, none of them twice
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

// The profile and the memories relevant to the query as one block, empty when there are none
func (s *service) overlay(ctx context.Context, session, query string) (string, error) {
	known, relevant, err := s.recalled(ctx, session, query)
	if err != nil || len(known) == 0 && len(relevant) == 0 {
		return "", err
	}
	lines := append([]string{"[RetainDB context]", "Profile:"}, bullets(known)...)
	lines = append(lines, "Relevant memories:")
	return strings.Join(append(lines, bullets(relevant)...), "\n"), nil
}

// How hard the synthesis of the user thinks, by how long the message is
func reasoning(query string) string {
	switch n := len([]rune(query)); {
	case n < 120:
		return "low"
	case n < 400:
		return "medium"
	}
	return "high"
}

// What RetainDB recalls for the turn: the recall readied after the session's last turn when there is one, alpha's prefetch that hands out
// what its queue readied. Otherwise the overlay and the synthesis asked now with the question memory made of the message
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

// Readies in the background the recall of the session's next turn with what this one was searched with, alpha's queue_prefetch: the
// overlay and the synthesis asked now, kept for the next recall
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

// Most sessions whose next recall is kept readied at once
const mostReady = 256

// The overlay and the service's synthesis of the user for the query, asked at once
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
		parts = append(parts, "[RetainDB synthesis of the user]\n"+synthesis)
	}
	if len(parts) == 0 {
		return "", overlayErr
	}
	return strings.Join(parts, "\n\n"), nil
}

// An exchange waiting to be sent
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

// Changes the queue with its lock held, which every icebath of the profile takes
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

// Sends what waits in order, one at a time, waiting a while after a failure or while another icebath holds the lease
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

// Sends every exchange waiting while holding the lease, so no other icebath sends the same one. false when one failed and stays, or
// another icebath holds the lease and sends them. One the service refuses for what it holds goes, said in the log, so it never holds up
// those after it, as alpha's queue moves past a row that failed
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
				Msg("An exchange RetainDB refuses for what it holds was dropped from the queue of what waits to be sent")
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

// Every exchange is sent as it ends, so the end of the session adds nothing
func (s *service) Ended(context.Context, string, []memory.Exchange) error { return nil }

func (s *service) Compacted(context.Context, string, []memory.Exchange) error { return nil }

// Mirrors what the agent added to its notes as a memory: a fact for its notes, a preference for what it knows of the user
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

// Fields each tool can't go without
var required = map[string]struct{ field, said string }{
	Search: {"query", "what to search for"}, Context: {"query", "what the task is"}, Remember: {"content", "what to remember"},
	Forget: {"memory_id", "which memory"}, Upload: {"local_path", "which file"}, Read: {"file_id", "which file"},
	Ingest: {"file_id", "which file"}, Delete: {"file_id", "which file"},
}

// Runs a call of one of the tools of RetainDB, which a window lays out through the views of the plugin
func (s *service) Handle(ctx context.Context, call *tools.Call) string {
	args := call.Args
	if needed, ok := required[call.Name]; ok && text(args[needed.field]) == "" {
		return tools.JSON(map[string]any{"error": "The call did not say " + needed.said + ".", "hint": needed.field + " is required."})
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
			recalled["message"] = Unrelated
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
		return tools.JSON(map[string]any{"error": "RetainDB has no tool " + call.Name + "."})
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

// Uploads a file of this machine the call names: a relative path read from the session's folder, any path the tools' guards refuse to read
// refused
func (s *service) upload(ctx context.Context, call *tools.Call) (any, error) {
	local := fsx.ExpandHome(text(call.Args["local_path"]))
	if !filepath.IsAbs(local) {
		local = filepath.Join(call.Env.Cwd, local)
	}
	local = filepath.Clean(local)
	if refusal := s.guard.Unreadable(call.Env.Config, local); refusal != "" {
		return map[string]any{"error": refusal}, nil
	}
	data, err := os.ReadFile(local)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{"error": "There is no file at " + local + "."}, nil
	}
	if err != nil {
		return nil, err
	}
	base := filepath.Base(local)
	remote := cmp.Or(text(call.Args["remote_path"]), "/"+base)
	kind := "application/octet-stream"
	if found := mime.TypeByExtension(filepath.Ext(base)); found != "" {
		kind, _, _ = strings.Cut(found, ";")
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	_ = form.WriteField("path", remote)
	_ = form.WriteField("scope", strings.ToUpper(cmp.Or(text(call.Args["scope"]), "PROJECT")))
	part, err := form.CreatePart(map[string][]string{
		"Content-Disposition": {fmt.Sprintf(`form-data; name="file"; filename="%s"`, strings.ReplaceAll(base, `"`, `%22`))},
		"Content-Type":        {kind}})
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(data); err != nil {
		return nil, err
	}
	if err := form.Close(); err != nil {
		return nil, err
	}
	answer, err := s.send(ctx, http.MethodPost, "/v1/files", nil, &body, form.FormDataContentType(), 30*time.Second)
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

// A stored file: its text up to the most the model is handed, or what it is when it is not text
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
		out["note"] = fmt.Sprintf("A binary file (%s), so it is not shown as text.", cmp.Or(kind, "of no known type"))
		return out, nil
	}
	data, err := s.send(ctx, http.MethodGet, "/v1/files/"+url.PathEscape(id)+"/content", nil, nil, "", 30*time.Second)
	if err != nil {
		return nil, err
	}
	if content := string(data); utf8.RuneCountInString(content) > readChars {
		out["content"], out["truncated"] = strs.Head(content, readChars), true
	} else {
		out["content"] = content
	}
	return out, nil
}
