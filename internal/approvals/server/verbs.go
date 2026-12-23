package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Command is the slash command whose words Verbs answers.
const Command = "approvals"

// Verbs answers the words of /approvals that read or change the allowlist and check commands (approvals.WordsUsage), doing what the
// approvals service does over RPC, after an optional @profile that names the profile they act on.
type Verbs struct {
	s *service
}

// verb is one word of /approvals that Verbs answers.
type verb struct {
	name, usage, about string
	// Option names that take a value
	values string
	// The rest of the line after the word is one text, so commands and patterns keep their spaces, quotes and dashes
	text bool
	// What loosens the approval rules, so a sender the context holds back cannot run it, nil for a word that never does
	loosens func(c *call) bool
	run     func(c *call) (string, error)
}

// call is one run of a word.
type call struct {
	ctx context.Context
	// Settings of the profile the word acts on
	cfg *config.Config
	// Session the command was typed in, empty outside one and when the line names another profile
	session string
	// Text after the word, for a word that takes the rest of the line as text
	text string
	slash.Given
}

// always says a word loosens the approval rules whatever it is given.
func always(*call) bool { return true }

// verbs returns the words Verbs answers.
func (v *Verbs) verbs() []verb {
	return []verb{
		{name: "list", usage: "list", about: "List what runs without asking, and the approval mode", run: v.listed},
		{name: "kinds", usage: "kinds", about: "List the kinds of risky action an entry can allow as a whole", run: v.kinds},
		{name: "allow", usage: "allow <command|pattern|kind>", text: true, loosens: always, run: v.allow,
			about: "Let a command, a pattern of commands with * or a kind of action run without asking, one entry per line"},
		{name: "remove", usage: "remove <entry>", text: true, run: v.remove,
			about: "Make allowed entries ask again, one entry per line, as written or as their references resolve"},
		{name: "change", usage: "change <old> <new>", loosens: always, run: v.change,
			about: "Replace an allowed entry with another, quoting each one that holds spaces"},
		{name: "suggest", usage: "suggest [--days N] [--min N] [--limit N] [apply N,...]", values: "days min limit", run: v.suggest,
			loosens: func(c *call) bool { return len(c.Words) > 0 && strings.EqualFold(c.Words[0], "apply") },
			about:   "Propose entries from the commands you approved most often, and allow the proposals you number after apply"},
		{name: "test", usage: "test [--backend name] <command>", text: true, run: v.test,
			about: "Show whether a command runs, asks first or is refused, without running it"},
	}
}

// find returns the word of line, after an optional @profile, Verbs answers, and false when it answers none.
func (v *Verbs) find(line string) (verb, bool) {
	_, rest := profile.Split(line)
	word, _, _ := strings.Cut(strings.TrimSpace(rest), " ")
	word = strings.ToLower(strings.TrimSpace(word))
	at := slices.IndexFunc(v.verbs(), func(one verb) bool { return one.name == word })
	if at < 0 {
		return verb{}, false
	}
	return v.verbs()[at], true
}

// Answers reports whether line, the words after /approvals, starts with a word Verbs answers, or asks for help.
func (v *Verbs) Answers(line string) bool {
	_, rest := profile.Split(line)
	if word, _, _ := strings.Cut(strings.TrimSpace(rest), " "); slash.Helping(word) {
		return true
	}
	_, ok := v.find(line)
	return ok
}

// Loosens reports whether line would loosen the approval rules: an allow, a change or a suggest apply.
func (v *Verbs) Loosens(line string) bool {
	found, ok := v.find(line)
	if !ok || found.loosens == nil {
		return false
	}
	c, err := v.read(context.Background(), nil, "", line, found)
	return err != nil || found.loosens(c)
}

// guide is the help text of /approvals, the mode words of the command included.
func (v *Verbs) guide() string {
	lines := []string{"**/approvals**: when the agent asks before a risky command.", "",
		"  `[manual|smart|off|default] [--session]`  Set the approval mode of the profile, or of this session with --session"}
	for _, one := range v.verbs() {
		lines = append(lines, fmt.Sprintf("  `[@profile] %s`  %s", one.usage, one.about))
	}
	lines = append(lines, "", "Allowing, changing and applying a suggestion loosen the rules, so only the user can do them.")
	return strings.Join(lines, "\n")
}

// read parses line for the word found, resolving an @profile prefix against cfg (cfg may be nil to parse only).
func (v *Verbs) read(ctx context.Context, cfg *config.Config, session, line string, found verb) (*call, error) {
	if named, rest := profile.Split(line); named != "" {
		if cfg != nil {
			reached, err := views.Profile(ctx, cfg, named)
			if err != nil {
				return nil, err
			}
			cfg = reached
		}
		line, session = rest, ""
	}
	words, err := strs.Chat(line)
	if err != nil {
		return nil, err
	}
	c := &call{ctx: ctx, cfg: cfg, session: session}
	if found.text {
		if len(words) > 1 {
			c.text = strings.TrimSpace(line[words[1].Start:])
		}
		return c, nil
	}
	c.Given, err = slash.Parse(Command, found.name, found.usage, slash.Options{Values: found.values}, line, words[1:])
	return c, err
}

// Run answers line, the words after /approvals, for the profile of cfg (or the one an @profile prefix names), in session when the
// command was typed in one. A word that loosens the approval rules is refused to a sender the context holds back.
func (v *Verbs) Run(ctx context.Context, cfg *config.Config, session, line string) (string, error) {
	_, rest := profile.Split(line)
	if word, _, _ := strings.Cut(strings.TrimSpace(rest), " "); slash.Helping(word) {
		return v.guide(), nil
	}
	found, ok := v.find(line)
	if !ok {
		word, _, _ := strings.Cut(strings.TrimSpace(rest), " ")
		return "", slash.Wrong(Command, approvals.WordsUsage, fmt.Sprintf("%s is not an /approvals word. /approvals help lists them.",
			strs.Typed(word)))
	}
	if words, err := strs.Chat(rest); err == nil && !found.text && slash.Asked(words[1:], 0) {
		return "/approvals " + found.usage + "\n" + found.about + ".", nil
	}
	c, err := v.read(ctx, cfg, session, line, found)
	if err != nil {
		return "", err
	}
	if found.loosens != nil && found.loosens(c) {
		if why := tools.GuardOf(ctx); why != "" {
			return "", errors.New(why)
		}
	}
	return found.run(c)
}

// lines splits text into its non-empty trimmed lines, one entry each.
func lines(text string) []string {
	var out []string
	for line := range strings.SplitSeq(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// quoted shows an entry or a command as code.
func quoted(text string) string {
	return "`" + strings.ReplaceAll(text, "`", "'") + "`"
}

func (v *Verbs) listed(c *call) (string, error) {
	listed := v.s.list(c.cfg, c.session)
	out := []string{"Approvals in profile " + c.cfg.Profile() + ": Mode is " + approvals.ModeShown(c.cfg) + "."}
	if listed.GetWinning() != "" {
		out = append(out, listed.GetWinning())
	}
	if c.session != "" {
		out = append(out, "This session asks as "+approvals.ModeTitle(c.cfg, listed.GetEffectiveMode())+".")
	}
	if len(listed.GetEntries()) == 0 {
		return strings.Join(append(out, "Nothing runs without asking yet. /approvals allow <command|pattern|kind> adds an entry."), "\n"), nil
	}
	out = append(out, "", "Runs without asking:")
	for _, entry := range listed.GetEntries() {
		line := "- " + quoted(entry.GetValue()) + ": " + strings.ToLower(entry.GetThrough())
		if entry.GetKind() == approvals.KindAction && entry.GetTitle() != entry.GetValue() {
			line += " (" + entry.GetTitle() + ")"
		}
		if entry.GetUnset() != "" {
			line += ". " + entry.GetUnset()
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n"), nil
}

func (v *Verbs) kinds(c *call) (string, error) {
	listed := v.s.list(c.cfg, "")
	if len(listed.GetKinds()) == 0 {
		return "No kind of risky action can be allowed as a whole in profile " + c.cfg.Profile() + ".", nil
	}
	out := []string{"Kinds of risky action an entry can allow as a whole (/approvals allow <kind>):"}
	for _, kind := range listed.GetKinds() {
		line := "- " + quoted(kind.GetValue()) + " " + kind.GetTitle()
		if kind.GetAbout() != "" {
			line += ": " + kind.GetAbout()
		}
		if kind.GetAllowed() {
			line += " (allowed)"
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n"), nil
}

func (v *Verbs) allow(c *call) (string, error) {
	entries := lines(c.text)
	if len(entries) == 0 {
		return "", slash.Wrong(Command, "allow <command|pattern|kind>", "Give the command, pattern or kind to allow.")
	}
	added, size, err := v.s.approvals.Allow(c.cfg, entries)
	if err != nil {
		return "", err
	}
	if len(added) == 0 {
		if len(entries) == 1 {
			return quoted(entries[0]) + " already runs without asking.", nil
		}
		return "These already run without asking.", nil
	}
	quotedAll := make([]string, len(added))
	for i, entry := range added {
		quotedAll[i] = quoted(entry)
	}
	return fmt.Sprintf("Allowed %s. %s without asking in profile %s.", strs.And(quotedAll), running(size), c.cfg.Profile()), nil
}

// running says how many allowlist entries run without asking.
func running(n int) string {
	if n == 1 {
		return "1 entry runs"
	}
	return strs.Count(n, "entry") + " run"
}

func (v *Verbs) remove(c *call) (string, error) {
	entries := lines(c.text)
	if len(entries) == 0 {
		return "", slash.Wrong(Command, "remove <entry>", "Give the entry to remove.")
	}
	if err := v.s.disallow(c.cfg, entries); err != nil {
		return "", plain(err)
	}
	return fmt.Sprintf("%s %s again in profile %s.", strs.And(entries), asks(len(entries)), c.cfg.Profile()), nil
}

// asks is the verb of n entries that ask before they run.
func asks(n int) string {
	if n == 1 {
		return "asks"
	}
	return "ask"
}

func (v *Verbs) change(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Give the entry to replace and the one that replaces it, quoting each one that holds spaces.")
	}
	if err := v.s.approvals.Change(c.cfg, c.Words[0], c.Words[1]); err != nil {
		return "", err
	}
	return fmt.Sprintf("Changed %s to %s in profile %s.", quoted(c.Words[0]), quoted(c.Words[1]), c.cfg.Profile()), nil
}

func (v *Verbs) suggest(c *call) (string, error) {
	days, least, limit := approvals.SuggestDays, 0, 0
	for name, into := range map[string]*int{"days": &days, "min": &least, "limit": &limit} {
		if !c.Has(name) {
			continue
		}
		n, err := strconv.Atoi(c.Value(name))
		if err != nil || n < 0 {
			return "", c.Wrong(fmt.Sprintf("--%s takes a whole number of 0 or more, not %s.", name, strs.Typed(c.Value(name))))
		}
		*into = n
	}
	applying := len(c.Words) > 0 && strings.EqualFold(c.Words[0], "apply")
	if len(c.Words) > 0 && !applying {
		return "", c.Wrong(fmt.Sprintf("%s is not a suggest word. Use apply followed by proposal numbers.", strs.Typed(c.Words[0])))
	}
	response, err := v.s.suggest(c.ctx, c.cfg, "", days, least, limit)
	if err != nil {
		return "", plain(err)
	}
	proposals := response.GetProposals()
	if applying {
		picked, err := selection(strings.Join(c.Words[1:], ","), len(proposals))
		if err != nil {
			return "", c.Wrong(err.Error())
		}
		var patterns []string
		for _, i := range picked {
			patterns = append(patterns, proposals[i].GetPattern())
		}
		_, size, err := v.s.approvals.Allow(c.cfg, patterns)
		if err != nil {
			return "", err
		}
		out := []string{"These now run without asking:"}
		for _, pattern := range patterns {
			out = append(out, "- "+quoted(pattern))
		}
		return strings.Join(append(out, fmt.Sprintf("%s without asking in profile %s.", running(size), c.cfg.Profile())), "\n"), nil
	}
	window := "all of your history"
	if response.GetDays() > 0 {
		window = "the last " + strs.Count(int(response.GetDays()), "day")
	}
	if len(proposals) == 0 {
		return fmt.Sprintf("There is nothing to propose. A command you approved at least %s in %s shows here, and some kinds are never "+
			"proposed. Lower --min or raise --days to see more.", strs.Count(int(response.GetMinCount()), "time"), window), nil
	}
	out := []string{fmt.Sprintf("Commands you approved often in %s, which could run without asking:", window)}
	for i, p := range proposals {
		out = append(out, fmt.Sprintf("%d. %s, approved %s", i+1, quoted(p.GetPattern()), strs.Count(int(p.GetCount()), "time")))
		for _, class := range p.GetClasses() {
			out = append(out, "   Kind: "+class)
		}
		for _, example := range p.GetExamples() {
			out = append(out, "   Example: "+quoted(example))
		}
	}
	return strings.Join(append(out, "Nothing has changed yet. /approvals suggest apply 1,3 allows the proposals you number."), "\n"), nil
}

// selection reads comma- or space-separated 1-based proposal numbers into deduplicated 0-based indices of total proposals.
func selection(spec string, total int) ([]int, error) {
	if total == 0 {
		return nil, errors.New("There are no proposals to apply.")
	}
	var indices []int
	for _, part := range strings.FieldsFunc(spec, func(r rune) bool { return r == ',' || r == ' ' }) {
		n, err := strconv.Atoi(part)
		if err != nil {
			return nil, fmt.Errorf("%s is not a number. Give proposal numbers such as 1,3.", strs.Typed(part))
		}
		if n < 1 || n > total {
			return nil, fmt.Errorf("There is no proposal %d. Give numbers from 1 to %d.", n, total)
		}
		if !slices.Contains(indices, n-1) {
			indices = append(indices, n-1)
		}
	}
	if len(indices) == 0 {
		return nil, errors.New("apply needs proposal numbers, such as 1,3.")
	}
	return indices, nil
}

// Verdicts as a person reads them.
var decisions = map[string]string{
	approvals.Allowed:  "Runs without asking",
	approvals.Asks:     "Asks first",
	approvals.Hardline: "Always refused",
	approvals.UserDeny: "Refused by Blocked",
}

func (v *Verbs) test(c *call) (string, error) {
	backend, command := "", c.text
	if words, err := strs.Chat(command); err == nil && len(words) > 0 {
		switch name, value, valued := strings.Cut(words[0].Text, "="); {
		case name == "--backend" && valued:
			backend, command = value, strings.TrimSpace(command[words[0].End:])
		case name == "--backend" && len(words) > 1:
			backend, command = words[1].Text, strings.TrimSpace(command[words[1].End:])
		case name == "--backend":
			return "", slash.Wrong(Command, "test [--backend name] <command>", "--backend needs a value after it.")
		}
	}
	if command == "" {
		return "", slash.Wrong(Command, "test [--backend name] <command>", "Give the command to test.")
	}
	response, err := v.s.test(c.cfg, c.session, command, backend)
	if err != nil {
		return "", plain(err)
	}
	said := fmt.Sprintf("%s on %s: %s.", quoted(response.GetCommand()), response.GetBackendTitle(),
		decisions[response.GetVerdict()])
	if response.GetRule() != "" {
		said += " Rule: " + response.GetRule() + "."
	}
	return said + " " + response.GetDetail(), nil
}

// plain returns the message of a Connect error alone, the sentence a chat shows.
func plain(err error) error {
	if failure, ok := errors.AsType[*connect.Error](err); ok {
		return errors.New(failure.Message())
	}
	return err
}
