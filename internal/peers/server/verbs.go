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
)

// What the service and /peers do with the peers of each profile
type Verbs struct {
	config *config.Config
	peers  *peers.Peers
}

// Who runs words of /peers: the settings of the profile they are for, a person a chat app limits to commands that read, and words typed
// in a chat, where a key would stay in the transcript
type From struct {
	Config        *config.Config
	Limited, Chat bool
}

// The peers of the profile, and the address other icebaths reach this one at, empty when none is set
func (v *Verbs) List(cfg *config.Config) ([]peers.Peer, string, error) {
	listed, err := v.peers.List(cfg)
	return listed, strings.TrimSpace(cfg.GetString(serverconfig.PublicURL)), err
}

// Verbs of /peers as a usage error names them
const overview = "[list|add|set|remove|check|run|status|stop|help] …"

// The commands of /peers, each with what it does, and how to learn what one takes
const guide = "**/peers** — other icebaths this profile reaches.\n" +
	"\n" +
	"  `list`                              The peers, each with its address and whether its key is kept\n" +
	"  `add <name> <address> [options]`    Add a peer: --profile names the profile there, --note says what it is\n" +
	"  `set <name> [options]`              Change a peer: --address, --profile, --note\n" +
	"  `remove <name>`                     Take a peer out, with its key\n" +
	"  `check <peer>`                      Whether the peer answers and takes its key\n" +
	"  `run [options] <peer> <text>`       Start a run at the peer that answers the text, and leave it going\n" +
	"  `status <peer> <run>`               How a run at the peer stands\n" +
	"  `stop <peer> <run>`                 Stop a run at the peer\n" +
	"\n" +
	"A key is given on the Peers screen, or in the .env of the profile as ICEBATH_PEER_ and the name in capitals. `/peers help <command>` " +
	"shows what a command takes."

// A verb of /peers: its name and the names it also answers to, what it takes as /peers help shows it, and what it does
type verb struct {
	name    string
	aliases []string
	usage   string
	// Names of the options that take a value, separated by spaces
	values string
	// Words of its own after which the rest of the line is its text as typed; none for zero
	raw int
	// It only reads, so a person a chat app limits to some of its commands runs it too
	reads bool
	run   func(c *call) (string, error)
}

// One run of a verb: the context, who runs it, the verb, and what it was given in the line as typed
type call struct {
	ctx  context.Context
	from From
	verb verb
	slash.Given
}

// Verbs of /peers, each with what it takes and does, in the order /peers help names them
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
		{name: "status", usage: "status <peer>[/profile] <run>", reads: true, run: v.stood},
		{name: "stop", usage: "stop <peer>[/profile] <run>", run: v.stopped},
	}
}

// Runs the words that follow /peers: what they answered, or ok false with what the verb takes when they are not understood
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

// Words that name no verb of /peers
func unknown(word string) (string, bool, error) {
	return wrong(overview, fmt.Sprintf("/peers has no command %s. /peers help lists the commands.", strs.Typed(word)))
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

// Names of the verbs that only read, in the order /peers help names them
func (v *Verbs) readers() []string {
	var names []string
	for _, found := range v.catalog() {
		if found.reads {
			names = append(names, found.name)
		}
	}
	return append(names, "help")
}

// The key given with --key, refused when it was typed in a chat, whose transcript would keep it
func (c *call) key() (string, error) {
	if !c.Has("key") {
		return "", nil
	}
	if c.from.Chat {
		return "", errors.New("A key typed in a chat stays in the transcript of the session, so it is not taken here. Give it on the Peers " +
			"screen, or put it in the .env of the profile.")
	}
	key := c.Value("key")
	if key == "" {
		return "", c.Wrong("--key needs the key the profile there takes.")
	}
	return key, nil
}

// Lists the peers with where each is, the profile there and whether its key is kept, then the address others reach this icebath at
func (v *Verbs) listed(c *call) (string, error) {
	if len(c.Words) > 0 {
		return "", c.Wrong("/peers list takes no words.")
	}
	listed, reached, err := v.List(c.from.Config)
	if err != nil {
		return "", err
	}
	var lines []string
	if len(listed) == 0 {
		lines = append(lines, "No peers yet. Add one: /peers add <name> <address>, then give it its key on the Peers screen.")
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

// Adds the peer of the name at the address
func (v *Verbs) added(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Name the peer, then give the address of its server, such as /peers add spark http://spark.lan:7433.")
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

// What a save says of the peer: where it is, and how to give it its key when none is kept
func kept(what string, peer peers.Peer) string {
	said := fmt.Sprintf("%s the peer %s at %s.", what, peer.Name, peer.URL)
	if !peer.Keyed {
		said += " Give it the key of its profile on the Peers screen, or put it in the .env of this profile as " +
			peers.KeyVariable(peer.Name) + "."
	}
	return said
}

// Changes what the options name of the peer, the rest kept
func (v *Verbs) changed(c *call) (string, error) {
	if len(c.Words) != 1 {
		return "", c.Wrong("Name the peer to change, then the options of what changes.")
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
	name, err := c.One("Name the peer to remove.")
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
	target, err := c.One("Name the peer to check, and the profile there after a slash where it is not the peer's own.")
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
	said := fmt.Sprintf("%s answers in %s and takes its key: icebath %s, profile %s.", health.Peer, strs.Span(health.Took),
		strs.Filled(health.Version, "of an unknown version"), strs.Filled(health.Profile, "unnamed"))
	if len(health.Serves) > 0 {
		said += " It can " + strs.And(health.Serves) + "."
	}
	if len(health.Lacks) > 0 {
		said += " It can't " + strs.And(health.Lacks) + "."
	}
	return said, nil
}

// Starts a run at the peer that answers the text after it, and tells how to follow it
func (v *Verbs) started(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Name the peer, then write what it is to answer.")
	}
	started, err := v.peers.Run(c.ctx, c.from.Config, c.Words[0], c.Text(1), c.Value("key"), c.Value("session"))
	if err != nil {
		return "", err
	}
	said := fmt.Sprintf("Started the run %s of %s, under the key %s. /peers status %s %s tells how it stands.", started.Run,
		started.Target, started.Key, started.Target, started.Run)
	if started.Replayed {
		said = fmt.Sprintf("The key %s started the run %s of %s before. /peers status %s %s tells how it stands.", started.Key,
			started.Run, started.Target, started.Target, started.Run)
	}
	if !started.Durable {
		said += " The peer does not keep the run's key across a restart, so keep the id of the run rather than starting it again."
	}
	return said, nil
}

// The peer and the run the words name
func (c *call) run() (string, string, error) {
	if len(c.Words) != 2 {
		return "", "", c.Wrong("Name the peer, then the run by the id its start gave.")
	}
	return c.Words[0], c.Words[1], nil
}

// Tells how a run at the peer stands
func (v *Verbs) stood(c *call) (string, error) {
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

// A standing of a run as a person reads it: the run and its status, what it waits on, and what it answered or why it failed
func standingSaid(standing peers.Standing) string {
	lines := []string{fmt.Sprintf("%s of %s: %s", standing.Run, standing.Target, strings.ReplaceAll(standing.Status, "_", " "))}
	if standing.Waiting > 0 {
		lines = append(lines, fmt.Sprintf("It waits on %s there.", strs.Count(standing.Waiting, "approval")))
	}
	if standing.Output != "" {
		lines = append(lines, standing.Output)
	}
	if standing.Error != "" {
		lines = append(lines, strs.Full(standing.Error))
	}
	return strings.Join(lines, "\n")
}
