package approvals

import (
	"cmp"
	"context"
	"encoding/json"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/approvals/detect"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Commands a person approved at the prompt are mined from the sessions into command globs the allowlist could hold. Runs that smart
// approval, an allowlist entry, a remembered answer or a mode that asks nothing let through are nobody's decision to repeat, and only the
// kinds of risky action in proposable are ever proposed

// The only kinds of risky action ever proposed, each with the exact shape its glob must have: the program and its subcommand, then
// anything. Not a glob of any other shape, not the kind itself as an entry, which the check matches against the first finding of a command
// alone and so lets through whatever is chained after it, and no other kind: one edit of the allowlist by hand costs less than a mistake
// remembered. An absolute path may anchor the glob only in the system folders root owns, spelled exactly, since a glob anchored where the
// agent can write approves whatever file is later written there
var proposable = map[string]*regexp.Regexp{
	"docker restart/stop/kill (container lifecycle)": regexp.MustCompile(`^` + systemBins + `docker (?:restart|stop|kill) \*$`),
}

// systemBins is the optional system folder that may anchor a proposed glob
const systemBins = `(?:/usr/bin/|/bin/|/usr/sbin/|/sbin/|/snap/bin/)?`

// Descriptions of risky kinds never proposed, even when someone adds them to proposable
var unsafeClass = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`delete`, `\brm\b`, `destro`, `wipe`, `format`, `\bdisk\b`, `block device`, `\bdd\b`, `fork bomb`, `kill (?:all )?process`, `kill all`,
	`self-termination`, `shutdown`, `reboot`, `\bsudo\b`, `privilege`, `credential`, `\bssh\b`, `shell.rc`, `system config`, `system file`,
	`\bsql\b`, `\bchown\b`, `\bchmod\b`, `writable`, `overwrite`, `in-place edit`, `registry`, `pipe`, `obfuscation`, `remote content`,
	`remote script`, `heredoc`, `encoded`, `command substitution`, `process substitution`, `hardline`, `too complex to scan`,
}, "|"))

// Programs a proposed glob never starts with
var unsafeRoots = strs.Set("rm", "rmdir", "unlink", "shred", "dd", "fdisk", "parted", "wipefs", "sudo", "doas", "su", "chmod", "chown", "chgrp", "kill",
	"killall", "pkill", "halt", "shutdown", "reboot", "poweroff", "init", "del", "format", "truncate", "mkswap")

// approvalKey is the key of the result of a tool that runs commands that holds the note the gate gave the run. The store is asked for the
// results that hold it, and a result counts only when its own JSON object holds a note under it that userApproved matches
const approvalKey = "approval"

// The note the gate gives a command a person approved at the prompt, there or through a chat app, which the tool records with ", then
// interrupted" when the run was cut short. The note is matched whole: the output of the command, which the agent controls, never counts
var userApproved = regexp.MustCompile(`(?s)^Command required approval \(.*\) and was approved (?:by the user|through .+)(?:, then interrupted)?\.$`)

// Most commands a proposal shows of those approved like it, and the most characters each keeps, the last three of them dots when it was cut
const (
	exampleLimit = 3
	exampleChars = 100
)

// Entry the allowlist could hold, from the commands approved like it
type Proposal struct {
	Pattern string
	// Always glob: the only entry proposed is a command glob of a shape its kind allows
	Kind  string
	Count int
	// Kinds of risky action the commands were flagged as, sorted
	Classes []string
	// Up to three of the commands, the first ones read, with their secrets masked and each cut to a hundred characters
	Examples []string
}

// approvedCommand is a flagged command a person approved that ran, in the form a proposal uses.
type approvedCommand struct {
	// Kind of risky action it was flagged as
	description string
	// Command glob the allowlist could hold for it
	pattern string
	// example is the command the user is shown, with secrets masked and cut to exampleChars.
	example string
}

// What a reader made of one command: whether it proposes anything, flagged, not hardline, read to its end and of a kind that may be allowed
// with a glob of its shape, and what it proposes. The command is kept as the reader folds it, its secrets not masked: the values held for
// the profile, which the masking scrubs, change while a verdict is kept, so it is masked each time it is shown
type verdict struct {
	proposes bool
	// Kind of risky action it was flagged as
	description string
	// Command glob the allowlist could hold for it
	pattern string
	// The command with its homes folded to their ~ forms and its whitespace collapsed
	folded string
}

// Verdicts that the readers of key gave the commands Suggest read, so a command read again is not judged again. Never more than minedBudget
// are kept, and past it only the verdicts of the call that judged last are kept
type mines struct {
	mu       sync.Mutex
	key      string
	verdicts map[string]verdict
}

// Most verdicts kept
const minedBudget = 1 << 15

// The verdict of the readers read makes on each of the commands: those they gave before as they gave them, and the others judged now, a few
// at once, and kept. Each judge reads with a reader of its own, as a reader remembers what it scanned and is read by one guard pass at a
// time
func (m *mines) judged(ctx context.Context, read func() *detect.Reader, commands []string) (map[string]verdict, error) {
	first := read()
	key := first.Key()
	out := make(map[string]verdict, len(commands))
	var fresh []string
	pending := map[string]bool{}
	m.mu.Lock()
	known := m.key == key
	for _, command := range commands {
		if _, done := out[command]; done || pending[command] {
			continue
		}
		if v, ok := m.verdicts[command]; known && ok {
			out[command] = v
			continue
		}
		pending[command] = true
		fresh = append(fresh, command)
	}
	m.mu.Unlock()
	if len(fresh) == 0 {
		return out, nil
	}
	given := make([]verdict, len(fresh))
	var next atomic.Int64
	var work sync.WaitGroup
	for w := range judges(len(fresh)) {
		r := first
		if w > 0 {
			r = read()
		}
		work.Go(func() {
			for ctx.Err() == nil {
				i := next.Add(1) - 1
				if i >= int64(len(given)) {
					return
				}
				given[i] = judge(r, fresh[i])
			}
		})
	}
	work.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	judgedNow := make(map[string]verdict, len(fresh))
	for i, command := range fresh {
		out[command], judgedNow[command] = given[i], given[i]
	}
	m.keep(key, judgedNow)
	return out, nil
}

// Adds the verdicts the reader of key gave to those kept. Verdicts of another reader are thrown away first, and so are all of them when
// keeping these would pass minedBudget, which then keeps as many of these as it allows
func (m *mines) keep(key string, given map[string]verdict) {
	m.mu.Lock()
	defer m.mu.Unlock()
	added := 0
	for command := range given {
		if _, ok := m.verdicts[command]; !ok {
			added++
		}
	}
	if m.verdicts == nil || m.key != key || len(m.verdicts)+added > minedBudget {
		m.key, m.verdicts = key, make(map[string]verdict, min(len(given), minedBudget))
	}
	for command, v := range given {
		// A verdict given again replaces the one kept and adds nothing, so it fits a full budget too
		if _, held := m.verdicts[command]; !held && len(m.verdicts) >= minedBudget {
			continue
		}
		m.verdicts[command] = v
	}
}

// Commands judged at once by a call that judges n: a few, leaving cores to the rest of icebath
func judges(n int) int {
	return max(1, min(n, 4, runtime.GOMAXPROCS(0)/2))
}

// A tool call as the store keeps it, in the shape providers send
type storedCall struct {
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// One command a tool that runs commands ran, by its session and the id of its call
type ranCommand struct {
	session, call, command string
}

// Flagged commands a person approved at the prompt that ran in the profile's sessions in the last days, every one when days is 0 or less,
// as they are proposed: hardline ones, those of kinds never proposed and those without a glob of their kind's shape left out. The window
// is read from the whole store in a few reads: the calls of each tool that runs commands, the results of those tools that hold a note
// under approvalKey, and, for a window, every call of those tools ever stored. Only the rows of the profile's sessions count. A call counts
// when a result of its own session with its call id holds the note a person's approval leaves (userApproved). One call stored more than
// once, as a compaction, a branch and a continuation store it again with the same id and command, counts once, and a call id that two
// different commands used anywhere in the profile's history never counts, since a result under it could answer either. Each command is
// judged once by the reader, and a command judged before keeps its verdict
func (a *Approvals) history(ctx context.Context, cfg *config.Config, store sessions.Store, defs []tools.Def, days int) ([]approvedCommand, error) {
	runners := commanding(cfg, defs)
	if len(runners) == 0 {
		return nil, nil
	}
	list, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Profile: cfg.Profile(), IncludeArchived: true, IncludeHidden: true,
		IncludeChildren: true, IncludeOwned: true, IncludePinned: true})
	if err != nil {
		return nil, err
	}
	ours := make(map[string]bool, len(list))
	for _, session := range list {
		ours[session.GetId()] = true
	}
	if len(ours) == 0 {
		return nil, nil
	}
	var since time.Time
	if days > 0 {
		since = time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	}
	ran, err := ranSince(ctx, store, runners, ours, since)
	if err != nil || len(ran) == 0 {
		return nil, err
	}
	names := make(map[string]bool, len(runners))
	for _, def := range runners {
		names[def.Name] = true
	}
	type stop struct{ session, call string }
	approved := map[stop]bool{}
	err = store.ResultsHolding(ctx, since, []string{approvalKey}, func(session, call, tool, text string) error {
		if ours[session] && names[tool] && approvedRun(text) {
			approved[stop{session, bareID(call)}] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The ids are counted over the whole history: an approval wait can carry a result past the start of the window, but not its call
	every := ran
	if !since.IsZero() {
		if every, err = ranSince(ctx, store, runners, ours, time.Time{}); err != nil {
			return nil, err
		}
	}
	type run struct{ call, command string }
	uses := map[string]int{}
	counted := map[run]bool{}
	for _, r := range every {
		if !counted[run{r.call, r.command}] {
			counted[run{r.call, r.command}] = true
			uses[r.call]++
		}
	}
	seen := map[run]bool{}
	var commands []string
	for _, r := range ran {
		if !approved[stop{r.session, r.call}] || seen[run{r.call, r.command}] || uses[r.call] > 1 {
			continue
		}
		seen[run{r.call, r.command}] = true
		commands = append(commands, r.command)
	}
	verdicts, err := a.mines.judged(ctx, func() *detect.Reader { return a.reader(cfg) }, commands)
	if err != nil {
		return nil, err
	}
	profile := cfg.Profile()
	var out []approvedCommand
	for _, command := range commands {
		if c, ok := proposed(profile, verdicts[command]); ok {
			out = append(out, c)
		}
	}
	return out, nil
}

// The commands the runners ran in the sessions of ours since the time, from the start when it is zero, in the order the store gave their
// calls, each with its session and the id its result pairs by
func ranSince(ctx context.Context, store sessions.Store, runners []tools.Def, ours map[string]bool, since time.Time) ([]ranCommand, error) {
	var ran []ranCommand
	for _, def := range runners {
		err := store.CallsNaming(ctx, since, def.Name, func(session, calls string) error {
			if !ours[session] {
				return nil
			}
			var stored []storedCall
			if json.Unmarshal([]byte(calls), &stored) != nil {
				return nil
			}
			for _, call := range stored {
				if call.Function.Name != def.Name {
					continue
				}
				if command := commandOf(def, call.Function.Arguments); strings.TrimSpace(command) != "" {
					ran = append(ran, ranCommand{session: session, call: bareID(call.ID), command: command})
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return ran, nil
}

// The tools of the profile that run the commands the model writes, each once and by name, whose calls Suggest reads
func commanding(cfg *config.Config, defs []tools.Def) []tools.Def {
	var out []tools.Def
	for _, def := range defs {
		if def.Runs != tools.RunsCommands || def.Name == "" || def.Profile != "" && def.Profile != cfg.Profile() ||
			slices.ContainsFunc(out, func(held tools.Def) bool { return held.Name == def.Name }) {
			continue
		}
		out = append(out, def)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// The command a call of the tool ran: the text of the argument the tool names as what it works on, or for a tool that names none the first
// argument of the call that is text, as the app shows a call. Empty for arguments that are no JSON object or that hold no such text
func commandOf(def tools.Def, arguments string) string {
	decoder := json.NewDecoder(strings.NewReader(cmp.Or(arguments, "{}")))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return ""
	}
	first := ""
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			break
		}
		var value any
		if decoder.Decode(&value) != nil {
			break
		}
		text, ok := value.(string)
		switch {
		case !ok || strings.TrimSpace(text) == "":
		case def.Subject != "":
			if key == def.Subject {
				return text
			}
		case first == "":
			first = text
		}
	}
	return first
}

// The id a call and its result pair by: trimmed and cut at the first |, since a bridge writes the pairing id and the response item id of
// one call as call|item. The whole trimmed id when nothing comes before the |
func bareID(id string) string {
	id = strings.TrimSpace(id)
	if head, _, _ := strings.Cut(id, "|"); strings.TrimSpace(head) != "" {
		return strings.TrimSpace(head)
	}
	return id
}

// Whether the text of a result of a tool that runs commands says a person approved the run at the prompt: the JSON object the text starts
// with holds a note under approvalKey that userApproved matches. Text a later step appended after the object, such as a hint of a
// folder's guidance, leaves the note as it is, and a note anywhere else, such as in the command's output, never counts
func approvedRun(text string) bool {
	if !strings.HasPrefix(text, "{") {
		return false
	}
	var result map[string]any
	if json.NewDecoder(strings.NewReader(text)).Decode(&result) != nil {
		return false
	}
	note, ok := result[approvalKey].(string)
	return ok && userApproved.MatchString(note)
}

// judge returns the reader's verdict on the command: a hardline command or one the hardline scan could not read to its end, an unflagged
// command, one of a kind never proposed, and one without a glob of its kind's shape that the allowlist check would let approve the command
// as it was written propose nothing. Any other proposes that glob
func judge(r *detect.Reader, command string) verdict {
	if r.Hardline(command) != "" || r.ScanIncomplete(command) {
		return verdict{}
	}
	description := r.Dangerous(command)
	shape, known := proposable[description]
	if !known || unsafeClass.MatchString(description) {
		return verdict{}
	}
	folded := strs.Line(r.FoldHomes(command))
	pattern := derive(folded)
	if pattern == "" || !shape.MatchString(pattern) || !globAllows(pattern, command) {
		return verdict{}
	}
	return verdict{proposes: true, description: description, pattern: pattern, folded: folded}
}

// The command a verdict proposes, as the profile shows it: its secrets masked as every approval display masks them, the values held for the
// profile among them, and anything that could hide part of it made visible. Nothing when the verdict proposes nothing, or when the masking
// reaches a token the glob keeps, as a masked secret there would be three wildcards in the entry
func proposed(profile string, v verdict) (approvedCommand, bool) {
	if !v.proposes {
		return approvedCommand{}, false
	}
	shown := tools.Visible(redact.Text(profile, v.folded, redact.Mode{Force: true}))
	if derive(shown) != v.pattern {
		return approvedCommand{}, false
	}
	return approvedCommand{description: v.description, pattern: v.pattern, example: example(shown)}, true
}

// Whether the allowlist check would let the glob approve the command as it was written: it trims the command, refuses a compound one,
// and compares it with the glob whole or as a glob. A glob made from a command with its home folded to ~ never matches the command as
// written, and neither does a command of several lines
func globAllows(glob, command string) bool {
	command = strings.TrimSpace(command)
	return command != "" && !compound(command) && (command == glob || tools.Glob(command, glob))
}

// The command as an example shows it: trimmed, and cut to exampleChars characters, the last three of them dots, when it is longer
func example(command string) string {
	short := []rune(strings.TrimSpace(command))
	if len(short) > exampleChars {
		return string(short[:exampleChars-3]) + "..."
	}
	return string(short)
}

// Narrow glob for a simple command: the program, or the program and its subcommand, then anything. Empty for a compound or risky one
func derive(command string) string {
	words := strings.Fields(command)
	if compound(command) || len(words) == 0 || unsafeRoot(words[0]) {
		return ""
	}
	if len(words) == 1 {
		return words[0]
	}
	if second := words[1]; strings.HasPrefix(second, "-") || strings.ContainsAny(second, "*?[$") {
		return words[0] + " *"
	}
	return words[0] + " " + words[1] + " *"
}

func unsafeRoot(word string) bool {
	name := strings.ToLower(word)
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	return unsafeRoots[name] || strings.HasPrefix(name, "mkfs")
}

// Suggest returns proposals from the approvals a person gave at the prompt in the profile's sessions in the last days, the most approved
// first. It leaves out globs the allowlist already has, written directly or through a variable reference, every kind of risky action but
// the ones proposable names, and globs approved fewer than least times. The commands are those that the tools of defs that run commands
// ran, as their calls in the store hold them.
func (a *Approvals) Suggest(ctx context.Context, cfg *config.Config, store sessions.Store, defs []tools.Def, days, least, limit int) ([]Proposal,
	error) {
	approved, err := a.history(ctx, cfg, store, defs, days)
	if err != nil {
		return nil, err
	}
	held := items(cfg, approvalsconfig.Allowlist)
	byPattern := map[string]*Proposal{}
	var order []string
	for _, c := range approved {
		if slices.ContainsFunc(held, func(each config.Item) bool { return each.Is(c.pattern) }) {
			continue
		}
		p := byPattern[c.pattern]
		if p == nil {
			p = &Proposal{Pattern: c.pattern, Kind: "glob"}
			byPattern[c.pattern] = p
			order = append(order, c.pattern)
		}
		p.Count++
		if !slices.Contains(p.Classes, c.description) {
			p.Classes = append(p.Classes, c.description)
		}
		if len(p.Examples) < exampleLimit && !slices.Contains(p.Examples, c.example) {
			p.Examples = append(p.Examples, c.example)
		}
	}
	var ranked []Proposal
	for _, k := range order {
		if p := byPattern[k]; p.Count >= max(least, 1) {
			sort.Strings(p.Classes)
			ranked = append(ranked, *p)
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].Count != ranked[j].Count {
			return ranked[i].Count > ranked[j].Count
		}
		return ranked[i].Pattern < ranked[j].Pattern
	})
	return ranked[:min(len(ranked), max(limit, 1))], nil
}
