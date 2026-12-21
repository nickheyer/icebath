package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// usage is the /memory argument syntax summary.
const usage = "[pending|approve <id|all>|reject <id|all>|approval on|off|status|services|setup <service|off> [setting=value...]|" +
	"reset [all|notes|user] [confirm]]"

// guide is the /memory help text shown to users.
const guide = "/memory lists pending changes to the agent's notes. Changes that need approval wait here when no one can approve them immediately, such as during scheduled jobs or reviews.\n" +
	"Use /memory approve <id> to apply a change or /memory reject <id> to discard it. Use all instead of an ID to handle every pending change.\n" +
	"/memory approval on or off enables or disables approval for changes to notes.\n" +
	"/memory status shows the built-in notes, the memory tool, and the memory service. /memory services lists the services, and " +
	"/memory setup <service> chooses one, with optional setting=value pairs; /memory setup off uses the built-in notes only.\n" +
	"/memory reset [all|notes|user] shows what would be erased, and adding confirm erases it."

type commands struct {
	memory *memory.Memory
}

func Register(registry *slash.Slash, m *memory.Memory) {
	registry.Register(commands{memory: m})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "memory", UiAction: slash.OpenView("memory"), Usage: usage, Help: "Review pending changes to the agent's notes",
		Run: c.pending}, c.journeyCommand()}
}

// pending handles the /memory slash command for reviewing and acting on staged note writes.
func (c commands) pending(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.answer(ctx, call))
}

func (c commands) answer(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	if len(words) > 0 && slash.Helping(words[0].Text) || slash.Asked(words, 0) {
		return guide, nil
	}
	if call.Config == nil {
		return "", errors.New("/memory needs a session.")
	}
	cfg := call.Config
	verb := ""
	if len(words) > 0 {
		verb, words = strings.ToLower(words[0].Text), words[1:]
	}
	given, err := slash.Parse("memory", verb, usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return "", err
	}
	if err := floor(ctx, call, verb, given); err != nil {
		return "", err
	}
	switch verb {
	case "", "pending":
		return listed(cfg)
	case "approve", "apply":
		id, err := given.One("Provide a change ID or 'all'.")
		if err != nil {
			return "", err
		}
		return c.approved(ctx, cfg, id)
	case "reject", "deny", "drop":
		id, err := given.One("Provide a change ID or 'all'.")
		if err != nil {
			return "", err
		}
		return c.refused(ctx, cfg, id)
	case "approval", "mode":
		return approval(ctx, cfg, given)
	case "status":
		return c.status(ctx, cfg), nil
	case "services", "providers":
		return c.services(ctx, cfg), nil
	case "setup", "use":
		return c.setup(ctx, cfg, given)
	case "reset", "erase":
		return c.reset(ctx, cfg, given)
	}
	return "", slash.Wrong("memory", usage, fmt.Sprintf("Unknown /memory subcommand %s. ", strs.Typed(verb))+guide)
}

// floor refuses every /memory change to a sender whose chat app limits their commands. Choosing a memory service (which can install
// its program and saves its keys) and erasing notes run only in icebath itself, never from a chat app, and choosing a service needs a
// caller that may lower a protection, as MemoryService.Setup and a write of the same settings through ConfigService.Set do.
func floor(ctx context.Context, call *slash.Call, verb string, given slash.Given) error {
	reads := map[string]bool{"": true, "pending": true, "status": true, "services": true, "providers": true}
	switch verb {
	case "approval", "mode", "setup", "use":
		reads[verb] = len(given.Words) == 0
	case "reset", "erase":
		reads[verb] = !confirms(given.Words)
	}
	if reads[verb] {
		return nil
	}
	if call.Commands != nil {
		return fmt.Errorf("Only command admins can run /memory %s here.", verb)
	}
	switch {
	case (verb == "setup" || verb == "use") && !tools.Local(call.Platform):
		return errors.New("/memory setup can install programs and saves keys, so it runs only in icebath itself, not from a chat app.")
	case (verb == "setup" || verb == "use") && tools.GuardOf(ctx) != "":
		return errors.New("/memory setup can install programs and saves keys, so it was not run. " + tools.GuardOf(ctx))
	case (verb == "reset" || verb == "erase") && !tools.Local(call.Platform):
		return errors.New("/memory reset erases notes for good, so it runs only in icebath itself, not from a chat app.")
	}
	return nil
}

// confirms reports whether the last word confirms a destructive command.
func confirms(words []string) bool {
	return len(words) > 0 && strings.EqualFold(words[len(words)-1], "confirm")
}

// state summarizes whether memory.write_approval is enabled.
func state(cfg *config.Config) string {
	if memoryconfig.Approval(cfg) {
		return "Note changes require approval first (memory.write_approval is on)."
	}
	return "Note changes apply without asking (memory.write_approval is off). Previously staged changes remain pending until resolved."
}

// origin returns the user-facing origin label for a staged write.
func origin(name string) string {
	if name == memory.OriginReview {
		return "a review"
	}
	return "the agent"
}

// listed formats pending writes oldest first with IDs, summaries, origins, and relative timestamps.
func listed(cfg *config.Config) (string, error) {
	queue := memory.PendingOf(cfg)
	writes, err := queue.List()
	if err != nil {
		return "", err
	}
	if err := queue.Look(); err != nil {
		log.Debug().Err(err).Msg("memory: failed to record pending approval view timestamp")
	}
	lines := []string{state(cfg), ""}
	if len(writes) == 0 {
		return strings.Join(append(lines, "No note changes are awaiting approval."), "\n"), nil
	}
	lines = append(lines, fmt.Sprintf("**%s pending:**", strs.Count(len(writes), "change")))
	for _, w := range writes {
		lines = append(lines, fmt.Sprintf("- `%s` %s (%s, %s)", w.ID, w.Summary(), origin(w.Origin), strs.Relative(w.Created)))
	}
	return strings.Join(append(lines, "", "/memory approve <id> applies a change, /memory reject <id> drops it."), "\n"), nil
}

// approved applies the staged change for id, or all staged changes in order.
// Changes that fail validation remain pending with an explanation.
func (c commands) approved(ctx context.Context, cfg *config.Config, id string) (string, error) {
	ids := []string{id}
	if strings.EqualFold(id, "all") {
		writes, err := memory.PendingOf(cfg).List()
		if err != nil {
			return "", err
		}
		if len(writes) == 0 {
			return "No note changes are awaiting approval.", nil
		}
		ids = ids[:0]
		for _, w := range writes {
			ids = append(ids, w.ID)
		}
	}
	var said []string
	for _, one := range ids {
		result, err := c.memory.Approve(ctx, cfg, one)
		switch {
		case errors.Is(err, memory.ErrOff):
			said = append(said, one+": writes to that file are disabled, so the change remains pending. Enable them first.")
		case err != nil && len(ids) == 1:
			return "", err
		case err != nil:
			said = append(said, one+": "+strs.Full(err.Error()))
		case !result.OK():
			said = append(said, one+": "+waits(result))
		default:
			said = append(said, "Applied "+one+".")
		}
	}
	return items(said), nil
}

// items returns a single line unchanged and joins several lines into a Markdown list, so the chat puts each on a separate line.
func items(lines []string) string {
	if len(lines) < 2 {
		return strings.Join(lines, "")
	}
	return "- " + strings.Join(lines, "\n- ")
}

// waits explains why a pending write could not be applied and remains queued.
func waits(result memory.Result) string {
	switch result.Problem {
	case memory.Full:
		return "Applying it would put the file at " + strs.Thousands(result.Used) + " of " + strs.Thousands(result.Limit) +
			" characters. Make room first, then approve it again."
	case memory.Flagged:
		return prompt.Refusal([]string{result.Detail}) + " Notes are injected into every prompt, so it remains pending."
	case memory.Unreadable:
		return "The file could not be read, so it remains pending. Verify it is readable plain text."
	}
	return "The entry has changed since this edit was proposed, so the edit is still pending. Drop it, or ask the agent again."
}

// refused discards the pending change for id, or all pending changes.
func (c commands) refused(ctx context.Context, cfg *config.Config, id string) (string, error) {
	if !strings.EqualFold(id, "all") {
		if err := c.memory.Reject(ctx, cfg, id); err != nil {
			return "", err
		}
		return "Dropped " + id + ". Nothing was written.", nil
	}
	writes, err := memory.PendingOf(cfg).List()
	if err != nil {
		return "", err
	}
	n := 0
	for _, w := range writes {
		if c.memory.Reject(ctx, cfg, w.ID) == nil {
			n++
		}
	}
	return "Dropped " + strs.Count(n, "change") + " to the agent's notes. Nothing was written.", nil
}

// approval turns approval for note changes on or off, or reports the current approval state
func approval(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	if len(given.Words) == 0 {
		return state(cfg) + "\nSet it with /memory approval on or off.", nil
	}
	word, err := given.One("Say on or off.")
	if err != nil {
		return "", err
	}
	on, known := map[string]bool{"on": true, "true": true, "yes": true, "off": false, "false": false, "no": false}[strings.ToLower(word)]
	if !known {
		return "", given.Wrong("Say on or off.")
	}
	// Disabling approval lets the agent edit profile notes automatically for all users, so senders restricted by
	// tools.GuardOf cannot disable it. Re-enabling approval is always allowed.
	if why := tools.GuardOf(ctx); !on && why != "" {
		return "", errors.New(why)
	}
	if err := cfg.Change(memoryconfig.WriteApproval, on); err != nil {
		return "", fmt.Errorf("Failed to update the note approval setting: %s", strs.Sentence(err.Error()))
	}
	return state(cfg), nil
}

// on names an enabled state.
func on(enabled bool) string {
	if enabled {
		return "on"
	}
	return "off"
}

// status describes the built-in notes, the memory tool, and the memory service with what it still needs.
func (c commands) status(ctx context.Context, cfg *config.Config) string {
	own := c.memory.Own(cfg)
	store := c.memory.StoreOf(own)
	lines := []string{"**Memory**",
		"- " + memory.Title(memory.Notes) + ": " + on(store.Enabled(memory.Notes)),
		"- " + memory.Title(memory.User) + ": " + on(store.Enabled(memory.User)),
		"- Memory tool: " + on(c.memory.ToolOffered(own))}
	if memory.Hosted(own) {
		return strings.Join(append(lines, "", memory.HostedRefusal+" Its memory lives on its hosted sandbox."), "\n")
	}
	name := own.GetString(memoryconfig.Service)
	if name == "" {
		return strings.Join(append(lines, "- Service: none, built-in notes only", "", "/memory services lists the services you can add."), "\n")
	}
	kind, known := c.memory.KindOf(own, name)
	if !known {
		return strings.Join(append(lines, "- Service: "+name+" (not available)", "", c.memory.Unknown(ctx, own, name)), "\n")
	}
	lines = append(lines, "- Service: "+cmp.Or(kind.Title, kind.Name))
	if !c.memory.ProgramReady(kind) {
		lines = append(lines, "  - Program: "+kind.Program+" is not installed. /memory setup "+kind.Name+" installs it.")
	}
	lacks := ""
	if kind.Lacks != nil {
		lacks = kind.Lacks(own)
	}
	if lacks == "" {
		lines = append(lines, "  - Status: ready")
	} else {
		lines = append(lines, "  - Status: not ready. "+strs.Sentence(lacks))
	}
	for _, key := range kind.Settings {
		_, setting, ok := own.Setting(key)
		if !ok {
			continue
		}
		value := strings.TrimSpace(own.GetString(key))
		switch {
		case value == "":
			lines = append(lines, "  - "+cmp.Or(setting.Title, key)+" (`"+key+"`): not set")
		case setting.Secret:
			lines = append(lines, "  - "+cmp.Or(setting.Title, key)+": set")
		default:
			lines = append(lines, "  - "+cmp.Or(setting.Title, key)+": "+value)
		}
	}
	if lacks != "" && kind.Site != "" {
		lines = append(lines, "", "Get an account or key at "+kind.Site+".")
	}
	return strings.Join(lines, "\n")
}

// services lists the memory services this profile can use, marking the active one, then installable ones.
func (c commands) services(ctx context.Context, cfg *config.Config) string {
	own := c.memory.Own(cfg)
	active := own.GetString(memoryconfig.Service)
	lines := []string{"**Memory services**"}
	for _, kind := range c.memory.Of(own) {
		line := "- `" + kind.Name + "` " + cmp.Or(kind.Title, kind.Name) + " (" + memory.Hint(own, kind) + ")"
		if kind.Name == active {
			line += ", active"
		}
		lines = append(lines, line)
	}
	if len(lines) == 1 {
		lines = append(lines, "No memory services are available. The built-in notes work without one.")
	}
	if offers := c.memory.Offers(ctx, own); len(offers) > 0 {
		lines = append(lines, "", "**Installable**")
		for _, offer := range offers {
			line := "- " + cmp.Or(offer.Title, offer.Name) + ": " + offer.Install
			if offer.Off {
				line = "- " + cmp.Or(offer.Title, offer.Name) + ": installed but turned off. " + offer.Install + " turns it on."
			}
			lines = append(lines, line)
		}
	}
	return strings.Join(append(lines, "", "/memory setup <service> chooses one. /memory setup off uses the built-in notes only."), "\n")
}

// setup chooses a memory service, saving any setting=value pairs given after its name.
func (c commands) setup(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	if len(given.Words) == 0 {
		return c.services(ctx, cfg), nil
	}
	name := given.Words[0]
	if strings.EqualFold(name, "off") || strings.EqualFold(name, "none") {
		name = ""
	}
	values := map[string]string{}
	for _, pair := range given.Words[1:] {
		key, value, ok := strings.Cut(pair, "=")
		if !ok || strings.TrimSpace(key) == "" {
			return "", given.Wrong("Give settings as setting=value.")
		}
		values[strings.TrimSpace(key)] = value
	}
	chosen, err := c.memory.Choose(ctx, cfg, name, values)
	if errors.Is(err, memory.ErrNoService) {
		return "", errors.New(c.memory.Unknown(ctx, cfg, name))
	}
	if err != nil {
		return "", err
	}
	return memory.ChosenSaid(chosen), nil
}

// reset previews which note files would be erased, or erases them once confirmed.
func (c commands) reset(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	words := given.Words
	confirmed := confirms(words)
	if confirmed {
		words = words[:len(words)-1]
	}
	if len(words) > 1 {
		return "", given.Wrong("Say all, notes, or user, then confirm.")
	}
	word := strings.Join(words, "")
	targets, err := memory.ResetTargets(word)
	if err != nil {
		return "", err
	}
	erased, err := c.memory.Reset(ctx, cfg, targets, !confirmed)
	if err != nil {
		return "", err
	}
	said := memory.ResetSaid(erased, !confirmed)
	if confirmed || len(erased) == 0 {
		return said, nil
	}
	return said + "\n\n/memory reset " + cmp.Or(word, "all") + " confirm erases them.", nil
}
