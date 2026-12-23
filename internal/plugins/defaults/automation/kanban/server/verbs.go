package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs implements /kanban slash commands and RPC command handlers against board stores.
type Verbs struct {
	config     *config.Config
	boards     *board.Boards
	host       *runner.Runner
	dispatcher *dispatch.Dispatcher
	plans      *triage.Triage
	helpers    Helpers
}

// From identifies the profile, session, and chat/access context of a /kanban command invocation.
type From struct {
	Profile, Session string
	// True when a gateway user is restricted to read-only verbs.
	Limited bool
	// True when invoked from a session or chat app rather than an RPC client or the HTTP API.
	Chat bool
}

// Summary of common /kanban verbs shown by /kanban help.
const guide = "**/kanban**: manage the shared task board.\n" +
	"\n" +
	"  `list` (alias ls)       List tasks on the current board\n" +
	"  `show <id>`             Show task details, comments and events\n" +
	"  `stats`                 Show counts by status and assignee\n" +
	"  `create <title>...`     Add a task and follow it in this session\n" +
	"  `comment <id> <msg>`    Add a comment\n" +
	"  `attach <id> <path>`    Attach a file on the server's computer, and attachments <id> lists them\n" +
	"  `complete <id>...`      Mark tasks complete\n" +
	"  `request-review <id>`   Submit for review, and request-changes <id> <reason> returns it for changes\n" +
	"  `block <id> [reason]`   Block a task, schedule <id> [--until T] [reason] defers it, and unblock <id> resumes it\n" +
	"  `assign <id> <profile>` Assign a task to a profile\n" +
	"  `boards`                List boards\n" +
	"  `assignees`             List profiles and their tasks\n" +
	"  `context <id>`          Show the context given to a task's worker\n" +
	"  `runs <id>`             List task attempts\n" +
	"  `log <id>`              Show the worker log\n" +
	"  `dispatch`              Start eligible tasks\n" +
	"\n" +
	"Use /kanban help <command> for syntax. Read-only commands are safe while workers run."

// verb describes a /kanban verb, its options, permissions, and handler.
type verb struct {
	name    string
	aliases []string
	usage   string
	// Space-separated option names for options without a value, single-value options, and repeatable list options.
	flags, values, lists string
	// Number of leading positional words before the remaining line is captured verbatim; 0 disables raw capture.
	raw int
	// Read-only verbs are allowed for gateway-limited users.
	reads bool
	// Open the target board store before invoking run.
	open bool
	// Nested verbs (such as "boards <verb>").
	subs []verb
	run  func(c *call) (string, error)
}

// call carries parsed arguments and context for one /kanban verb invocation.
type call struct {
	ctx   context.Context
	from  From
	slug  string
	store *board.Store
	verb  verb
	slash.Given
}

// Run executes /kanban words on the given board slug (or the --board option, else the current board) and returns the output.
func (v *Verbs) Run(ctx context.Context, from From, slug, line string) (string, error) {
	said, err := v.answered(ctx, from, slug, line)
	if !from.Chat || err != nil {
		return said, err
	}
	return cmp.Or(strings.TrimSpace(said), "(no output)"), nil
}

// answered parses and executes /kanban words without chat empty-output fallback.
func (v *Verbs) answered(ctx context.Context, from From, slug, line string) (string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	// Accept leading --board options before the verb name.
	picked := ""
	for len(words) > 0 && (words[0].Text == "--board" || strings.HasPrefix(words[0].Text, "--board=")) {
		value, valued := strings.CutPrefix(words[0].Text, "--board=")
		words = words[1:]
		if !valued && len(words) > 0 {
			value, words = words[0].Text, words[1:]
		}
		if picked = strings.TrimSpace(value); picked == "" {
			return "", errors.New("--board requires a board slug, such as --board default. Run /kanban boards to list boards.")
		}
	}
	if len(words) == 0 || slash.Helping(words[0].Text) {
		if len(words) < 2 {
			return guide, nil
		}
		return v.synopsis(words[1].Text)
	}
	name := strings.ToLower(words[0].Text)
	if why := absent(name); why != "" {
		return "", errors.New(why)
	}
	found, ok := v.find(name)
	if !ok {
		return "", unknown(words[0].Text)
	}
	rest := words[1:]
	// For parent verbs with nested verbs, check help options on the immediate next token only.
	if len(found.subs) > 0 && slash.Asked(rest[:min(len(rest), 1)], 0) || len(found.subs) == 0 && slash.Asked(rest, found.raw) {
		return found.synopsis(), nil
	}
	if len(found.subs) > 0 {
		word := "list"
		if len(rest) > 0 && !strings.HasPrefix(rest[0].Text, "-") {
			word, rest = strings.ToLower(rest[0].Text), rest[1:]
		}
		sub, ok := found.sub(word)
		if !ok {
			return "", slash.Wrong("kanban", found.usage, fmt.Sprintf("/kanban boards has no verb %s. Use list, create, use, rename, workdir, "+
				"project, remove, show, export, or import.", strs.Typed(word)))
		}
		if found = sub; slash.Asked(rest, found.raw) {
			return found.synopsis(), nil
		}
	}
	if from.Limited && !found.reads {
		return "", fmt.Errorf("Only command admins may run /kanban %s here. Read-only /kanban commands available: %s.",
			found.name, strs.And(v.readers()))
	}
	// All verbs accept --board.
	given, err := slash.Parse("kanban", found.name, found.usage, slash.Options{Flags: found.flags, Values: found.values + " board",
		Lists: found.lists, Raw: found.raw}, line, rest)
	if err != nil {
		return "", err
	}
	if given.Has("board") && given.Value("board") == "" {
		return "", given.Wrong("--board requires a board slug, such as --board default.")
	}
	c := &call{ctx: ctx, from: from, verb: found, Given: given}
	if c.slug, err = v.pick(cmp.Or(strings.TrimSpace(slug), given.Value("board"), picked)); err != nil {
		return "", err
	}
	if found.open {
		if c.store, err = v.open(c.slug); err != nil {
			return "", err
		}
	}
	said, err := found.run(c)
	// Format unhandled board refusals as standalone sentences.
	if refusal, ok := errors.AsType[*board.Refusal](err); ok {
		return "", errors.New(strs.Full(refusal.Message))
	}
	return said, c.usage(err)
}

// synopsis returns help text for a verb, a help keyword, or a streaming or daemon verb name.
func (v *Verbs) synopsis(word string) (string, error) {
	word = strings.ToLower(word)
	if slash.Helping(word) {
		return guide, nil
	}
	if why := absent(word); why != "" {
		return why, nil
	}
	found, ok := v.find(word)
	if !ok {
		return "", unknown(word)
	}
	return found.synopsis(), nil
}

// absent returns guidance for verbs that cannot answer with one reply (watch, tail) or have no separate process (daemon).
func absent(word string) string {
	switch word {
	case "watch":
		return "/kanban watch runs continuously, so it cannot return a single reply here. Use /kanban events for recent activity, or a " +
			"client that follows KanbanService.WatchEvents for live updates."
	case "tail":
		return "/kanban tail runs continuously, so it cannot return a single reply here. Use /kanban events <id> for recent task activity, " +
			"or a client that follows KanbanService.WatchEvents for the task for live updates."
	case "daemon":
		return "There is no separate dispatcher daemon to start. Every icebath server dispatches ready tasks automatically while Start " +
			"tasks is enabled under Task board in /settings. Run /kanban dispatch to check now."
	}
	return ""
}

// unknown formats the error for an unrecognized /kanban verb.
func unknown(word string) error {
	return fmt.Errorf("/kanban has no command %s. Run /kanban help to list commands.", strs.Typed(word))
}

// find looks up a top-level /kanban verb by name or alias.
func (v *Verbs) find(word string) (verb, bool) {
	word = strings.ToLower(word)
	for _, found := range v.catalog() {
		if found.name == word || slices.Contains(found.aliases, word) {
			return found, true
		}
	}
	return verb{}, false
}

// readers lists all read-only command names available to restricted gateway callers.
func (v *Verbs) readers() []string {
	names := []string{"help"}
	for _, found := range v.catalog() {
		if found.reads {
			names = append(names, found.name)
		}
		for _, sub := range found.subs {
			if sub.reads {
				names = append(names, sub.name)
			}
		}
	}
	return names
}

// pick validates typed as a board slug, or returns the current active board slug if empty.
func (v *Verbs) pick(typed string) (string, error) {
	if typed == "" {
		return v.boards.Current(), nil
	}
	return board.Slug(typed)
}

// open opens a board store, returning distinct errors for archived vs missing boards.
func (v *Verbs) open(slug string) (*board.Store, error) {
	store, err := v.boards.Open(slug)
	if !errors.Is(err, board.ErrNoBoard) {
		return store, err
	}
	if found, err := v.boards.Board(slug); err == nil && found.Archived {
		return nil, &lost{text: fmt.Sprintf("Board %s is archived. Restore it with `/kanban boards create %s`.", slug, slug)}
	}
	return nil, &lost{text: fmt.Sprintf("Board %s does not exist. Create it with `/kanban boards create %s`.", slug, slug)}
}

// sub finds a nested verb under spec by name or alias.
func (spec verb) sub(word string) (verb, bool) {
	for _, found := range spec.subs {
		if found.name == spec.name+" "+word || slices.Contains(found.aliases, word) {
			return found, true
		}
	}
	return verb{}, false
}

// synopsis formats usage lines for /kanban help.
func (spec verb) synopsis() string {
	if len(spec.subs) == 0 {
		return "/kanban " + spec.usage
	}
	lines := make([]string, len(spec.subs))
	for i, sub := range spec.subs {
		lines[i] = "/kanban " + sub.usage
	}
	return strings.Join(lines, "\n")
}

// actor resolves the audit actor name from the --author or --created-by option, the profile, or "user".
func (c *call) actor() string {
	return cmp.Or(c.Value("author"), c.Value("created-by"), strings.TrimSpace(c.from.Profile), "user")
}

// bare returns a usage error if a verb that takes only options received positional arguments.
func (c *call) bare() error {
	if len(c.Words) == 0 {
		return nil
	}
	return c.Wrong(fmt.Sprintf("/kanban %s takes only options, not %s.", c.verb.name, strs.Typed(c.Words[0])))
}

// number parses an integer option value and reports whether it was provided.
func (c *call) number(name string) (int, bool, error) {
	if !c.Has(name) {
		return 0, false, nil
	}
	n, err := strconv.Atoi(c.Value(name))
	if err != nil {
		return 0, false, c.Wrong(fmt.Sprintf("--%s requires an integer, not %s.", name, strs.Typed(c.Value(name))))
	}
	return n, true, nil
}

// targets collects deduplicated task IDs from positional words and --ids options in order.
func (c *call) targets(words []string) []string {
	var out []string
	for _, word := range append(slices.Clone(words), c.All("ids")...) {
		for id := range strings.SplitSeq(word, ",") {
			if id = strings.TrimSpace(id); id != "" && !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	return out
}

// path resolves a local path argument, confining chat/session callers to their session working directory.
func (v *Verbs) path(c *call, typed string) (string, error) {
	text := strings.TrimSpace(typed)
	path := fsx.ExpandHome(text)
	folder := ""
	if c.from.Session != "" && (c.from.Chat || !filepath.IsAbs(path)) {
		session, err := v.session(c.ctx, c.from)
		if err != nil {
			return "", err
		}
		folder = strings.TrimSpace(session.GetDirectory())
	}
	if !filepath.IsAbs(path) {
		if folder == "" {
			return "", fmt.Errorf("Path must be absolute (such as ~/notes/plan.md), not %s.", text)
		}
		path = filepath.Join(folder, path)
	}
	path = filepath.Clean(path)
	switch {
	case !c.from.Chat:
		return path, nil
	case folder == "":
		return "", errors.New("This session has no working directory, so /kanban cannot access local files from it. Attach the file from " +
			"a client with KanbanService.Attach.")
	case !fsx.Inside(path, folder):
		return "", fmt.Errorf("From a session, /kanban can only access files inside the session working directory (%s), and %s is outside it. "+
			"Attach the file from a client with KanbanService.Attach.", folder, path)
	}
	return path, nil
}

// catalog defines all /kanban verbs and their options.
func (v *Verbs) catalog() []verb {
	return []verb{
		{name: "list", aliases: []string{"ls"}, usage: "list [--mine] [--assignee P] [--status S] [--tenant T] [--project P|none] " +
			"[--session ID] [--archived] [--json] [--sort K]", flags: "mine archived json",
			values: "assignee status tenant project session sort", reads: true, open: true, run: v.list},
		{name: "show", usage: "show <id> [--json] [--outcome O]", flags: "json", values: "outcome", reads: true, open: true, run: v.show},
		{name: "init", usage: "init", open: true, run: v.prepare},
		{name: "create", usage: "create <title> [--body T | --body-file PATH] [--assignee P] [--parent ID]... " +
			"[--workspace scratch|worktree|worktree:<path>|dir|dir:<path>] [--branch B] [--project P|none] [--tenant T] [--priority N] " +
			"[--triage] [--key K] [--max-runtime 30m] [--max-retries N] [--skill S]... [--model M] [--provider P] [--effort E] " +
			"[--contract C] [--goal] [--goal-turns N] [--blocked] [--created-by N] [--json]", flags: "triage goal blocked json",
			lists: "parent skill", open: true, run: v.create, values: "body body-file assignee workspace branch project tenant priority key " +
				"max-runtime max-retries model provider effort contract goal-turns created-by"},
		{name: "swarm", usage: "swarm <goal> --worker profile:title[:skill,skill]... --verifier P --synthesizer P [--title T] " +
			"[--workspace W] [--branch B] [--project P|none] [--tenant T] [--priority N] [--key K] [--effort E] [--created-by N] [--json]",
			flags: "json", lists: "worker", open: true, run: v.swarm, values: "verifier synthesizer title workspace branch project tenant " +
				"priority key effort created-by"},
		{name: "blackboard", usage: "blackboard <root> [--json]", flags: "json", reads: true, open: true, run: v.blackboard},
		{name: "post", usage: "post [--author A] <root> <key> <value>", values: "author", raw: 2, open: true, run: v.post},
		{name: "assign", usage: "assign <id> <profile|none>", open: true, run: v.assign},
		{name: "reassign", usage: "reassign <id> <profile> [--reclaim] [--reason T]", flags: "reclaim", values: "reason", open: true,
			run: v.reassign},
		{name: "set-model", usage: "set-model <id> [model|none] [--provider P] [--effort E]", values: "provider effort", open: true,
			run: v.setModel},
		{name: "workspace", usage: "workspace <id> <scratch|worktree|worktree:<path>|dir|dir:<path>> [--branch B]", values: "branch",
			open: true, run: v.rehome},
		{name: "reclaim", usage: "reclaim <id> [--reason T]", values: "reason", open: true, run: v.reclaim},
		{name: "claim", usage: "claim <id> [--ttl 15m] [--author A]", values: "ttl author", open: true, run: v.claim},
		{name: "heartbeat", usage: "heartbeat <id> [--note N]", values: "note", open: true, run: v.heartbeat},
		{name: "comment", usage: "comment [--author A] [--max-len N] <id> <text>", values: "author max-len", raw: 1, open: true,
			run: v.comment},
		{name: "attach", usage: "attach <id> <path> [--name N] [--type T] [--author A]", values: "name type author", open: true,
			run: v.attach},
		{name: "attachments", usage: "attachments <id> [--json]", flags: "json", reads: true, open: true, run: v.attachments},
		{name: "detach", aliases: []string{"attach-rm"}, usage: "detach <attachment id>", open: true, run: v.detach},
		{name: "complete", usage: "complete <id>... [--summary T] [--result T] [--metadata JSON] [--force]", flags: "force",
			values: "summary result metadata", open: true, run: v.complete},
		{name: "edit", usage: "edit <id> [--title T] [--body B] [--priority N] [--result R [--summary S] [--metadata JSON]]",
			values: "title body priority result summary metadata", open: true, run: v.edit},
		{name: "block", usage: "block <id> [--ids ID,ID...] [--kind K] [reason]", values: "kind", lists: "ids", open: true, run: v.block},
		{name: "schedule", usage: "schedule <id> [--ids ID,ID...] [--until WHEN] [reason]", values: "until", lists: "ids", open: true,
			run: v.schedule},
		{name: "unblock", usage: "unblock <id>... [--reason T]", values: "reason", open: true, run: v.unblock},
		{name: "promote", usage: "promote <id> [--ids ID,ID...] [--dry-run] [--json] [reason]", flags: "dry-run json", lists: "ids",
			open: true, run: v.promote},
		{name: "request-review", usage: "request-review <id> [--summary T] [--reviewer P] [--metadata JSON] [--force]", flags: "force",
			values: "summary reviewer metadata", open: true, run: v.requestReview},
		{name: "request-changes", usage: "request-changes <id> <reason>", raw: 1, open: true, run: v.requestChanges},
		{name: "reopen-review", usage: "reopen-review <id>... [--reason T]", values: "reason", open: true, run: v.reopenReview},
		{name: "reopen", usage: "reopen <id>... [--reason T]", values: "reason", open: true, run: v.reopen},
		{name: "archive", usage: "archive <id>...", open: true, run: v.archive},
		{name: "delete", usage: "delete <id>...", open: true, run: v.drop},
		{name: "link", usage: "link <parent> <child>", open: true, run: v.link},
		{name: "unlink", usage: "unlink <parent> <child>", open: true, run: v.unlink},
		{name: "specify", usage: "specify <id>|--all [--tenant T] [--author A] [--json]", flags: "all json", values: "tenant author",
			open: true, run: v.specify},
		{name: "decompose", usage: "decompose <id>|--all [--tenant T] [--author A] [--json]", flags: "all json", values: "tenant author",
			open: true, run: v.decompose},
		{name: "stats", usage: "stats [--json]", flags: "json", reads: true, open: true, run: v.stats},
		{name: "assignees", usage: "assignees [--json]", flags: "json", reads: true, open: true, run: v.assignees},
		{name: "diagnostics", aliases: []string{"diag"}, usage: "diagnostics [--severity S] [--task ID] [--json]", flags: "json",
			values: "severity task", reads: true, open: true, run: v.diagnostics},
		{name: "runs", usage: "runs <id> [--json] [--outcome O]", flags: "json", values: "outcome", reads: true, open: true, run: v.runs},
		{name: "run", usage: "run <run id> [--json]", flags: "json", reads: true, open: true, run: v.run},
		{name: "workers", usage: "workers [--json]", flags: "json", reads: true, open: true, run: v.workers},
		{name: "inspect", usage: "inspect <run id> [--json]", flags: "json", reads: true, open: true, run: v.inspect},
		{name: "terminate", usage: "terminate <run id> [--reason T] [--json]", flags: "json", values: "reason", open: true, run: v.terminate},
		{name: "estimate", usage: "estimate <id> | --title T [--body B] [--json]", flags: "json", values: "title body", reads: true, open: true,
			run: v.estimate},
		{name: "bulk", usage: "bulk <id>... [--ids ID,ID...] [--status S] [--archive] [--assignee P|none] [--reclaim] [--priority N] " +
			"[--result R] [--summary S] [--metadata JSON] [--model M|none] [--provider P] [--effort E|none] [--json]", flags: "json archive reclaim",
			values: "status assignee priority result summary metadata model provider effort", lists: "ids", open: true, run: v.bulk},
		{name: "workflow", usage: "workflow [--json]", flags: "json", reads: true, run: v.workflow},
		{name: "orchestration", usage: "orchestration [--planner P] [--default-assignee P] [--auto-decompose true|false] " +
			"[--auto-promote true|false] [--json]", flags: "json", values: "planner default-assignee auto-decompose auto-promote",
			run: v.orchestration},
		{name: "home-channels", usage: "home-channels [<id>] [--json]", flags: "json", reads: true, open: true, run: v.homeChannels},
		{name: "home-subscribe", usage: "home-subscribe <id> <app> [--json]", flags: "json", open: true, run: v.homeSubscribe},
		{name: "home-unsubscribe", usage: "home-unsubscribe <id> <app> [--json]", flags: "json", open: true, run: v.homeSubscribe},
		{name: "log", usage: "log <id> [--tail N]", values: "tail", reads: true, open: true, run: v.log},
		{name: "context", usage: "context <id>", reads: true, open: true, run: v.context},
		{name: "events", usage: "events [<id>] [--kinds a,b] [--assignee P] [--tenant T] [--after N] [--limit N]",
			values: "kinds assignee tenant after limit", reads: true, open: true, run: v.events},
		{name: "subscribe", usage: "subscribe <id> [--mode notify|notify+wake|wake] [--app A --chat C [--thread T] [--kind K] [--user U] " +
			"[--scope S] | --session S] [--owner P]", values: "mode app chat thread kind user scope session owner", open: true,
			run: v.subscribe},
		{name: "subscriptions", usage: "subscriptions [<id>] [--json]", flags: "json", reads: true, open: true, run: v.subscriptions},
		{name: "unsubscribe", usage: "unsubscribe <id> [--app A --chat C [--thread T] | --session S]", values: "app chat thread session",
			open: true, run: v.unsubscribe},
		{name: "dispatch", usage: "dispatch [--dry-run] [--max N] [--failure-limit N] [--json]", flags: "dry-run json",
			values: "max failure-limit", open: true, run: v.dispatch},
		{name: "gc", usage: "gc [--events DAYS] [--logs DAYS]", values: "events logs", open: true, run: v.gc},
		{name: "repair", usage: "repair [--json]", flags: "json", run: v.repair},
		{name: "boards", usage: "boards [list] [--json] [--all], boards create <slug> [--name N] [--description D] " +
			"[--workdir PATH] [--project P] [--use], boards use <slug>, boards rename <slug> <name>, boards workdir <slug> [path], " +
			"boards project <slug> [project], boards remove <slug> [--delete], boards show, boards export [<slug>] [--to PATH] " +
			"[--no-attachments] [--logs] [--json], boards import <archive> [--as SLUG] [--use] [--json]", subs: v.shelves()},
	}
}

// Verbs nested under /kanban boards.
func (v *Verbs) shelves() []verb {
	return []verb{
		{name: "boards list", aliases: []string{"ls"}, usage: "boards [list] [--json] [--all]", flags: "json all", reads: true,
			run: v.boardsList},
		{name: "boards create", usage: "boards create <slug> [--name N] [--description D] [--workdir PATH] [--project P] [--use]",
			flags: "use", values: "name description workdir project", run: v.boardsCreate},
		{name: "boards use", aliases: []string{"switch"}, usage: "boards use <slug>", run: v.boardsUse},
		{name: "boards rename", usage: "boards rename <slug> <name>", run: v.boardsRename},
		{name: "boards workdir", usage: "boards workdir <slug> [path]", run: v.boardsWorkdir},
		{name: "boards project", usage: "boards project <slug> [project]", run: v.boardsProject},
		{name: "boards remove", aliases: []string{"rm"}, usage: "boards remove <slug> [--delete]", flags: "delete", run: v.boardsRemove},
		{name: "boards show", aliases: []string{"current"}, usage: "boards show", reads: true, run: v.boardsShow},
		{name: "boards export", usage: "boards export [<slug>] [--to PATH] [--no-attachments] [--logs] [--json]",
			flags: "no-attachments logs json", values: "to", run: v.boardsExport},
		{name: "boards import", usage: "boards import <archive> [--as SLUG] [--use] [--json]", flags: "use json", values: "as",
			run: v.boardsImport},
	}
}
