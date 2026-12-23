package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	webhooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// VerbsUsage is the syntax of /webhooks.
const VerbsUsage = "[@profile] [list|show <name>|add <name> [key=value...]|edit <name> key=value...|enable <name>|disable <name>|" +
	"test <name> [event] [json]|events [<name>]|sign <name>|rotate <name>|renew <name>|remove <name>]"

// keysUsage names the keys add and edit take.
const keysUsage = "Keys: name, description, kind, events, prompt, deliver, deliver_only, mirror, skills, writable, cron_job, script, " +
	"filters, coalesce_key, coalesce_window, coalesce_max_wait, toolsets, unsigned, scheme, resources, changes, resource_data, disabled, " +
	"and secret for add. Lists are comma-separated, switches take yes or no, and toolsets takes names, none or default. An empty value " +
	"clears a key, such as events=."

// hookKeys lists the key=value options add and edit take, each naming the Hook field it sets.
var hookKeys = []string{"name", "description", "kind", "events", "prompt", "deliver", "deliver_only", "mirror", "skills", "writable",
	"cron_job", "script", "filters", "coalesce_key", "coalesce_window", "coalesce_max_wait", "toolsets", "unsigned", "scheme", "resources",
	"changes", "resource_data", "disabled", "secret"}

// readVerbs are the verbs that change nothing, the only ones a caller whose chat app restricts its commands may run.
var readVerbs = []string{"list", "show", "events", "sign"}

// eventsShown caps the deliveries /webhooks events lists.
const eventsShown = 20

// Verbs runs the /webhooks words of line for cfg's profile through the WebhooksService methods and returns what they say. With reading
// set, only the verbs that change nothing run. A secret is shown whole only with reveal set, since a chat keeps what it is told.
func (s *Service) Verbs(ctx context.Context, cfg *config.Config, line string, reading, reveal bool) (string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	verb := "list"
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
	}
	if reading && !slices.Contains(readVerbs, verb) {
		return "", fmt.Errorf("This chat may only read webhooks, so /webhooks %s was refused. Use %s.", strs.Typed(verb), strs.Or(readVerbs))
	}
	v := verbs{srv: service{hooks: s}, cfg: cfg, reveal: reveal}
	name := ""
	if len(words) > 1 {
		name = normalName(words[1].Text)
	}
	needs := func(usage string) error {
		if name == "" {
			return fmt.Errorf("Usage: /webhooks %s.", usage)
		}
		return nil
	}
	switch verb {
	case "list":
		return v.list(ctx)
	case "events":
		return v.events(ctx, name)
	case "show", "sign", "enable", "disable", "rotate", "renew", "remove", "rm", "delete":
		if err := needs(verb + " <name>"); err != nil {
			return "", err
		}
	case "add", "create":
		if err := needs("add <name> [key=value...]. " + keysUsage); err != nil {
			return "", err
		}
		return v.add(ctx, name, words[2:])
	case "edit":
		if err := needs("edit <name> key=value.... " + keysUsage); err != nil {
			return "", err
		}
		if len(words) < 3 {
			return "", errors.New("Usage: /webhooks edit <name> key=value.... " + keysUsage)
		}
		return v.edit(ctx, name, words[2:])
	case "test":
		if err := needs("test <name> [event] [json]"); err != nil {
			return "", err
		}
		return v.test(ctx, name, strings.TrimSpace(line[words[1].End:]))
	default:
		return "", fmt.Errorf("Unknown verb %s. Usage: /webhooks %s", strs.Typed(verb), VerbsUsage)
	}
	switch verb {
	case "show":
		return v.show(ctx, name)
	case "sign":
		return v.sign(ctx, name)
	case "enable", "disable":
		return v.turn(ctx, name, verb == "disable")
	case "rotate":
		return v.rotate(ctx, name)
	case "renew":
		return v.renew(ctx, name)
	}
	return v.remove(ctx, name)
}

// verbs runs the /webhooks verbs for one profile.
type verbs struct {
	srv    service
	cfg    *config.Config
	reveal bool
}

// listing returns the List answer of the profile.
func (v verbs) listing(ctx context.Context) (*webhooksv1.ListResponse, error) {
	return v.srv.List(ctx, &webhooksv1.ListRequest{Profile: v.cfg.Profile()})
}

// find returns the webhook named name as List reports it.
func (v verbs) find(ctx context.Context, name string) (*webhooksv1.Hook, *webhooksv1.ListResponse, error) {
	listed, err := v.listing(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, hook := range listed.GetHooks() {
		if hook.GetName() == name {
			return hook, listed, nil
		}
	}
	return nil, listed, fmt.Errorf("Webhook %s was not found. Run /webhooks list to see the profile's webhooks.", name)
}

// list formats the profile's webhooks, one line each, with the listener's state.
func (v verbs) list(ctx context.Context) (string, error) {
	listed, err := v.listing(ctx)
	if err != nil {
		return "", err
	}
	lines := []string{listenerLine(listed.GetListener()), ""}
	if len(listed.GetHooks()) == 0 {
		return strings.Join(append(lines, "This profile has no webhook. Add one with /webhooks add <name>."), "\n"), nil
	}
	lines = append(lines, strs.Count(len(listed.GetHooks()), "webhook")+":")
	for _, hook := range listed.GetHooks() {
		lines = append(lines, "  "+hookLine(hook))
	}
	return strings.Join(append(lines, "", "/webhooks show <name> tells everything about one."), "\n"), nil
}

// listenerLine describes the shared listener in one sentence.
func listenerLine(listener *webhooksv1.Listener) string {
	switch {
	case !listener.GetEnabled():
		return "The listener is off, so no event arrives. Turn on Receive under Webhooks, Listener in /settings."
	case !listener.GetListening():
		return strs.Filled(strs.Full(listener.GetProblem()), "No icebath process is listening for events yet.")
	case !listener.GetServed():
		return "The listener runs at " + listener.GetAddress() + ", but no icebath process serves this profile's events."
	}
	return "Listening at " + listener.GetAddress() + "."
}

// hookLine sums up a webhook on one line.
func hookLine(hook *webhooksv1.Hook) string {
	state := "on"
	if hook.GetDisabled() {
		state = "off"
	}
	line := hook.GetName() + " (" + state + ", " + hook.GetKind() + "): " + strs.Filled(strings.Join(hook.GetEvents(), ", "), "every event") +
		", to " + hook.GetDeliverShown()
	if hook.GetProblem() != "" {
		line += ". Problem: " + strs.Line(hook.GetProblem())
	}
	return line
}

// show formats everything about one webhook.
func (v verbs) show(ctx context.Context, name string) (string, error) {
	hook, listed, err := v.find(ctx, name)
	if err != nil {
		return "", err
	}
	lines := []string{"Webhook " + hook.GetName() + ":"}
	add := func(label, value string) {
		if value != "" {
			lines = append(lines, "  "+label+": "+value)
		}
	}
	yes := func(on bool) string {
		if on {
			return "yes"
		}
		return ""
	}
	state := "on"
	if hook.GetDisabled() {
		state = "off, events are refused"
	}
	add("State", state)
	add("About", hook.GetDescription())
	add("Kind", kindTitle(listed, hook.GetKind()))
	add("URL", hook.GetUrl())
	add("Events", strs.Filled(strings.Join(hook.GetEvents(), ", "), "every event type"))
	add("Prompt", strs.Line(hook.GetPrompt()))
	add("Delivers to", hook.GetDeliverShown())
	add("Deliver", hook.GetDeliver())
	add("Delivers without the agent", yes(hook.GetDeliverOnly()))
	add("Mirrors into the chat", yes(hook.GetMirror()))
	add("Scheduled job", strs.Filled(hook.GetCronTitle(), hook.GetCronJob()))
	add("Script", hook.GetScript())
	add("Filters", hook.GetFilters())
	if key := hook.GetCoalesceKey(); key != "" {
		add("Groups by", fmt.Sprintf("%s, %ds quiet, %ds at most", key, hook.GetCoalesceWindow(), hook.GetCoalesceMaxWait()))
	}
	add("Skills", strings.Join(hook.GetSkills(), ", "))
	if hook.GetRestricted() {
		add("Toolsets", strs.Filled(strings.Join(hook.GetToolsets(), ", "), "none"))
	}
	add("Writable folders", strings.Join(hook.GetWritable(), ", "))
	switch {
	case hook.GetUnsigned():
		add("Signature", "none, events from this computer only")
	default:
		add("Signature", hook.GetScheme())
	}
	add("Resources", strings.Join(hook.GetResources(), ", "))
	add("Changes", strings.Join(hook.GetChanges(), ", "))
	add("Resource data", yes(hook.GetResourceData()))
	if until := hook.GetPreviousUntil(); until != nil {
		add("Previous secret", "accepted until "+until.AsTime().Local().Format(time.DateTime))
	}
	add("Made by the agent", yes(hook.GetAgent() != ""))
	if hook.GetDeclared() {
		add("Declared", "in settings at "+hook.GetSetting())
	}
	add("Managed", hook.GetManaged())
	add("Problem", hook.GetProblem())
	if hook.GetCreated() != nil {
		add("Created", hook.GetCreated().AsTime().Local().Format(time.DateTime))
	}
	for _, detail := range hook.GetDetails() {
		lines = append(lines, "  "+detail)
	}
	return strings.Join(lines, "\n"), nil
}

// kindTitle returns the title of the webhook kind named name.
func kindTitle(listed *webhooksv1.ListResponse, name string) string {
	for _, kind := range listed.GetKinds() {
		if kind.GetName() == name {
			return kind.GetTitle()
		}
	}
	return name
}

// add creates the webhook named name from key=value words.
func (v verbs) add(ctx context.Context, name string, words []strs.Word) (string, error) {
	options, err := hookOptions(words)
	if err != nil {
		return "", err
	}
	if options["name"] != nil {
		return "", errors.New("Give the name of a new webhook first, such as /webhooks add deploys events=push.")
	}
	hook := &webhooksv1.Hook{Name: name}
	if err := fillHook(hook, options); err != nil {
		return "", err
	}
	if err := guarded(ctx, &webhooksv1.Hook{}, hook); err != nil {
		return "", err
	}
	secret := ""
	if given := options["secret"]; given != nil {
		secret = strings.TrimSpace(*given)
	}
	saved, err := v.srv.Save(ctx, &webhooksv1.SaveRequest{Profile: v.cfg.Profile(), Hook: hook, Secret: secret})
	if err != nil {
		return "", err
	}
	made := saved.GetHook()
	lines := []string{"Created webhook " + made.GetName() + ": " + hookLine(made) + ".", "URL: " + made.GetUrl()}
	return strings.Join(append(lines, v.secretLines(saved.GetSecret(), made)...), "\n"), nil
}

// secretLines tells a secret issued once, whole with reveal set and masked otherwise, and how a sender signs with it.
func (v verbs) secretLines(secret string, hook *webhooksv1.Hook) []string {
	var lines []string
	switch {
	case secret == "":
	case v.reveal:
		lines = append(lines, "Secret, shown this once: "+secret)
	default:
		lines = append(lines, "Secret: "+masked(secret)+". It is kept in "+File(v.cfg)+", which only this computer reads, so it is "+
			"not shown in a chat.")
	}
	if len(hook.GetSender()) > 0 {
		lines = append(lines, "", "How a sender signs its events:")
		for _, line := range hook.GetSender() {
			lines = append(lines, "  "+line)
		}
	}
	return lines
}

// masked shows the first and last characters of a secret, enough to recognize it without revealing it.
func masked(secret string) string {
	if len(secret) < 12 {
		return "****"
	}
	return secret[:4] + "..." + secret[len(secret)-4:]
}

// edit changes the webhook named name with key=value words.
func (v verbs) edit(ctx context.Context, name string, words []strs.Word) (string, error) {
	options, err := hookOptions(words)
	if err != nil {
		return "", err
	}
	if options["secret"] != nil {
		return "", fmt.Errorf("A webhook keeps its secret on edit. Run /webhooks rotate %s for a new one.", name)
	}
	return v.change(ctx, name, func(hook *webhooksv1.Hook) error { return fillHook(hook, options) })
}

// turn turns the webhook named name off or back on.
func (v verbs) turn(ctx context.Context, name string, off bool) (string, error) {
	return v.change(ctx, name, func(hook *webhooksv1.Hook) error {
		hook.Disabled = off
		return nil
	})
}

// change saves the webhook named name as change leaves the copy List reports, carrying its revision, so a change made meanwhile is
// never overwritten.
func (v verbs) change(ctx context.Context, name string, change func(hook *webhooksv1.Hook) error) (string, error) {
	found, _, err := v.find(ctx, name)
	if err != nil {
		return "", err
	}
	hook := proto.CloneOf(found)
	if err := change(hook); err != nil {
		return "", err
	}
	if err := guarded(ctx, found, hook); err != nil {
		return "", err
	}
	saved, err := v.srv.Save(ctx, &webhooksv1.SaveRequest{Profile: v.cfg.Profile(), Original: found.GetName(), Hook: hook,
		Revision: found.GetRevision()})
	if err != nil {
		return "", err
	}
	return "Updated webhook " + saved.GetHook().GetName() + ": " + hookLine(saved.GetHook()) + ".", nil
}

// test sends a test event to the webhook named name. rest is what follows the name: an optional event type, then an optional JSON
// payload.
func (v verbs) test(ctx context.Context, name, rest string) (string, error) {
	event, payload := "", rest
	if rest != "" && !strings.HasPrefix(rest, "{") && !strings.HasPrefix(rest, "[") {
		event, payload, _ = strings.Cut(rest, " ")
		payload = strings.TrimSpace(payload)
	}
	tested, err := v.srv.Test(ctx, &webhooksv1.TestRequest{Profile: v.cfg.Profile(), Name: name, Event: event, Payload: payload})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("The test event got HTTP %d: %s %s", tested.GetStatus(), tested.GetAnswer(), tested.GetNote()), nil
}

// events lists the newest deliveries of the webhook named name, or of every webhook when name is empty.
func (v verbs) events(ctx context.Context, name string) (string, error) {
	listed, err := v.srv.Deliveries(ctx, &webhooksv1.DeliveriesRequest{Profile: v.cfg.Profile(), Name: name})
	if err != nil {
		return "", err
	}
	if len(listed.GetDeliveries()) == 0 {
		if name != "" {
			return "Webhook " + name + " has received no event yet.", nil
		}
		return "No webhook has received an event yet.", nil
	}
	shown := listed.GetDeliveries()[:min(len(listed.GetDeliveries()), eventsShown)]
	lines := []string{"Newest events first:"}
	for _, d := range shown {
		line := "  " + d.GetAt().AsTime().Local().Format(time.DateTime) + "  " + d.GetHook() + "  " + strs.Filled(d.GetEvent(), "event") +
			": " + d.GetStatus()
		if d.GetReason() != "" {
			line += ", " + strs.Line(d.GetReason())
		}
		if d.GetRun() != "" {
			line += " (run " + d.GetRun() + ")"
		}
		lines = append(lines, line)
	}
	if more := len(listed.GetDeliveries()) - len(shown); more > 0 {
		lines = append(lines, "  and "+strs.Count(more, "older event"))
	}
	return strings.Join(lines, "\n"), nil
}

// sign tells how a sender signs events for the webhook named name.
func (v verbs) sign(ctx context.Context, name string) (string, error) {
	hook, listed, err := v.find(ctx, name)
	if err != nil {
		return "", err
	}
	switch {
	case hook.GetUnsigned():
		return "Webhook " + name + " accepts unsigned events from this computer only, so a sender signs nothing.", nil
	case len(hook.GetSender()) == 0:
		return "icebath signs the events of " + kindTitle(listed, hook.GetKind()) + " webhooks itself, so no sender signs them.", nil
	}
	lines := []string{"How a sender signs events for " + name + ", with the webhook's secret:"}
	for _, line := range hook.GetSender() {
		lines = append(lines, "  "+line)
	}
	return strings.Join(lines, "\n"), nil
}

// rotate gives the webhook named name a new secret.
func (v verbs) rotate(ctx context.Context, name string) (string, error) {
	rotated, err := v.srv.Rotate(ctx, &webhooksv1.NameRequest{Profile: v.cfg.Profile(), Name: name})
	if err != nil {
		return "", err
	}
	lines := []string{"Rotated the secret of " + name + "."}
	if until := rotated.GetHook().GetPreviousUntil(); until != nil {
		lines[0] += " The previous secret is accepted until " + until.AsTime().Local().Format(time.DateTime) + "."
	}
	return strings.Join(append(lines, v.secretLines(rotated.GetSecret(), rotated.GetHook())...), "\n"), nil
}

// renew refreshes the external subscriptions of the webhook named name.
func (v verbs) renew(ctx context.Context, name string) (string, error) {
	renewed, err := v.srv.Renew(ctx, &webhooksv1.NameRequest{Profile: v.cfg.Profile(), Name: name})
	if err != nil {
		return "", err
	}
	return renewed.GetSaid(), nil
}

// remove deletes the webhook named name.
func (v verbs) remove(ctx context.Context, name string) (string, error) {
	if _, err := v.srv.Remove(ctx, &webhooksv1.NameRequest{Profile: v.cfg.Profile(), Name: name}); err != nil {
		return "", err
	}
	return "Removed webhook " + name + ".", nil
}

// hookOptions reads key=value words, refusing unknown keys and words that are not key=value.
func hookOptions(words []strs.Word) (map[string]*string, error) {
	options := map[string]*string{}
	for _, word := range words {
		key, value, found := strings.Cut(word.Text, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		if !found {
			return nil, fmt.Errorf("%s is not a key=value pair. %s", strs.Typed(word.Text), keysUsage)
		}
		if !slices.Contains(hookKeys, key) {
			return nil, fmt.Errorf("Unknown key %s. %s", strs.Typed(key), keysUsage)
		}
		options[key] = &value
	}
	return options, nil
}

// fillHook sets the fields of hook that options name.
func fillHook(hook *webhooksv1.Hook, options map[string]*string) error {
	for key, value := range options {
		text := strings.TrimSpace(*value)
		switch key {
		case "name":
			hook.Name = normalName(text)
		case "description":
			hook.Description = text
		case "kind":
			hook.Kind = strings.ToLower(text)
		case "events":
			hook.Events = commaList(text)
		case "prompt":
			hook.Prompt = text
		case "deliver":
			hook.Deliver = text
		case "skills":
			hook.Skills = commaList(text)
		case "writable":
			hook.Writable = commaList(text)
		case "cron_job":
			hook.CronJob = text
		case "script":
			hook.Script = text
		case "filters":
			hook.Filters = text
		case "coalesce_key":
			hook.CoalesceKey = text
		case "scheme":
			hook.Scheme = strings.ToLower(text)
		case "resources":
			hook.Resources = commaList(text)
		case "changes":
			hook.Changes = commaList(text)
		case "toolsets":
			switch strings.ToLower(text) {
			case "", "default":
				hook.Toolsets, hook.Restricted = nil, false
			case "none":
				hook.Toolsets, hook.Restricted = nil, true
			default:
				hook.Toolsets, hook.Restricted = commaList(text), true
			}
		case "coalesce_window", "coalesce_max_wait":
			seconds := 0
			if text != "" {
				n, err := strconv.Atoi(text)
				if err != nil || n < 0 {
					return fmt.Errorf("%s must be a whole number of seconds, such as 30.", key)
				}
				seconds = n
			}
			if key == "coalesce_window" {
				hook.CoalesceWindow = int32(seconds)
			} else {
				hook.CoalesceMaxWait = int32(seconds)
			}
		case "deliver_only", "mirror", "unsigned", "resource_data", "disabled":
			on, err := switched(key, text)
			if err != nil {
				return err
			}
			switch key {
			case "deliver_only":
				hook.DeliverOnly = on
			case "mirror":
				hook.Mirror = on
			case "unsigned":
				hook.Unsigned = on
			case "resource_data":
				hook.ResourceData = on
			case "disabled":
				hook.Disabled = on
			}
		}
	}
	return nil
}

// commaList splits a comma-separated list, dropping blanks.
func commaList(text string) []string {
	var out []string
	for _, item := range strings.Split(text, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// switched reads an on or off value, where an empty value is on.
func switched(key, text string) (bool, error) {
	switch strings.ToLower(text) {
	case "", "yes", "on", "true", "1":
		return true, nil
	case "no", "off", "false", "0":
		return false, nil
	}
	return false, fmt.Errorf("%s must be yes or no.", key)
}

// guarded refuses a change from a sender who may not lower a protection (tools.GuardOf): a webhook that accepts unsigned events, another
// folder its runs write without asking, and any change to what a webhook with such folders runs.
func guarded(ctx context.Context, before, after *webhooksv1.Hook) error {
	why := tools.GuardOf(ctx)
	if why == "" {
		return nil
	}
	switch {
	case after.GetUnsigned() && !before.GetUnsigned():
		return fmt.Errorf("Webhook %s would accept unsigned events, so it cannot be changed from here. %s", after.GetName(), why)
	case slices.ContainsFunc(after.GetWritable(), func(folder string) bool { return !slices.Contains(before.GetWritable(), folder) }):
		return fmt.Errorf("Webhook %s would write to another folder without approval, so it cannot be changed from here. %s",
			after.GetName(), why)
	case len(before.GetWritable()) > 0 && (before.GetPrompt() != after.GetPrompt() || before.GetScript() != after.GetScript() ||
		before.GetCronJob() != after.GetCronJob() || before.GetDeliverOnly() != after.GetDeliverOnly() ||
		before.GetFilters() != after.GetFilters() || before.GetRestricted() != after.GetRestricted() ||
		!slices.Equal(before.GetSkills(), after.GetSkills()) || !slices.Equal(before.GetToolsets(), after.GetToolsets()) ||
		!slices.Equal(before.GetEvents(), after.GetEvents())):
		return fmt.Errorf("Webhook %s writes to %s without approval, so what it runs cannot be changed from here. %s", after.GetName(),
			strings.Join(before.GetWritable(), ", "), why)
	}
	return nil
}
