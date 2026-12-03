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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The words of /kanban as the chat apps, the screen and the HTTP API run them: each verb on the board named, the board in use else,
// answered in text a person reads
type Verbs struct {
	config     *config.Config
	boards     *board.Boards
	host       *runner.Runner
	dispatcher *dispatch.Dispatcher
	plans      *triage.Triage
}

// Who runs words of /kanban: the profile they act as, and the session they were typed in, empty for none
type From struct {
	Profile, Session string
	// A person a chat app limits to some of its commands, who runs only the verbs that read
	Limited bool
	// Typed in a session or a chat app through /kanban rather than on the Kanban screen or over the HTTP API: they name files only inside
	// the folder the session works in, follow tasks only there, and a long answer is cut to what one message of a chat app takes
	Chat bool
}

// The commands of /kanban a person uses most, each with what it does, and how to learn what one takes
const guide = "**/kanban** — manage the shared task board.\n" +
	"\n" +
	"Common commands:\n" +
	"  `list` (alias `ls`)   List tasks on the current board\n" +
	"  `show <id>`           Task details, comments and events\n" +
	"  `stats`               Per-status and per-assignee counts\n" +
	"  `create <title>…`     Add a task (this session follows it)\n" +
	"  `comment <id> <msg>`  Add a comment\n" +
	"  `attach <id> <path>`  Attach a file of this computer; `attachments <id>` lists them\n" +
	"  `complete <id>…`      Mark tasks done\n" +
	"  `request-review <id>` Hand a task to review; `request-changes <id> <reason>` sends a review back to its implementer\n" +
	"  `block <id> [reason]` Mark blocked; `schedule <id> [--until T] [reason]` parks it; `unblock <id>` sends it back to work\n" +
	"  `assign <id> <profile>`  Give a task to a profile\n" +
	"  `boards`              Show all boards\n" +
	"  `assignees`           Profiles and their tasks\n" +
	"  `context <id>`        What a worker of the task reads first\n" +
	"  `runs <id>`           Attempts of a task\n" +
	"  `log <id>`            Log of a task's worker\n" +
	"  `dispatch`            Look for tasks to start now\n" +
	"\n" +
	"`/kanban help <command>` shows what a command takes. Reading commands are safe while a worker runs."

// What /kanban help answers
func (v *Verbs) Help() string {
	return guide
}

// A verb of /kanban: its name and the names it also answers to, what it takes as /kanban help shows it, and what it does
type verb struct {
	name    string
	aliases []string
	usage   string
	// Names of the options that stand alone, that take one value, and that take one each time they are given, separated by spaces
	flags, values, lists string
	// Words of its own after which the rest of the line is its text as typed, options and all; none for zero
	raw int
	// It only reads the board, so anyone who may run /kanban runs it
	reads bool
	// It works on the store of the board
	open bool
	// Verbs of its own, such as those of boards
	subs []verb
	run  func(c *call) (string, error)
}

// One run of a verb: the context, who runs it, the board it runs on and the store of the board when the verb works on one, the verb, and
// what it was given in the line as typed
type call struct {
	ctx   context.Context
	from  From
	slug  string
	store *board.Store
	verb  verb
	slash.Given
}

// Runs the line, the board given over the one in use and over --board in the line; what it answered, or an error the person reads
func (v *Verbs) Run(ctx context.Context, from From, slug, line string) (string, error) {
	said, err := v.answered(ctx, from, slug, line)
	if !from.Chat {
		return said, err
	}
	if err != nil {
		return "", errors.New(clipped(err.Error()))
	}
	return clipped(cmp.Or(strings.TrimSpace(said), "(no output)")), nil
}

// What the line answers, uncut
func (v *Verbs) answered(ctx context.Context, from From, slug, line string) (string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	// A --board ahead of the verb picks the board, as one among its options does
	picked := ""
	for len(words) > 0 && (words[0].Text == "--board" || strings.HasPrefix(words[0].Text, "--board=")) {
		value, valued := strings.CutPrefix(words[0].Text, "--board=")
		words = words[1:]
		if !valued && len(words) > 0 {
			value, words = words[0].Text, words[1:]
		}
		if picked = strings.TrimSpace(value); picked == "" {
			return "", errors.New("--board needs the slug of a board after it, such as --board default. /kanban boards lists the boards.")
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
	// Of a verb with verbs of its own only the word after it asks what it takes, as the words after one of those verbs ask of that one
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
			return "", slash.Wrong("kanban", found.usage, fmt.Sprintf("The boards are listed, made, used, renamed, given a workdir, bound to "+
				"a project, removed, shown, exported or imported, and %s is none of those.", strs.Typed(word)))
		}
		if found = sub; slash.Asked(rest, found.raw) {
			return found.synopsis(), nil
		}
	}
	if from.Limited && !found.reads {
		return "", fmt.Errorf("Only the command admins may run /kanban %s here. You may run the /kanban commands that read the board: %s.",
			found.name, strs.And(v.readers()))
	}
	// Every verb takes --board, which names a board
	given, err := slash.Parse("kanban", found.name, found.usage, slash.Options{Flags: found.flags, Values: found.values + " board",
		Lists: found.lists, Raw: found.raw}, line, rest)
	if err != nil {
		return "", err
	}
	if given.Has("board") && given.Value("board") == "" {
		return "", given.Wrong("--board needs the slug of a board after it, such as --board default.")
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
	// A refusal of the board the verb has no line of its own for reads as a sentence of its own
	if refusal, ok := errors.AsType[*board.Refusal](err); ok {
		return "", errors.New(strs.Full(refusal.Message))
	}
	return said, err
}

// What /kanban help answers of the word: what the verb it names takes, all of /kanban for help itself, and where to look for watch, tail,
// daemon, claim and heartbeat, words a person may type that are no verbs here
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

// Where to look for what a person asks by watch, tail, daemon, claim or heartbeat, words that are no verbs here: watch and tail would keep
// running until stopped, which an answer can't, no dispatcher is there to start, and a claim and a heartbeat are the work of the icebath
// that runs a task; empty for any other word
func absent(word string) string {
	switch word {
	case "watch":
		return "/kanban watch keeps running until it is stopped, so it can't answer here. /kanban events shows what happened lately, and " +
			"the Kanban screen of the terminal app follows the board live."
	case "tail":
		return "/kanban tail keeps running until it is stopped, so it can't answer here. /kanban events <id> shows what happened to a task " +
			"lately, and its page on the Kanban screen of the terminal app follows it live."
	case "daemon":
		return "There is no dispatcher to start: every icebath starts the ready tasks of the profiles it runs on its own while Start tasks " +
			"is on under Task board in /settings. /kanban dispatch looks for tasks to start now."
	case "claim":
		return "A person claims no task here: a task runs as an attempt of the icebath that claims it for its profile. /kanban dispatch " +
			"starts the ready tasks now, and /kanban promote <id> readies a waiting one."
	case "heartbeat":
		return "A heartbeat is a worker's, which tells the board it is alive with its kanban_heartbeat tool. /kanban runs <id> shows how " +
			"the attempts of a task went."
	}
	return ""
}

// Error of a word that names no verb of /kanban
func unknown(word string) error {
	return fmt.Errorf("/kanban has no command %s. /kanban help lists the commands.", strs.Typed(word))
}

// Verb the word names, by its name or one it also answers to
func (v *Verbs) find(word string) (verb, bool) {
	word = strings.ToLower(word)
	for _, found := range v.catalog() {
		if found.name == word || slices.Contains(found.aliases, word) {
			return found, true
		}
	}
	return verb{}, false
}

// Names of the verbs that only read, which anyone who may run /kanban runs, in the order /kanban help names them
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

// Slug of the board the words run on: the one typed, checked, else the board in use
func (v *Verbs) pick(typed string) (string, error) {
	if typed == "" {
		return v.boards.Current(), nil
	}
	return board.Slug(typed)
}

// Store of the board, a board that is not there told from one that is archived
func (v *Verbs) open(slug string) (*board.Store, error) {
	store, err := v.boards.Open(slug)
	if !errors.Is(err, board.ErrNoBoard) {
		return store, err
	}
	if found, err := v.boards.Board(slug); err == nil && found.Archived {
		return nil, fmt.Errorf("The board %s is archived. `/kanban boards create %s` brings it back.", slug, slug)
	}
	return nil, fmt.Errorf("kanban: board '%s' does not exist. Create it with `/kanban boards create %s`.", slug, slug)
}

// Verb of its own the word names, such as create of boards
func (spec verb) sub(word string) (verb, bool) {
	for _, found := range spec.subs {
		if found.name == spec.name+" "+word || slices.Contains(found.aliases, word) {
			return found, true
		}
	}
	return verb{}, false
}

// What /kanban help answers of the verb: its usage, each verb of its own on a line of its own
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

// Who a change is recorded as made by: the author the words name, else the profile they act as
func (c *call) actor() string {
	return cmp.Or(c.Value("author"), c.Value("created-by"), strings.TrimSpace(c.from.Profile), "user")
}

// Usage error of a verb that takes no words but its options when it was given some, nil otherwise
func (c *call) bare() error {
	if len(c.Words) == 0 {
		return nil
	}
	return c.Wrong(fmt.Sprintf("/kanban %s takes no words but its options, and %s is none of them.", c.verb.name, strs.Typed(c.Words[0])))
}

// Whole number the option was given, and whether it was given
func (c *call) number(name string) (int, bool, error) {
	if !c.Has(name) {
		return 0, false, nil
	}
	n, err := strconv.Atoi(c.Value(name))
	if err != nil {
		return 0, false, c.Wrong(fmt.Sprintf("--%s takes a whole number, not %s.", name, strs.Typed(c.Value(name))))
	}
	return n, true, nil
}

// Ids of the tasks the words give, with those --ids gives, separated by commas: each once, in the order given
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

// File of this computer the words name: ~ for the home folder, and a relative path read in the folder the session they were typed in works
// in. Words typed in a session name only a file inside that folder; the Kanban screen and the HTTP API name any file of this computer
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
			return "", fmt.Errorf("Name the file by a whole path, such as ~/notes/plan.md, and %s is not one.", text)
		}
		path = filepath.Join(folder, path)
	}
	path = filepath.Clean(path)
	switch {
	case !c.from.Chat:
		return path, nil
	case folder == "":
		return "", errors.New("This session works in no folder, so /kanban names no file of this computer from it. Name the file on the " +
			"Kanban screen of the terminal app.")
	case !fsx.Inside(path, folder):
		return "", fmt.Errorf("From a session, /kanban names only files inside the folder the session works in, %s, and %s is outside it. Name "+
			"the file on the Kanban screen of the terminal app.", folder, path)
	}
	return path, nil
}

// Verbs of /kanban, each with what it takes and does, in the order /kanban help names them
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
			"[--workspace W] [--project P|none] [--tenant T] [--priority N] [--key K] [--effort E] [--created-by N] [--json]", flags: "json",
			lists: "worker", open: true, run: v.swarm, values: "verifier synthesizer title workspace project tenant priority key effort " +
				"created-by"},
		{name: "assign", usage: "assign <id> <profile|none>", open: true, run: v.assign},
		{name: "reassign", usage: "reassign <id> <profile> [--reclaim] [--reason T]", flags: "reclaim", values: "reason", open: true,
			run: v.reassign},
		{name: "set-model", usage: "set-model <id> [model|none] [--provider P] [--effort E]", values: "provider effort", open: true,
			run: v.setModel},
		{name: "workspace", usage: "workspace <id> <scratch|worktree|worktree:<path>|dir|dir:<path>> [--branch B]", values: "branch",
			open: true, run: v.rehome},
		{name: "reclaim", usage: "reclaim <id> [--reason T]", values: "reason", open: true, run: v.reclaim},
		{name: "comment", usage: "comment [--author A] [--max-len N] <id> <text>", values: "author max-len", raw: 1, open: true,
			run: v.comment},
		{name: "attach", usage: "attach <id> <path> [--name N] [--type T] [--author A]", values: "name type author", open: true,
			run: v.attach},
		{name: "attachments", usage: "attachments <id> [--json]", flags: "json", reads: true, open: true, run: v.attachments},
		{name: "detach", usage: "detach <attachment id>", open: true, run: v.detach},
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
		{name: "log", usage: "log <id> [--tail N]", values: "tail", reads: true, open: true, run: v.log},
		{name: "context", usage: "context <id>", reads: true, open: true, run: v.context},
		{name: "events", usage: "events [<id>] [--kinds a,b] [--assignee P] [--tenant T] [--after N] [--limit N]",
			values: "kinds assignee tenant after limit", reads: true, open: true, run: v.events},
		{name: "subscribe", usage: "subscribe <id> [--mode notify|notify+wake|wake] [--app A --chat C [--thread T] [--kind K] | --session S]",
			values: "mode app chat thread kind session", open: true, run: v.subscribe},
		{name: "subscriptions", usage: "subscriptions [<id>] [--json]", flags: "json", reads: true, open: true, run: v.subscriptions},
		{name: "unsubscribe", usage: "unsubscribe <id> [--app A --chat C [--thread T] | --session S]", values: "app chat thread session",
			open: true, run: v.unsubscribe},
		{name: "dispatch", usage: "dispatch [--dry-run] [--max N] [--json]", flags: "dry-run json", values: "max", open: true,
			run: v.dispatch},
		{name: "gc", usage: "gc [--events DAYS] [--logs DAYS]", values: "events logs", open: true, run: v.gc},
		{name: "repair", usage: "repair [--json]", flags: "json", run: v.repair},
		{name: "boards", usage: "boards [list] [--json] [--all], boards create <slug> [--name N] [--description D] [--icon I] [--color C] " +
			"[--workdir PATH] [--project P] [--use], boards use <slug>, boards rename <slug> <name>, boards workdir <slug> [path], " +
			"boards project <slug> [project], boards remove <slug> [--delete], boards show, boards export [<slug>] [--to PATH] " +
			"[--no-attachments] [--logs] [--json], boards import <archive> [--as SLUG] [--use] [--json]", subs: v.shelves()},
	}
}

// Verbs of /kanban boards
func (v *Verbs) shelves() []verb {
	return []verb{
		{name: "boards list", aliases: []string{"ls"}, usage: "boards [list] [--json] [--all]", flags: "json all", reads: true,
			run: v.boardsList},
		{name: "boards create", usage: "boards create <slug> [--name N] [--description D] [--icon I] [--color C] [--workdir PATH] " +
			"[--project P] [--use]", flags: "use", values: "name description icon color workdir project", run: v.boardsCreate},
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
