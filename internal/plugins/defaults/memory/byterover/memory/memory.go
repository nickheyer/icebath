// ByteRover as an outside memory service: a knowledge tree the brv program keeps for the profile, queried for each message and curated with
// each finished exchange, the agent's notes and the session's messages before a compaction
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
	// Longest Close waits for the curates still running
	closeWait = 10 * time.Second
	// Shortest message worth a query or a curate, and shortest answer worth handing on
	shortest       = 10
	shortestAnswer = 20
	// The model's context budget, in characters, for a search's answer: a longer answer is cut and ends with Cut
	answerChars = 8000
	// Linux's limit for one program argument (MAX_ARG_STRLEN, 128 KiB). A query or a curated text is one argument to brv
	argumentBytes = 128<<10 - 1
)

// Names of the tools of ByteRover
const (
	Query  = "brv_query"
	Curate = "brv_curate"
	Status = "brv_status"
)

// Answer of a search that found nothing worth handing on, and the mark after an answer cut to the most the model is handed
const (
	NothingFound = "Nothing relevant was found."
	Cut          = "\n\n[cut]"
)

type kinds struct {
	packages *packages.Registry
	terminal *terminal.Registry
	runs     *runner.Registry
	// Whether brv was found for each profile, which every copy of kinds shares
	found *lookups
}

func Register(registry *memory.Registry, programs *packages.Registry, shells *terminal.Registry, runs *runner.Registry) {
	registry.Register(kinds{packages: programs, terminal: shells, runs: runs, found: &lookups{}})
}

// Longest a search for brv is trusted, so a brv a person just installed is seen within moments
const lookupFor = 2 * time.Second

// Searches for brv that what the service lacks was read from, by profile, each trusted a short while: the Memory screen and every turn's
// check of the service ask again and again, and a search builds the profile's whole environment
type lookups struct {
	mu    sync.Mutex
	found map[string]lookup
}

type lookup struct {
	at    time.Time
	there bool
}

// Whether brv is there for the profile: the search made within the last moments, otherwise a new one, kept with the time it was made.
// Searches older than that are dropped as each new one is kept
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

func tool(id, title, about, description, argument, argumentAbout string, effect tools.Effect, icon string) tools.Def {
	properties, required := map[string]any{}, []any{}
	if argument != "" {
		properties[argument] = tools.Property("string", argumentAbout)
		required = append(required, argument)
	}
	return tools.Def{Name: id, Title: title, About: about, Effect: effect, Icon: icon, Subject: argument, Untrusted: effect == tools.ReadOnly,
		Schema: map[string]any{"name": id, "description": description,
			"parameters": map[string]any{"type": "object", "properties": properties, "required": required}}}
}

func (k kinds) Kinds() []memory.Kind {
	return []memory.Kind{{
		Name: name, Title: "ByteRover", About: "A knowledge tree on this machine, synced to the cloud with a key", Site: "https://byterover.dev",
		Program:  byteroverpackages.Brv,
		Settings: []string{byteroverconfig.APIKey, byteroverconfig.AutoExtract},
		Tools: []tools.Def{
			tool(Query, "ByteRover search", "Search the ByteRover knowledge tree", "Search the ByteRover knowledge tree for what "+
				"earlier sessions learned: memories, project knowledge, decisions and patterns. Use it for any question past context "+
				"would help with.", "query", "What to search for.", tools.ReadOnly, tools.IconSearch),
			tool(Curate, "ByteRover save", "Save something to the ByteRover knowledge tree", "Keep something worth remembering across "+
				"sessions in the ByteRover knowledge tree, such as a decision, a fix, a user preference or a project pattern. "+
				"ByteRover files it where it belongs.", "content", "What to remember.", tools.Mutates, tools.IconRecord),
			tool(Status, "ByteRover status", "Check the ByteRover knowledge tree", "Check ByteRover: the version of brv, how big the "+
				"knowledge tree is and whether it is synced to the cloud.", "", "", tools.ReadOnly, tools.IconRead),
		},
		Lacks: func(cfg *config.Config) string {
			if !k.found.there(cfg, func() bool { return k.program(context.Background(), cfg, false) != "" }) {
				return "It needs the brv program, which installs from Programs."
			}
			return ""
		},
		Prompt: func(*config.Config) string {
			return "# ByteRover memory\nOn: a knowledge tree of earlier sessions' lessons. Search it with brv_query, keep what matters " +
				"with brv_curate, and check it with brv_status."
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

// Path of the brv program: on the search path, otherwise in the package store, otherwise installed now when asked and the profile allows
// installs on demand. Empty when there is none
func (k kinds) program(ctx context.Context, cfg *config.Config, install bool) string {
	return k.packages.Host().Program(ctx, cfg, byteroverpackages.Brv, "brv", install)
}

type service struct {
	kinds kinds
	cfg   *config.Config
	// Folder of the profile's tree, which brv runs in
	dir string
	// curating runs curates in sequence, so the tree applies them in order
	curating sync.Mutex
	pending  sync.WaitGroup
}

// What brv printed, or why it failed. It runs through the runner host in a process group of its own with the profile's environment as its
// commands get it, the programs brv runs on first on the path and the key of the cloud handed on, its whole tree ended past the timeout,
// when the context ends or when icebath dies
func (s *service) run(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	path := s.kinds.program(ctx, s.cfg, true)
	if path == "" {
		return "", errors.New("brv is not installed. It installs from Programs.")
	}
	env := s.kinds.packages.Host().EnvFor([]string{byteroverpackages.Brv}, s.kinds.terminal.Host().ChildEnv(s.cfg, nil))
	if key := strings.TrimSpace(s.cfg.GetString(byteroverconfig.APIKey)); key != "" {
		env["_ICEBATH_FORCE_BRV_API_KEY"] = key
	}
	ran, err := s.kinds.runs.Host().Exec(ctx, s.cfg, runner.Process{Argv: append([]string{path}, args...), Name: "brv", Dir: s.dir, Env: env,
		Limit: timeout, Purpose: name})
	out := strings.TrimSpace(ran.Out)
	if err != nil {
		// A brv that ended badly says why itself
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

// argument gives the text in full as an argument of brv. An argument can't be split, so text over Linux's argumentBytes limit is cut at
// the limit, on a character boundary, and ends with "...".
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

// Curates the content in the background, after the curates before it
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

// What ByteRover knows for the turn, searched with the question memory made of the message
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

// Each exchange was curated as it ended
func (s *service) Ended(context.Context, string, []memory.Exchange) error { return nil }

// What the compaction folded away was curated before it, as it was handed to Checkpoint
func (s *service) Compacted(context.Context, string, []memory.Exchange) error { return nil }

// Checkpoint curates every user and agent message that a compaction is about to fold away, in full. It adds nothing to the summary, and
// does not keep a durable checkpoint.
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

// Runs a call of one of the tools of ByteRover, which a window lays out through the views of the plugin
func (s *service) Handle(ctx context.Context, call *tools.Call) string {
	text := func(key string) string {
		value, _ := call.Args[key].(string)
		return strings.TrimSpace(value)
	}
	// Why the call failed: what it was doing, then what brv said of it
	failed := func(what string, err error) string {
		return tools.JSON(map[string]any{"error": tools.BoundError(what + ": " + err.Error())})
	}
	switch call.Name {
	case Query:
		query := text("query")
		if query == "" {
			return tools.JSON(map[string]any{"error": "The call did not say what to search for.", "hint": "query is required."})
		}
		out, err := s.query(ctx, query)
		if err != nil {
			return failed("The search failed", err)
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
			return tools.JSON(map[string]any{"error": "The call did not say what to save.", "hint": "content is required."})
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
			return failed("The status check failed", err)
		}
		return tools.JSON(map[string]any{"status": out})
	}
	return tools.JSON(map[string]any{"error": "ByteRover has no tool " + call.Name + "."})
}

// Waits a while for the curates still running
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
