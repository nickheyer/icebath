package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Verbs runs the /peers commands and the peer service calls for the peers in each profile. Every text another icebath sends goes
// through term.SanitizeDisplay before a verb shows it, so a peer can never clear the screen, retitle the window or restyle the lines
// around its answer.
type Verbs struct {
	config *config.Config
	peers  *peers.Peers
}

// From describes who runs /peers words: the profile settings for those words, whether a chat app limits the user to the commands that
// read, and whether the words were typed in a session, where a key would stay in the transcript
type From struct {
	Config        *config.Config
	Limited, Chat bool
}

// List returns the peers in the profile, and the address that other icebaths use to reach this icebath. The address is empty when no
// public address is set
func (v *Verbs) List(cfg *config.Config) ([]peers.Peer, string, error) {
	listed, err := v.peers.List(cfg)
	return listed, strings.TrimSpace(cfg.GetString(serverconfig.PublicURL)), err
}

// overview is the verb list that a usage error for /peers shows
const overview = "[list|add|set|remove|check|run|status|stop|help] ..."

// guide is the /peers help text: every command with its purpose, and how to see the syntax for a command
const guide = "**/peers** — connect this profile to other icebath instances.\n" +
	"\n" +
	"  `list`                            List peers, addresses and saved key status\n" +
	"  `add <name> <address> [options]`   Add a peer; --profile selects its profile, --note adds a description\n" +
	"  `set <name> [options]`             Edit a peer with --address, --profile or --note\n" +
	"  `remove <name>`                    Remove a peer and its key\n" +
	"  `check <peer>`                     Check connectivity and authentication\n" +
	"  `run [options] <peer> <text>`      Start a remote run in the background\n" +
	"  `status <peer> <run>`              Show a remote run's status\n" +
	"  `stop <peer> <run>`                Stop a remote run\n" +
	"\n" +
	"Add keys on the Peers screen or in the profile's .env file as ICEBATH_PEER_ followed by the peer name in uppercase. Use /peers help <command> for syntax."

// verb is one /peers command: its name and aliases, the usage line for /peers help, and the function that runs it
type verb struct {
	name    string
	aliases []string
	usage   string
	// Names of the options that take a value, separated by spaces
	values string
	// raw counts the words the verb takes before the rest of the line, which is its text exactly as typed. Zero means the verb has no
	// such text
	raw int
	// It only reads, so a user that a chat app limits to some of its commands runs it too
	reads bool
	run   func(c *call) (string, error)
}

// call is one verb run: the context, who runs it, the verb, and the words given in the line as typed
type call struct {
	ctx  context.Context
	from From
	verb verb
	slash.Given
}

// catalog returns the /peers commands in help order, each with its usage and its function
func (v *Verbs) catalog() []verb {
	return []verb{
		{name: "list", aliases: []string{"ls"}, usage: "list", reads: true, run: v.listed},
		{name: "add", usage: "add <name> <address> [--profile <profile there>] [--key <key>] [--note <text>]", values: "profile key note",
			run: v.added},
		{name: "set", usage: "set <name> [--address <address>] [--profile <profile there>] [--key <key>] [--note <text>]",
			values: "address profile key note", run: v.changed},
		{name: "remove", aliases: []string{"rm"}, usage: "remove <name>", run: v.removed},
		{name: "check", usage: "check <peer>[/profile]", reads: true, run: v.checked},
		{name: "run", usage: "run [--key <key>] [--session <session there>] <peer>[/profile] <text>", values: "key session", raw: 1,
			run: v.started},
		{name: "status", usage: "status <peer>[/profile] <run>", reads: true, run: v.polled},
		{name: "stop", usage: "stop <peer>[/profile] <run>", run: v.stopped},
	}
}

// Run runs the words after /peers and returns the answer. When the words are not understood, it returns false and the usage line for the
// verb
func (v *Verbs) Run(ctx context.Context, from From, line string) (string, bool, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return wrong(overview, err.Error())
	}
	if len(words) > 0 && slash.Helping(words[0].Text) {
		if len(words) == 1 {
			return guide, true, nil
		}
		found, ok := v.find(words[1].Text)
		if !ok {
			return unknown(words[1].Text)
		}
		return "/peers " + found.usage, true, nil
	}
	name, rest := "list", words
	if len(words) > 0 && !strings.HasPrefix(words[0].Text, "-") {
		name, rest = words[0].Text, words[1:]
	}
	found, ok := v.find(name)
	if !ok {
		return unknown(name)
	}
	if slash.Asked(rest, found.raw) {
		return "/peers " + found.usage, true, nil
	}
	if from.Limited && !found.reads {
		return "", true, fmt.Errorf("Only the command admins may run /peers %s here. You may run the /peers commands that read: %s.",
			found.name, strs.And(v.readers()))
	}
	given, err := slash.Parse("peers", found.name, found.usage, slash.Options{Values: found.values, Raw: found.raw}, line, rest)
	if err != nil {
		return err.Error(), false, nil
	}
	said, err := found.run(&call{ctx: ctx, from: from, verb: found, Given: given})
	if usage, kept := slash.Answered(said, err); err != nil && kept == nil {
		return usage, false, nil
	}
	return said, true, err
}

// Words not understood: what the verb takes, then why the words given don't fit it
func wrong(usage, why string) (string, bool, error) {
	return slash.Wrong("peers", usage, why).Error(), false, nil
}

// unknown answers a word that is not a /peers command
func unknown(word string) (string, bool, error) {
	return wrong(overview, fmt.Sprintf("/peers has no command %s. /peers help lists the commands.", strs.Typed(word)))
}

// find returns the verb for the word, matched by its name or by an alias
func (v *Verbs) find(word string) (verb, bool) {
	word = strings.ToLower(word)
	for _, found := range v.catalog() {
		if found.name == word || slices.Contains(found.aliases, word) {
			return found, true
		}
	}
	return verb{}, false
}

// readers returns the names for the verbs that only read, in help order
func (v *Verbs) readers() []string {
	var names []string
	for _, found := range v.catalog() {
		if found.reads {
			names = append(names, found.name)
		}
	}
	return append(names, "help")
}

// key returns the key given with --key. It refuses a key typed in a session, because the session transcript would keep it
func (c *call) key() (string, error) {
	if !c.Has("key") {
		return "", nil
	}
	if c.from.Chat {
		return "", errors.New("A key typed in a session stays in its transcript, so keys are not accepted here. Enter it on the Peers " +
			"screen, or put it in the profile's .env.")
	}
	key := c.Value("key")
	if key == "" {
		return "", c.Wrong("--key needs the key the profile there takes.")
	}
	return key, nil
}

// listed lists the peers with the address, the profile there and the key state for each. Then it gives the address that other icebaths
// use to reach this icebath.
func (v *Verbs) listed(c *call) (string, error) {
	if len(c.Words) > 0 {
		return "", c.Wrong("/peers list has no arguments.")
	}
	listed, reached, err := v.List(c.from.Config)
	if err != nil {
		return "", err
	}
	var lines []string
	if len(listed) == 0 {
		lines = append(lines, "No peers yet.")
	}
	for _, peer := range listed {
		line := fmt.Sprintf("• **%s** %s", peer.Name, peer.URL)
		if peer.Profile != "" {
			line += " (profile " + peer.Profile + ")"
		}
		if !peer.Keyed {
			line += " — no key kept, set " + peers.KeyVariable(peer.Name)
		}
		if peer.Note != "" {
			line += " — " + peer.Note
		}
		if needs := v.peers.Needs(c.from.Config, peer.Name); len(needs) > 0 {
			line += "\n  Used by " + strs.And(needs) + "."
		}
		lines = append(lines, line)
	}
	if reached == "" {
		lines = append(lines, "", "Other icebaths can't seat your profiles in their rooms until Public address in /settings server is set.")
	} else {
		lines = append(lines, "", "Other icebaths reach this one at "+reached+".")
	}
	return strings.Join(lines, "\n"), nil
}

// added adds the named peer at the address
func (v *Verbs) added(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Give the peer, then its server address, such as /peers add spark http://spark.lan:7433.")
	}
	if _, err := v.peers.Peer(c.from.Config, c.Words[0]); err == nil {
		return "", fmt.Errorf("There is a peer %s already. Change it with /peers set %s.", c.Words[0], c.Words[0])
	}
	key, err := c.key()
	if err != nil {
		return "", err
	}
	saved, _, err := v.peers.Save(c.from.Config, peers.Peer{Name: c.Words[0], URL: c.Words[1], Profile: c.Value("profile"),
		Note: c.Value("note")}, key)
	if err != nil {
		return "", err
	}
	return kept("Added", saved), nil
}

// kept returns the sentence about a saved peer: its address, and how to give it a key when the peer has no key
func kept(what string, peer peers.Peer) string {
	said := fmt.Sprintf("%s the peer %s at %s.", what, peer.Name, peer.URL)
	if !peer.Keyed {
		said += " Enter its profile's key on the Peers screen, or put it in this profile's .env as " +
			peers.KeyVariable(peer.Name) + "."
	}
	return said
}

// changed changes the peer fields that the options set and keeps the other fields
func (v *Verbs) changed(c *call) (string, error) {
	if len(c.Words) != 1 {
		return "", c.Wrong("Give the peer to change, then the options to change.")
	}
	found, err := v.peers.Peer(c.from.Config, c.Words[0])
	if err != nil {
		return "", err
	}
	key, err := c.key()
	if err != nil {
		return "", err
	}
	if !c.Has("address") && !c.Has("profile") && !c.Has("note") && key == "" {
		return "", c.Wrong("Say what changes: --address, --profile, --key or --note.")
	}
	if c.Has("address") {
		found.URL = c.Value("address")
	}
	if c.Has("profile") {
		found.Profile = c.Value("profile")
	}
	if c.Has("note") {
		found.Note = c.Value("note")
	}
	saved, _, err := v.peers.Save(c.from.Config, found, key)
	if err != nil {
		return "", err
	}
	return kept("Changed", saved), nil
}

// Takes the peer out with its key
func (v *Verbs) removed(c *call) (string, error) {
	name, err := c.One("Give the peer to remove.")
	if err != nil {
		return "", err
	}
	if err := v.peers.Remove(c.from.Config, name); err != nil {
		return "", err
	}
	return "Removed the peer " + strings.ToLower(name) + " and its key.", nil
}

// Asks the peer whether it answers and takes its key
func (v *Verbs) checked(c *call) (string, error) {
	target, err := c.One("Give the peer to check, and add a profile after a slash to use a profile other than its default.")
	if err != nil {
		return "", err
	}
	health, err := v.peers.Check(c.ctx, c.from.Config, target)
	if err != nil {
		return "", err
	}
	if health.Problem != "" {
		return health.Problem, nil
	}
	// The peer sends its version and its profile name
	said := fmt.Sprintf("%s answers in %s and takes its key: icebath %s, profile %s.", health.Peer, strs.Span(health.Took),
		strs.Filled(shownLine(health.Version), "of an unknown version"), strs.Filled(shownLine(health.Profile), "unnamed"))
	if len(health.Serves) > 0 {
		said += " It can " + strs.And(health.Serves) + "."
	}
	if len(health.Lacks) > 0 {
		said += " It can't " + strs.And(health.Lacks) + "."
	}
	return said, nil
}

// started starts a run at the peer that answers the text after the peer name, and returns the command that follows the run
func (v *Verbs) started(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Give the peer, then the prompt.")
	}
	started, err := v.peers.Run(c.ctx, c.from.Config, c.Words[0], c.Text(1), c.Value("key"), c.Value("session"))
	if err != nil {
		return "", err
	}
	// The peer sends the run id
	run := shownLine(started.Run)
	said := fmt.Sprintf("Started the run %s on %s, under the key %s. /peers status %s %s shows its status.", run, started.Target,
		started.Key, started.Target, run)
	if started.Replayed {
		said = fmt.Sprintf("The key %s already started the run %s on %s. /peers status %s %s shows its status.", started.Key, run,
			started.Target, started.Target, run)
	}
	if !started.Durable {
		said += " The peer does not keep the run's key across a restart, so save the run id rather than starting it again."
	}
	return said, nil
}

// The peer and the run the words name
func (c *call) run() (string, string, error) {
	if len(c.Words) != 2 {
		return "", "", c.Wrong("Give the peer, then the run id.")
	}
	return c.Words[0], c.Words[1], nil
}

// polled reports the state of a run at the peer
func (v *Verbs) polled(c *call) (string, error) {
	target, run, err := c.run()
	if err != nil {
		return "", err
	}
	standing, err := v.peers.Status(c.ctx, c.from.Config, target, run)
	if err != nil {
		return "", err
	}
	return standingSaid(standing), nil
}

// Stops a run at the peer
func (v *Verbs) stopped(c *call) (string, error) {
	target, run, err := c.run()
	if err != nil {
		return "", err
	}
	standing, err := v.peers.Stop(c.ctx, c.from.Config, target, run)
	if err != nil {
		return "", err
	}
	return standingSaid(standing), nil
}

// standingSaid returns the run state for the user: the run and its status, the approvals it waits for, and its answer or the reason it
// failed. The peer sends the run id, the status, the answer and the reason, so each goes through term.SanitizeDisplay, and the id and the
// status stay on the first line.
func standingSaid(standing peers.Standing) string {
	status := strings.ReplaceAll(shownLine(standing.Status), "_", " ")
	lines := []string{fmt.Sprintf("%s of %s: %s", shownLine(standing.Run), standing.Target, status)}
	if standing.Waiting > 0 {
		lines = append(lines, fmt.Sprintf("It waits on %s there.", strs.Count(standing.Waiting, "approval")))
	}
	if output := term.SanitizeDisplay(standing.Output); output != "" {
		lines = append(lines, output)
	}
	if failure := term.SanitizeDisplay(standing.Error); failure != "" {
		lines = append(lines, strs.Full(failure))
	}
	return strings.Join(lines, "\n")
}

// shownLine returns one line of text that another icebath sent, safe to show in a terminal
func shownLine(text string) string {
	return strs.Line(term.SanitizeDisplay(text))
}
