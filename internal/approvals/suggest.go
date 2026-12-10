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

// Mine user-approved commands from session history into safe allowlist glob proposals. Smart-approved, allowlisted, remembered, and non-interactive runs are excluded, and only patterns matching proposable classes are suggested.

// Only approved risky classes mapped here are eligible for suggestions, each constrained to `<program> <subcommand> *` (optionally anchored in systemBins) so chained commands or agent-writable paths cannot sneak past.
var proposable = map[string]*regexp.Regexp{
	"docker restart/stop/kill (container lifecycle)": regexp.MustCompile(`^` + systemBins + `docker (?:restart|stop|kill) \*$`),
}

// systemBins restricts absolute executable paths in proposed globs to root-owned system directories.
const systemBins = `(?:/usr/bin/|/bin/|/usr/sbin/|/sbin/|/snap/bin/)?`

// Class descriptions excluded from suggestions even if added to proposable.
var unsafeClass = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`delete`, `\brm\b`, `destro`, `wipe`, `format`, `\bdisk\b`, `block device`, `\bdd\b`, `fork bomb`, `kill (?:all )?process`, `kill all`,
	`self-termination`, `shutdown`, `reboot`, `\bsudo\b`, `privilege`, `credential`, `\bssh\b`, `shell.rc`, `system config`, `system file`,
	`\bsql\b`, `\bchown\b`, `\bchmod\b`, `writable`, `overwrite`, `in-place edit`, `registry`, `pipe`, `obfuscation`, `remote content`,
	`remote script`, `heredoc`, `encoded`, `command substitution`, `process substitution`, `hardline`, `too complex to scan`,
}, "|"))

// Program names excluded as the root of any proposed glob.
var unsafeRoots = strs.Set("rm", "rmdir", "unlink", "shred", "dd", "fdisk", "parted", "wipefs", "sudo", "doas", "su", "chmod", "chown", "chgrp", "kill",
	"killall", "pkill", "halt", "shutdown", "reboot", "poweroff", "init", "del", "format", "truncate", "mkswap")

// approvalKey is the JSON field in command tool results that records how the gate approved the call.
const approvalKey = "approval"

// Gate approval note recorded on prompt/channel approvals (optionally suffixed with ", then interrupted"), matched against the full field value so command output cannot spoof it.
var userApproved = regexp.MustCompile(`(?s)^Command required approval \(.*\) and was approved (?:by the user|through .+)(?:, then interrupted)?\.$`)

// Display caps for example commands attached to each proposal.
const (
	exampleLimit = 3
	exampleChars = 100
)

// Proposal describes an allowlist pattern derived from frequently approved commands.
type Proposal struct {
	Pattern string
	// Always "glob" for proposed command patterns.
	Kind  string
	Count int
	// Sorted risk class descriptions matched by the approved commands.
	Classes []string
	// Up to exampleLimit redacted command previews truncated to exampleChars.
	Examples []string
}

// approvedCommand is a redacted user-approved invocation eligible for allowlist suggestion.
type approvedCommand struct {
	// Risk class description matched by the detector.
	description string
	// Candidate allowlist glob pattern.
	pattern string
	// example is the masked command text shown to the user, truncated to exampleChars.
	example string
}

// verdict caches detector classification and unmasked home-folded command text so redaction runs with current profile secrets when rendering proposals.
type verdict struct {
	proposes bool
	// Risk class description matched by the detector.
	description string
	// Candidate allowlist glob pattern.
	pattern string
	// Command with home directories folded to ~ and whitespace normalized.
	folded string
}

// mines caches detector verdicts per detector key up to minedBudget.
type mines struct {
	mu       sync.Mutex
	key      string
	verdicts map[string]verdict
}

// Maximum cached detector verdicts retained across Suggest calls.
const minedBudget = 1 << 15

// judged returns cached and newly evaluated detector verdicts for commands using dedicated per-worker readers.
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

// keep merges new verdicts for key into the cache, clearing prior entries if the key changes or minedBudget would be exceeded.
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
		// Updating an existing key keeps the entry count unchanged within a full cache.
		if _, held := m.verdicts[command]; !held && len(m.verdicts) >= minedBudget {
			continue
		}
		m.verdicts[command] = v
	}
}

// judges caps worker parallelism for classifying n commands so other work stays responsive.
func judges(n int) int {
	return max(1, min(n, 4, runtime.GOMAXPROCS(0)/2))
}

// storedCall decodes the provider-shaped tool call JSON stored in sessions.
type storedCall struct {
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// ranCommand records a single command tool call paired with its session and call ID.
type ranCommand struct {
	session, call, command string
}

// history scans command runner calls in the profile within the past days (all history when days <= 0) that carry a userApproved result note,
// deduplicating repeated compactions/branches and rejecting call IDs shared across different commands.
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
	// Count call-ID reuse across all history: an approval wait spanning the window boundary still resolves cleanly.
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

// ranSince collects commands executed by runners in matching sessions since the given timestamp (all history when zero).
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

// commanding returns deduplicated command-running tool definitions active for cfg's profile, sorted by name.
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

// commandOf extracts def.Subject (or the first non-empty string field if def.Subject is empty) from JSON tool arguments.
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

// bareID strips the trailing bridge item suffix after '|' so call IDs match their result rows.
func bareID(id string) string {
	id = strings.TrimSpace(id)
	if head, _, _ := strings.Cut(id, "|"); strings.TrimSpace(head) != "" {
		return strings.TrimSpace(head)
	}
	return id
}

// approvedRun reports whether result text begins with a JSON object where approvalKey matches userApproved.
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

// judge classifies command and returns a proposing verdict only if it is proposable, non-hardline, fully scanned, and matched by its derived glob.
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

// proposed formats and masks verdict text for display, returning false if redaction changes any token needed by the derived glob.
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

// globAllows reports whether allowlist matching would permit command using glob without folding home paths.
func globAllows(glob, command string) bool {
	command = strings.TrimSpace(command)
	return command != "" && !compound(command) && (command == glob || tools.Glob(command, glob))
}

// example trims command and truncates it to exampleChars with "..." when longer.
func example(command string) string {
	short := []rune(strings.TrimSpace(command))
	if len(short) > exampleChars {
		return string(short[:exampleChars-3]) + "..."
	}
	return string(short)
}

// derive builds a narrow `<program> [subcommand] *` allowlist glob for a simple command, returning "" for compound or unsafe commands.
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

// Suggest mines user-approved commands from session history over the past days and returns ranked allowlist proposals with at least least occurrences, capped at limit.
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
