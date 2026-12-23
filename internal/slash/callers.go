package slash

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/lotekrelay/icebath/v2/pkg/slashmatch"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Callers is a set of the kinds of caller a command tells apart when it says who may run it.
type Callers uint8

// The kinds of caller.
const (
	// Here is an icebath client on the server's computer: one in the server's own process, or one holding a ticket this computer's
	// control channel minted for it (server.Local). Whether its connection reaches every profile is a rule of its own (Who.Host).
	Here Callers = 1 << iota
	// Away is an icebath client not known to be on the server's computer: one on another computer, or one that signed in with a
	// password.
	Away
	// Chats is a sender in a chat app, and every other source of work that is no icebath client, such as a code editor, a webhook or a
	// scheduled job.
	Chats
	// Agents is a process the agent started, connected with the ticket the server minted for it.
	Agents
)

// Clients is every icebath client, on the server's computer or not.
const Clients = Here | Away

// everyone is the kinds of caller a command admits when none of its rules names kinds: every caller but a process the agent started.
const everyone = Here | Away | Chats

// kinds pairs each kind of caller with its value in SlashService, in the order a listing gives them.
var kinds = []struct {
	set   Callers
	proto slashv1.CallerKind
}{
	{Here, slashv1.CallerKind_CALLER_KIND_HERE},
	{Away, slashv1.CallerKind_CALLER_KIND_AWAY},
	{Chats, slashv1.CallerKind_CALLER_KIND_CHAT},
	{Agents, slashv1.CallerKind_CALLER_KIND_AGENT},
}

// Proto converts c to the kinds of caller SlashService lists.
func (c Callers) Proto() []slashv1.CallerKind {
	var out []slashv1.CallerKind
	for _, kind := range kinds {
		if c&kind.set != 0 {
			out = append(out, kind.proto)
		}
	}
	return out
}

// whom names the callers of c the way a refusal says where a command runs, such as "from an icebath client on the server's computer".
func whom(c Callers) string {
	var parts []string
	switch c & Clients {
	case Here:
		parts = append(parts, "from an icebath client on the server's computer")
	case Away:
		parts = append(parts, "from an icebath client on another computer")
	case Clients:
		parts = append(parts, "from an icebath client")
	}
	if c&Chats != 0 {
		parts = append(parts, "from a chat app")
	}
	if c&Agents != 0 {
		parts = append(parts, "from a process the agent started")
	}
	return strs.Or(parts)
}

// Who keeps a command, or some of its verbs, to the callers that may run it. A feature states it once on the command, and the listing,
// completion and the run of the command all follow it: a caller is never offered what it may not run, and the command refuses it in
// the feature's own words before it does anything.
type Who struct {
	// Verbs are the verbs the rule is for, aliases included, in any letter case. A call's verb words are read from its argument
	// (VerbOf), and a verb matches when those words start with it, so a verb of several words, such as "blank apply", is a form of the
	// verb it starts with. A word "*" stands for any one word and "..." for any number of words: "setup *" is setup with something after
	// it, and "reset ... confirm" is reset with confirm somewhere after it. Empty makes the rule the whole command's.
	Verbs []string
	// Except are forms of the verbs the rule is not for, each matched against the whole of a call's verb words, such as "tap list ..."
	// for a rule of "tap *" that keeps listing open, or "snapshot export -" for a rule of "snapshot".
	Except []string
	// Callers are the kinds of caller that may run it. Zero leaves the kind of caller to the command's other rules.
	Callers Callers
	// Host keeps it to a connection that reaches every profile of the server, for what acts on the whole server.
	Host bool
	// Grant is the ticket capability a connection a ticket authenticated must carry: the one the RPC that does the same thing is held to
	// (server.Guarded), such as server.CanLower. The run of the command holds the caller to it the way that RPC is held (server.Demand),
	// so a connection nothing proves the user started waits for /confirm where the RPC would. For a grant that lowers a protection
	// (server.CanLower, server.CanLock), a sender who may not lower one, such as a chat sender in a shared chat, is refused first
	// (tools.GuardOf).
	Grant string
	// Because says what it does that keeps it, as it completes "/<command> <verb> ..., so it runs only from an icebath client.", such as
	// "rewrites this profile's settings".
	Because string
	// Instead says what a caller the rule keeps out does instead, as a sentence the refusal ends with, such as "A client on another
	// computer downloads it with ProfileService.Export." Empty for none.
	Instead string
}

// match returns the words verb starts with that a verb of w matches, in lower case, or "" when no verb of w matches or a form w
// excepts is the whole of verb. verb is a call's verb words (VerbOf).
func (w Who) match(verb string) string {
	words := strings.Fields(strings.ToLower(verb))
	for _, each := range w.Except {
		if fields := strings.Fields(strings.ToLower(each)); len(fields) > 0 && whole(words, fields) {
			return ""
		}
	}
	for _, each := range w.Verbs {
		if fields := strings.Fields(strings.ToLower(each)); len(fields) > 0 {
			if n, ok := fits(words, fields); ok {
				return strings.Join(words[:n], " ")
			}
		}
	}
	return ""
}

// whole reports whether pattern says all of words, and not only the words they start with (fits).
func whole(words, pattern []string) bool {
	if len(pattern) == 0 {
		return len(words) == 0
	}
	switch {
	case pattern[0] == "...":
		for skip := 0; skip <= len(words); skip++ {
			if whole(words[skip:], pattern[1:]) {
				return true
			}
		}
		return false
	case len(words) == 0, pattern[0] != "*" && words[0] != pattern[0]:
		return false
	}
	return whole(words[1:], pattern[1:])
}

// fits reports whether words start with what pattern says, and how many words that takes: a word "*" is any one word, "..." is any
// number of words, the fewest that let the rest fit, and every other word is itself.
func fits(words, pattern []string) (int, bool) {
	if len(pattern) == 0 {
		return 0, true
	}
	switch {
	case pattern[0] == "...":
		for skip := 0; skip <= len(words); skip++ {
			if n, ok := fits(words[skip:], pattern[1:]); ok {
				return skip + n, true
			}
		}
		return 0, false
	case len(words) == 0, pattern[0] != "*" && words[0] != pattern[0]:
		return 0, false
	}
	if n, ok := fits(words[1:], pattern[1:]); ok {
		return n + 1, true
	}
	return 0, false
}

// covers reports whether w is the whole command's rule or a rule for a verb that verb starts with.
func (w Who) covers(verb string) bool {
	return len(w.Verbs) == 0 || w.match(verb) != ""
}

// said is the refusal of named for what keeps it: "/x y because, so it runs only ..." or "/x y runs only ..." when w gives no reason,
// then what to do instead when w says.
func (w Who) said(named, keeps string) string {
	refusal := named + " " + keeps + "."
	if w.Because != "" {
		refusal = named + " " + w.Because + ", so it " + keeps + "."
	}
	return strings.TrimSpace(refusal + " " + w.Instead)
}

// named is how a refusal of w names the command called name for verb: with the verb of w that verb starts with when w is a rule for
// some verbs.
func (w Who) named(name, verb string) string {
	if matched := w.match(verb); len(w.Verbs) > 0 && matched != "" {
		return "/" + name + " " + matched
	}
	return "/" + name
}

// held says that named, which lowers a protection, was not run for a sender who may not lower one, for the reason why.
func (w Who) held(named, why string) string {
	return named + " " + cmp.Or(w.Because, "lowers a protection") + ", so it was not run. " + strs.Full(why)
}

// lowers reports whether a command held to grant lowers a protection.
func lowers(grant string) bool {
	return grant == server.CanLower || grant == server.CanLock
}

// refusal says why a caller of the kinds kind may not run named, which w keeps to the callers it admits.
func (w Who) refusal(named string, kind, admits Callers) string {
	if kind == Agents {
		if w.Because == "" {
			return "A process the agent started may not run " + named + "."
		}
		return named + " " + w.Because + ", which a process the agent started may not do."
	}
	if admits == 0 {
		return w.said(named, "runs for no caller")
	}
	return w.said(named, "runs only "+whom(admits))
}

// Proto converts w to who may run a command or a verb, as SlashService lists it.
func (w Who) Proto() *slashv1.Who {
	return &slashv1.Who{Callers: w.Callers.Proto(), Host: w.Host, Grant: w.Grant}
}

// Link is what the server knows about the connection a caller came over.
type Link struct {
	// Known says the facts below were read from a request (LinkOf). A rule asked about a caller whose link is not known tells the kind
	// of caller from its surface alone and leaves out every check that needs the connection, which the run of the command makes.
	Known bool
	// Here says the caller is on the server's computer: in the server's own process, or holding a ticket this computer's control
	// channel minted for it that no agent and no sign-in page asked for (server.Local).
	Here bool
	// Agent says the ticket that authenticated the connection was minted for a process the agent started.
	Agent bool
	// Scoped says the ticket that authenticated the connection reaches a single profile.
	Scoped bool
	// Ticketed says a ticket authenticated the connection, and Capabilities are what it carries. A connection in the server's own
	// process, or one signed in with a password, has no ticket and is held to no capability.
	Ticketed     bool
	Capabilities []string
}

// LinkOf reads what the request in ctx tells about the connection its caller came over. A context that carries no request, such as
// the one a chat app or a scheduled job runs a command in, gives a connection that is neither on the server's computer nor ticketed.
func LinkOf(ctx context.Context) Link {
	link := Link{Known: true, Here: server.Local(ctx)}
	if grant, ok := server.Granted(ctx); ok {
		link.Agent, link.Scoped, link.Ticketed, link.Capabilities = grant.Agent, grant.Scope != server.ScopeHost, true, grant.Capabilities
	}
	return link
}

// Carries reports whether the connection may do what capability is needed for: it has no ticket, or its ticket carries capability.
func (l Link) Carries(capability string) bool {
	return !l.Ticketed || slices.Contains(l.Capabilities, capability)
}

// Caller is who sends a command: the client it comes from and the connection it comes over.
type Caller struct {
	// Client is the surface the request names and what its window declared.
	Client surface.Client
	// Link is what the server knows about the connection.
	Link Link
	// Chat says a chat sender sent the command whatever surface it names: a chat app limits the sender to some commands (Call.Commands),
	// or the command carries the chat sender it came from (tools.AuthorOf), as a scheduled job a chat sender set does.
	Chat bool
}

// Kind returns the kinds of caller c may be: the one kind its surface and its link say, and when its link is not known, every kind
// its surface allows.
func (c Caller) Kind() Callers {
	switch {
	case c.Link.Known && c.Link.Agent:
		return Agents
	case c.Chat || !surface.IsLocal(c.Client.Surface):
		return Chats
	case !c.Link.Known:
		return Here | Away | Agents
	case c.Link.Here:
		return Here
	}
	return Away
}

// Performs reports whether c's client declared that it performs the client action target.
func (c Caller) Performs(target string) bool {
	return c.Client.Has(ActionFeature(target))
}

// From returns who sent the call: the client it came from, the connection the request in ctx tells of, and whether a chat sender sent
// it.
func (c *Call) From(ctx context.Context) Caller {
	return Caller{Client: c.Caller(), Link: LinkOf(ctx), Chat: c.Commands != nil || tools.AuthorOf(ctx) != (tools.Author{})}
}

// VerbOf returns the verb words of a call's argument, which a rule for some verbs is matched against: its words from the first that
// neither starts with "@", which names a profile, nor with "-", which starts an option. That first word is the verb, and every word after
// it counts, one that starts with "@" or "-" included, since a rule's "*" must see it. They are in lower case and joined by single
// spaces, and "" for an argument with no verb. Words are read the way a command reads its argument (strs.Chat), so quoting a verb does
// not hide it.
func VerbOf(argument string) string {
	var words []string
	if read, err := strs.Chat(argument); err == nil {
		for _, word := range read {
			words = append(words, word.Text)
		}
	} else {
		for _, word := range strings.Fields(argument) {
			words = append(words, strings.Trim(word, `"'`))
		}
	}
	var verb []string
	for _, word := range words {
		switch {
		case word == "", len(verb) == 0 && (strings.HasPrefix(word, "@") || strings.HasPrefix(word, "-")):
		default:
			verb = append(verb, strings.Fields(strings.ToLower(word))...)
		}
	}
	return strings.Join(verb, " ")
}

// Admits returns the kinds of caller that may run the command with verb, or the command alone when verb is empty: what the rules for the
// whole command and for verb admit together, every caller but a process the agent started when no such rule names kinds, and icebath's
// own clients alone when the command is LocalOnly.
func (c Command) Admits(verb string) Callers {
	admitted, named := Here|Away|Chats|Agents, false
	for _, rule := range c.Who {
		if rule.Callers != 0 && rule.covers(verb) {
			admitted, named = admitted&rule.Callers, true
		}
	}
	if !named {
		admitted = everyone
	}
	if c.LocalOnly {
		admitted &= Clients
	}
	return admitted
}

// Rule returns who may run the command with verb, or the command alone when verb is empty, as its rules say together: the kinds of
// caller it admits, whether any rule keeps it to a connection that reaches every profile, and the capability the first rule that names
// one asks for.
func (c Command) Rule(verb string) Who {
	rule := Who{Callers: c.Admits(verb)}
	for _, each := range c.Who {
		if each.covers(verb) {
			rule.Host = rule.Host || each.Host
			rule.Grant = cmp.Or(rule.Grant, each.Grant)
		}
	}
	return rule
}

// Kept says why caller may not run the command with verb, or the command alone when verb is empty, by the kinds of caller it admits and
// by its rules (Who), or returns "". The checks a rule makes of the connection are made only when the caller's link is known.
func (c Command) Kept(caller Caller, verb string) string {
	kind := caller.Kind()
	if admits := c.Admits(verb); kind&admits == 0 {
		for _, rule := range c.Who {
			if rule.covers(verb) && rule.Callers != 0 && kind&rule.Callers == 0 {
				return rule.refusal(rule.named(c.Name, verb), kind, rule.Callers)
			}
		}
		if kind == Chats && c.LocalOnly {
			return "/" + c.Name + " is not available here. It works in an icebath client."
		}
		return Who{}.refusal("/"+c.Name, kind, admits)
	}
	if !caller.Link.Known {
		return ""
	}
	for _, rule := range c.Who {
		if !rule.covers(verb) {
			continue
		}
		named := rule.named(c.Name, verb)
		if rule.Host && caller.Link.Scoped {
			return rule.said(named, "runs only on a connection that reaches every profile of this server")
		}
		if rule.Grant != "" && !caller.Link.Carries(rule.Grant) {
			return "This connection's ticket does not carry the grant " + rule.Grant + ", which " + named + " needs."
		}
	}
	return ""
}

// Verb is a word a command's argument may start with to pick one of the things the command does, with who may run the command with it.
type Verb struct {
	Word string
	// Who is who may run the command with the verb (Command.Rule).
	Who Who
}

// Verbs returns the verbs of the command that caller may run: the fixed words its usage lets the argument start with, before or after
// an "@profile" word, then the verbs its rules name that its usage does not, each once. A rule's verb with "*" or "..." in it is a
// form a call fills in, which is not listed.
func (c Command) Verbs(caller Caller) []Verb {
	var words []string
	add := func(word string) {
		if word != "" && !strings.HasPrefix(word, "-") && !strings.HasPrefix(word, "@") &&
			!slices.ContainsFunc(words, func(each string) bool { return strings.EqualFold(each, word) }) {
			words = append(words, word)
		}
	}
	for _, before := range [][]string{nil, {"@profile"}} {
		for _, slot := range slashmatch.Next(c.Usage, before) {
			add(slot.Word)
		}
	}
	for _, rule := range c.Who {
		for _, verb := range rule.Verbs {
			if fields := strings.Fields(strings.ToLower(verb)); !slices.Contains(fields, "*") && !slices.Contains(fields, "...") {
				add(strings.Join(fields, " "))
			}
		}
	}
	var out []Verb
	for _, word := range words {
		if c.Kept(caller, word) == "" {
			out = append(out, Verb{Word: word, Who: c.Rule(word)})
		}
	}
	return out
}

// ArgumentRequired reports whether the command needs an argument: no way of reading its usage accepts the command alone. A client that
// completes the name of a command that needs none may send it at once.
func (c Command) ArgumentRequired() bool {
	return slashmatch.Required(c.Usage)
}

// guarded returns the command with its rules made part of what it runs: a caller its rules (Who) keep from it, or from the verb its
// argument starts with, is refused before the command does anything, and so is a process the agent started that no rule admits. Each
// rule's Grant holds the caller as the RPC that does the same is held (server.Demand). The run reads the caller's link from the
// request, so a runner that judged the caller by its surface alone cannot let it through. LocalOnly, like the other rules a surface
// alone decides, stays the runner's to check before the run (Refuses).
func (c Command) guarded() Command {
	run, rules := c.Run, c
	rules.LocalOnly = false
	c.Run = func(ctx context.Context, call *Call) (string, error) {
		caller, verb := call.From(ctx), VerbOf(call.Argument)
		if why := rules.Kept(caller, verb); why != "" {
			return "", errors.New(why)
		}
		for _, rule := range rules.Who {
			if rule.Grant == "" || !rule.covers(verb) {
				continue
			}
			named := rule.named(rules.Name, verb)
			if why := tools.GuardOf(ctx); why != "" && lowers(rule.Grant) {
				return "", errors.New(rule.held(named, why))
			}
			if err := server.Demand(ctx, rule.Grant, named); err != nil {
				return "", err
			}
		}
		return run(ctx, call)
	}
	return c
}
