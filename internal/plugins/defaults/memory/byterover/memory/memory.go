// Package memory integrates ByteRover as an external memory service via the brv CLI.
package memory

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	"github.com/nickheyer/icebath/v2/internal/packages"
	byteroverconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/byterover/config"
	byteroverpackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/byterover/packages"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	name          = "byterover"
	queryTimeout  = 10 * time.Second
	curateTimeout = 120 * time.Second
	statusTimeout = 15 * time.Second
	// Maximum time Close waits for in-flight curate jobs.
	closeWait = 10 * time.Second
	// Minimum character lengths for querying/curating messages and returning answers.
	shortest       = 10
	shortestAnswer = 20
	// Maximum answer length in characters before truncation with Cut.
	answerChars = 8000
	// Linux MAX_ARG_STRLEN limit (128 KiB) for a single brv CLI argument.
	argumentBytes = 128<<10 - 1
)

// ByteRover tool names.
const (
	Query  = "brv_query"
	Curate = "brv_curate"
	Status = "brv_status"
)

// Marker strings for empty search results and truncated answers.
const (
	NothingFound = "Nothing relevant was found."
	Cut          = "\n\n[cut]"
)

type kinds struct {
	packages *packages.Registry
	terminal *terminal.Registry
	runs     *runner.Registry
	// Shared cache of brv binary availability per profile.
	found *lookups
}

func Register(registry *memory.Registry, programs *packages.Registry, shells *terminal.Registry, runs *runner.Registry) {
	registry.Register(kinds{packages: programs, terminal: shells, runs: runs, found: &lookups{}})
}

// Duration to cache brv availability checks per profile.
const lookupFor = 2 * time.Second

// lookups caches brv binary checks per profile to avoid repeated environment lookups.
type lookups struct {
	mu    sync.Mutex
	found map[string]lookup
}

type lookup struct {
	at    time.Time
	there bool
}

// there returns cached brv availability or runs search if the entry is missing or expired.
func (l *lookups) there(cfg *config.Config, search func() bool) bool {
	profile := cfg.Profile()
	l.mu.Lock()
	recent, ok := l.found[profile]
	l.mu.Unlock()
	if ok && time.Since(recent.at) < lookupFor {
		return recent.there
	}
	at := time.Now()
	there := search()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.found == nil {
		l.found = map[string]lookup{}
	}
	for name, kept := range l.found {
		if time.Since(kept.at) >= lookupFor {
			delete(l.found, name)
		}
	}
	l.found[profile] = lookup{at: at, there: there}
	return there
}

func tool(id, title, about, description, argument, argumentAbout string, effect tools.Effect, icon string, view tools.ViewKind) tools.Def {
	properties, required := map[string]any{}, []any{}
	if argument != "" {
		properties[argument] = tools.Property("string", argumentAbout)
		required = append(required, argument)
	}
	return tools.Def{Name: id, Title: title, About: about, Effect: effect, Icon: icon, ViewKind: view, Subject: argument,
		Untrusted: effect == tools.ReadOnly, Schema: map[string]any{"name": id, "description": description,
			"parameters": map[string]any{"type": "object", "properties": properties, "required": required}}}
}

func (k kinds) Kinds() []memory.Kind {
	return []memory.Kind{{
		Name: name, Title: "ByteRover", About: "Local knowledge tree with optional cloud sync", Site: "https://byterover.dev",
		Program:  byteroverpackages.Brv,
		Settings: []string{byteroverconfig.APIKey, byteroverconfig.AutoExtract},
		Tools: []tools.Def{
			tool(Query, "ByteRover search", "Search the ByteRover knowledge tree", "Search the ByteRover knowledge tree for what "+
				"earlier sessions learned: memories, project knowledge, decisions, and patterns. Use it for any question where past context "+
				"helps.", "query", "What to search for.", tools.ReadOnly, tools.IconSearch, tools.ViewSearchResults),
			tool(Curate, "ByteRover save", "Save to the ByteRover knowledge tree", "Save a decision, fix, user preference, or project "+
				"pattern to the ByteRover knowledge tree for future sessions.", "content", "What to remember.", tools.Mutates, tools.IconRecord,
				tools.ViewUnspecified),
			tool(Status, "ByteRover status", "Check the ByteRover knowledge tree", "Check the brv version, knowledge tree size, and "+
				"cloud sync status.", "", "", tools.ReadOnly, tools.IconRead, tools.ViewFileRead),
		},
		Lacks: func(cfg *config.Config) string {
			if !k.found.there(cfg, func() bool { return k.program(context.Background(), cfg, false) != "" }) {
				return "Requires the brv binary. Install it from Programs."
			}
			return ""
		},
		Prompt: func(*config.Config) string {
			return "# ByteRover memory\nEnabled: a knowledge tree from prior sessions. Search with brv_query, save with brv_curate, " +
				"and check status with brv_status."
		},
		Open: func(cfg *config.Config) (memory.Service, error) {
			dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "byterover")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, err
			}
			return &service{kinds: k, cfg: cfg, dir: dir}, nil
		},
	}}
}

// program resolves the brv binary path from PATH or the package store, installing on demand if enabled.
func (k kinds) program(ctx context.Context, cfg *config.Config, install bool) string {
	return k.packages.Host().Program(ctx, cfg, byteroverpackages.Brv, "brv", install)
}

type service struct {
	kinds kinds
	cfg   *config.Config
	// Profile's ByteRover working directory.
	dir string
	// Serializes curate commands so updates apply in order.
	curating sync.Mutex
	pending  sync.WaitGroup
}

// run executes brv via the runner host with the profile environment, package PATH, and optional cloud API key.
func (s *service) run(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	path := s.kinds.program(ctx, s.cfg, true)
	if path == "" {
		return "", errors.New("brv is not installed. Install it from Programs.")
	}
	env := s.kinds.packages.Host().EnvFor([]string{byteroverpackages.Brv}, s.kinds.terminal.Host().ChildEnv(s.cfg, nil))
	if key := strings.TrimSpace(s.cfg.GetString(byteroverconfig.APIKey)); key != "" {
		env["_ICEBATH_FORCE_BRV_API_KEY"] = key
	}
	ran, err := s.kinds.runs.Host().Exec(ctx, s.cfg, runner.Process{Argv: append([]string{path}, args...), Name: "brv", Dir: s.dir, Env: env,
		Limit: timeout, Purpose: name})
	out := strings.TrimSpace(ran.Out)
	if err != nil {
		// Use brv's stderr or stdout message when it exits with a non-zero code.
		if said := cmp.Or(strings.TrimSpace(ran.Err), out); ran.Code > 0 && said != "" {
			return "", errors.New(said)
		}
		return "", err
	}
	return out, nil
}

func (s *service) query(ctx context.Context, query string) (string, error) {
	return s.run(ctx, queryTimeout, "query", "--", argument(strings.TrimSpace(query)))
}

// argument truncates text to fit within Linux's argumentBytes limit on a valid UTF-8 boundary.
func argument(text string) string {
	if len(text) <= argumentBytes {
		return text
	}
	text = text[:argumentBytes-len("...")]
	for !utf8.ValidString(text) {
		text = text[:len(text)-1]
	}
	return text + "..."
}

// curate queues content for serialized background curation.
func (s *service) curate(content string) {
	if !s.cfg.GetBool(byteroverconfig.AutoExtract) {
		return
	}
	s.pending.Go(func() {
		s.curating.Lock()
		defer s.curating.Unlock()
		_, _ = s.run(context.Background(), curateTimeout, "curate", "--", argument(content))
	})
}

// Recall queries ByteRover for context relevant to ask.
func (s *service) Recall(ctx context.Context, _ string, ask memory.Ask) (string, error) {
	if len([]rune(strings.TrimSpace(ask.Message))) < shortest {
		return "", nil
	}
	out, err := s.query(ctx, ask.Query)
	if err != nil || len([]rune(out)) <= shortestAnswer {
		return "", err
	}
	return "## ByteRover context\n" + out, nil
}

func (s *service) Sync(_ context.Context, _ string, turn memory.Exchange) error {
	if len([]rune(strings.TrimSpace(turn.User))) < shortest {
		return nil
	}
	s.curate("User: " + turn.User + "\nAssistant: " + turn.Assistant)
	return nil
}

// Sync already curates each exchange as it finishes.
func (s *service) Ended(context.Context, string, []memory.Exchange) error { return nil }

// Checkpoint already curated compacted exchanges.
func (s *service) Compacted(context.Context, string, []memory.Exchange) error { return nil }

// Checkpoint curates exchanges being compacted and returns no summary addition.
func (s *service) Checkpoint(_ context.Context, _ string, folding []memory.Exchange, _ bool) (string, error) {
	var parts []string
	for _, exchange := range folding {
		if text := strings.TrimSpace(exchange.User); text != "" {
			parts = append(parts, "user: "+text)
		}
		if text := strings.TrimSpace(exchange.Assistant); text != "" {
			parts = append(parts, "assistant: "+text)
		}
	}
	if len(parts) > 0 {
		s.curate("[Pre-compression context]\n" + strings.Join(parts, "\n"))
	}
	return "", nil
}

func (s *service) Wrote(_ context.Context, _ string, write memory.Write) error {
	if (write.Action != memory.OpAdd && write.Action != memory.OpPatch) || write.Content == "" {
		return nil
	}
	label := "Agent notes"
	if write.Target == memory.User {
		label = "User profile"
	}
	s.curate("[" + label + "] " + write.Content)
	return nil
}

// Handle executes a ByteRover tool call.
func (s *service) Handle(ctx context.Context, call *tools.Call) string {
	text := func(key string) string {
		value, _ := call.Args[key].(string)
		return strings.TrimSpace(value)
	}
	// Format tool error responses with operation context.
	failed := func(what string, err error) string {
		return tools.JSON(map[string]any{"error": tools.BoundError(what + ": " + err.Error())})
	}
	switch call.Name {
	case Query:
		query := text("query")
		if query == "" {
			return tools.JSON(map[string]any{"error": "Missing search query.", "hint": "query is required."})
		}
		out, err := s.query(ctx, query)
		if err != nil {
			return failed("Search failed", err)
		}
		switch {
		case len([]rune(out)) < shortestAnswer:
			out = NothingFound
		case len([]rune(out)) > answerChars:
			out = strs.Head(out, answerChars) + Cut
		}
		return tools.JSON(map[string]any{"result": out})
	case Curate:
		content := text("content")
		if content == "" {
			return tools.JSON(map[string]any{"error": "Missing content to save.", "hint": "content is required."})
		}
		s.curating.Lock()
		_, err := s.run(ctx, curateTimeout, "curate", "--", content)
		s.curating.Unlock()
		if err != nil {
			return failed("Saving failed", err)
		}
		return tools.JSON(map[string]any{"result": "Saved to the knowledge tree."})
	case Status:
		out, err := s.run(ctx, statusTimeout, "status")
		if err != nil {
			return failed("Status check failed", err)
		}
		return tools.JSON(map[string]any{"status": out})
	}
	return tools.JSON(map[string]any{"error": "Unknown ByteRover tool: " + call.Name + "."})
}

// Close waits up to closeWait for pending curate jobs to finish.
func (s *service) Close() error {
	done := make(chan struct{})
	go func() {
		s.pending.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(closeWait):
	}
	return nil
}
