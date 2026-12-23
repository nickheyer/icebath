package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs implements /peers commands and RPC command execution, sanitizing all remote text with safetext.SanitizeDisplay.
type Verbs struct {
	config *config.Config
	peers  *peers.Peers
}

// From identifies the caller profile and whether chat-based key entry or mutating commands are restricted.
type From struct {
	Config        *config.Config
	Limited, Chat bool
}

// List returns configured peers for cfg along with the server's public URL.
func (v *Verbs) List(cfg *config.Config) ([]peers.Peer, string, error) {
	listed, err := v.peers.List(cfg)
	return listed, strings.TrimSpace(cfg.GetString(serverconfig.PublicURL)), err
}

// overview is the usage summary shown on invalid /peers syntax
const overview = "[list|add|set|remove|check|run|runs|status|stop|forget|help] ..."

// guide is the /peers help output
const guide = "**/peers**: connect this profile to other icebath instances.\n" +
	"\n" +
	"  `list`                            List peers, addresses and saved key status\n" +
	"  `add <name> <address> [options]`   Add a peer. --profile selects its profile, --key saves its key, --note adds a description\n" +
	"  `set <name> [options]`             Edit a peer with --address, --profile, --key or --note\n" +
	"  `remove <name>`                    Remove a peer and its key\n" +
	"  `check <peer>`                     Check connectivity and authentication\n" +
	"  `run [options] <peer> <text>`      Start a remote run in the background\n" +
	"  `runs [<peer>]`                    List the runs started on peers and how each stands\n" +
	"  `status <peer> <run>`              Show a remote run's status\n" +
	"  `stop <peer> <run>`                Stop a remote run\n" +
	"  `forget <peer> <run>`              Forget a run started on a peer\n" +
	"\n" +
	"Save a peer's key with /peers set <name> --key <key> in your icebath client, or in the profile's .env file as ICEBATH_PEER_ " +
	"followed by the peer name in uppercase and _KEY. Use /peers help <command> for syntax."

// verb defines a /peers subcommand
type verb struct {
	name    string
	aliases []string
	usage   string
	// values is a space-separated list of flags taking a value
	values string
	// raw counts positional arguments before trailing raw prompt text
	raw int
	// reads marks read-only subcommands allowed for limited chat callers
	reads bool
	run   func(c *call) (string, error)
}

// call bundles context and parsed arguments for a verb invocation
type call struct {
	ctx  context.Context
	from From
	verb verb
	slash.Given
}

// catalog returns all /peers subcommands in help order.
func (v *Verbs) catalog() []verb {
	return []verb{
		{name: "list", aliases: []string{"ls"}, usage: "list", reads: true, run: v.listed},
		{name: "add", usage: "add <name> <address> [--profile <remote-profile>] [--key <key>] [--note <text>]", values: "profile key note",
			run: v.added},
		{name: "set", usage: "set <name> [--address <address>] [--profile <remote-profile>] [--key <key>] [--note <text>]",
			values: "address profile key note", run: v.changed},
		{name: "remove", aliases: []string{"rm"}, usage: "remove <name>", run: v.removed},
		{name: "check", usage: "check <peer>[/profile]", reads: true, run: v.checked},
		{name: "run", usage: "run [--key <key>] [--session <remote-session>] <peer>[/profile] <text>", values: "key session", raw: 1,
			run: v.started},
		{name: "runs", usage: "runs [<peer>[/profile]]", reads: true, run: v.ran},
		{name: "status", usage: "status <peer>[/profile] <run>", reads: true, run: v.polled},
		{name: "stop", usage: "stop <peer>[/profile] <run>", run: v.stopped},
		{name: "forget", usage: "forget <peer>[/profile] <run>", run: v.forgot},
	}
}

// Run parses and executes the words of a /peers command, returning output, whether syntax matched, and any execution error.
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
		return "", true, fmt.Errorf("Only command admins can run /peers %s here. Allowed read-only commands: %s.",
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

// wrong formats a /peers usage error.
func wrong(usage, why string) (string, bool, error) {
	return slash.Wrong("peers", usage, why).Error(), false, nil
}

// unknown returns a usage error for an unknown /peers subcommand.
func unknown(word string) (string, bool, error) {
	return wrong(overview, fmt.Sprintf("Unknown /peers command %s. Run /peers help for a list.", strs.Typed(word)))
}

// find looks up a subcommand by name or alias.
func (v *Verbs) find(word string) (verb, bool) {
	word = strings.ToLower(word)
	for _, found := range v.catalog() {
		if found.name == word || slices.Contains(found.aliases, word) {
			return found, true
		}
	}
	return verb{}, false
}

// readers returns the names of read-only subcommands in help order.
func (v *Verbs) readers() []string {
	var names []string
	for _, found := range v.catalog() {
		if found.reads {
			names = append(names, found.name)
		}
	}
	return append(names, "help")
}

// key extracts --key unless invoked from a chat session.
func (c *call) key() (string, error) {
	if !c.Has("key") {
		return "", nil
	}
	if c.from.Chat {
		variable := "ICEBATH_PEER_<NAME>_KEY"
		if len(c.Words) > 0 {
			variable = peers.KeyVariable(strings.ToLower(c.Words[0]))
		}
		return "", errors.New("Keys cannot be passed in chat because they stay in the transcript. Save the key with /peers set <name> " +
			"--key <key> in your icebath client, or in the profile's .env file as " + variable + ".")
	}
	key := c.Value("key")
	if key == "" {
		return "", c.Wrong("--key requires an API key value.")
	}
	return key, nil
}

// listed prints configured peers and the server's public URL.
func (v *Verbs) listed(c *call) (string, error) {
	if len(c.Words) > 0 {
		return "", c.Wrong("/peers list does not accept arguments.")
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
			line += " (missing key, set " + peers.KeyVariable(peer.Name) + ")"
		}
		if peer.Note != "" {
			line += ": " + peer.Note
		}
		if needs := v.peers.Needs(c.from.Config, peer.Name); len(needs) > 0 {
			line += "\n  Used by " + strs.And(needs) + "."
		}
		lines = append(lines, line)
	}
	if reached == "" {
		lines = append(lines, "", "Other icebath instances cannot add your profiles to rooms until Public address is set in /settings server.")
	} else {
		lines = append(lines, "", "Public address for remote peers: "+reached+".")
	}
	return strings.Join(lines, "\n"), nil
}

// added adds a new peer.
// lowers refuses what, which saves a peer's key or the address its key is sent to, to a sender who may not lower a protection
// (tools.GuardOf), and holds a client run through PeersService.Command as PeersService.Save holds it.
func lowers(c *call, what string) error {
	if why := tools.GuardOf(c.ctx); why != "" {
		return errors.New(what + " saves where a peer's key is sent, so it was not run. " + why)
	}
	return server.Demand(c.ctx, server.CanLower, what)
}

func (v *Verbs) added(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Specify a peer name and server URL, such as /peers add spark http://spark.lan:7433.")
	}
	if err := lowers(c, "/peers add"); err != nil {
		return "", err
	}
	if _, err := v.peers.Peer(c.from.Config, c.Words[0]); err == nil {
		return "", fmt.Errorf("Peer %s already exists. Update it with /peers set %s.", c.Words[0], c.Words[0])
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

// kept formats confirmation text after saving a peer.
func kept(what string, peer peers.Peer) string {
	said := fmt.Sprintf("%s peer %s (%s).", what, peer.Name, peer.URL)
	if !peer.Keyed {
		said += " Save its profile key with /peers set " + peer.Name + " --key <key> in your icebath client, or add " +
			peers.KeyVariable(peer.Name) + " to the profile's .env file."
	}
	return said
}

// changed updates an existing peer.
func (v *Verbs) changed(c *call) (string, error) {
	if len(c.Words) != 1 {
		return "", c.Wrong("Specify a peer name and the options to update.")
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
		return "", c.Wrong("Specify at least one option: --address, --profile, --key, or --note.")
	}
	if err := lowers(c, "/peers set"); err != nil {
		return "", err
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
	return kept("Updated", saved), nil
}

// removed deletes a peer and its stored key.
func (v *Verbs) removed(c *call) (string, error) {
	name, err := c.One("Specify the peer to remove.")
	if err != nil {
		return "", err
	}
	if err := v.peers.Remove(c.from.Config, name); err != nil {
		return "", err
	}
	return "Removed peer " + strings.ToLower(name) + " and its key.", nil
}

// checked checks connectivity and authentication for a peer.
func (v *Verbs) checked(c *call) (string, error) {
	target, err := c.One("Specify a peer to check (optionally peer/profile).")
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
	// Sanitize remote version and profile strings.
	said := fmt.Sprintf("%s responded in %s (icebath %s, profile %s).", health.Peer, strs.Span(health.Took),
		strs.Filled(shownLine(health.Version), "unknown version"), strs.Filled(shownLine(health.Profile), "unnamed"))
	if len(health.Serves) > 0 {
		said += " It can " + strs.And(health.Serves) + "."
	}
	if len(health.Lacks) > 0 {
		said += " It can't " + strs.And(health.Lacks) + "."
	}
	return said, nil
}

// started launches a background run on a peer.
func (v *Verbs) started(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Specify a peer and prompt.")
	}
	started, err := v.peers.Run(c.ctx, c.from.Config, c.Words[0], c.Text(1), c.Value("key"), c.Value("session"))
	if err != nil {
		return "", err
	}
	// Sanitize the returned run ID.
	run := shownLine(started.Run)
	said := fmt.Sprintf("Started run %s on %s (key %s). Check status with /peers status %s %s.", run, started.Target,
		started.Key, started.Target, run)
	if started.Replayed {
		said = fmt.Sprintf("Key %s replayed run %s on %s. Check status with /peers status %s %s.", started.Key, run,
			started.Target, started.Target, run)
	}
	if !started.Durable {
		said += " This peer does not persist keys across restarts, so save the run ID instead of retrying."
	}
	return said, nil
}

// run parses the target peer and run ID arguments.
func (c *call) run() (string, string, error) {
	if len(c.Words) != 2 {
		return "", "", c.Wrong("Specify a peer and run ID.")
	}
	return c.Words[0], c.Words[1], nil
}

// polled returns the status of a remote run.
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

// ran lists the runs started on peers, newest first, those of one peer when the words name it, with how each stands.
func (v *Verbs) ran(c *call) (string, error) {
	if len(c.Words) > 1 {
		return "", c.Wrong("Name at most one peer, such as /peers runs spark.")
	}
	target := ""
	if len(c.Words) == 1 {
		target = c.Words[0]
	}
	runs, err := v.peers.Runs(c.from.Config, target)
	if err != nil {
		return "", err
	}
	if len(runs) == 0 {
		if target != "" {
			return "No run was started on " + strings.ToLower(target) + " yet. Start one with /peers run " + target + " <text>.", nil
		}
		return "No run was started on a peer yet. Start one with /peers run <peer> <text>.", nil
	}
	lines := make([]string, 0, len(runs)+2)
	for _, run := range runs {
		status := strings.ReplaceAll(shownLine(run.Standing.Status), "_", " ")
		if status == "" {
			status = "not read yet"
		}
		line := fmt.Sprintf("• %s on %s: %s, started %s. %s", shownLine(run.Run), run.Target, status,
			run.Started.Local().Format("2006-01-02 15:04"), strs.Sentence(strs.Clip(shownLine(run.Text), 80)))
		if run.Standing.Waiting > 0 {
			line += " Waiting on " + strs.Count(run.Standing.Waiting, "approval") + "."
		}
		if run.Problem != "" {
			line += " Last read failed: " + strs.Sentence(shownLine(run.Problem))
		}
		lines = append(lines, line)
	}
	return strings.Join(append(lines, "", "/peers status <peer> <run> reads a run again, and /peers forget <peer> <run> forgets one."),
		"\n"), nil
}

// forgot forgets a run started on a peer.
func (v *Verbs) forgot(c *call) (string, error) {
	target, run, err := c.run()
	if err != nil {
		return "", err
	}
	forgot, err := v.peers.Forget(c.from.Config, target, run)
	if err != nil {
		return "", err
	}
	if !forgot {
		return "", fmt.Errorf("No run %s was started on %s from this profile. /peers runs lists the runs it keeps.", shownLine(run), target)
	}
	return "Forgot run " + shownLine(run) + " on " + target + ". It goes on on the peer.", nil
}

// stopped cancels a remote run and returns its updated status.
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

// standingSaid formats a remote run status with sanitized output and error text.
func standingSaid(standing peers.Standing) string {
	status := strings.ReplaceAll(shownLine(standing.Status), "_", " ")
	lines := []string{fmt.Sprintf("%s on %s: %s", shownLine(standing.Run), standing.Target, status)}
	if standing.Waiting > 0 {
		lines = append(lines, fmt.Sprintf("Waiting on %s.", strs.Count(standing.Waiting, "approval")))
	}
	if output := safetext.SanitizeDisplay(standing.Output); output != "" {
		lines = append(lines, output)
	}
	if failure := safetext.SanitizeDisplay(standing.Error); failure != "" {
		lines = append(lines, strs.Full(failure))
	}
	return strings.Join(lines, "\n")
}

// shownLine sanitizes remote text into a single display-safe line.
func shownLine(text string) string {
	return strs.Line(safetext.SanitizeDisplay(text))
}
