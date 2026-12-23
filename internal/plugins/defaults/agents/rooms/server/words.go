package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// logCount is the default number of events displayed by /rooms log.
const logCount = 20

// Usage is the /rooms usage summary: every subcommand in help order, shown with the command and on invalid subcommands.
const Usage = "[list|show|log|files|uploads|withdraw|limits|new|send|stop|continue|retry|discard|approve|deny|rename|settings|" +
	"members|disband|peers|share|unshare|replica|promote|demote|work|help] ..."

// guide is the /rooms help text listing every subcommand and how to inspect syntax.
const guide = "**/rooms**: chat with several profiles in one room.\n" +
	"\n" +
	"  `list [--all] [page]`      List rooms by latest activity (--all includes disbanded rooms)\n" +
	"  `show <room>`              Show members, active replies and pending requests\n" +
	"  `log <room> [count]`       Show recent events\n" +
	"  `files <room> [count]`     List the newest files the room messages carry\n" +
	"  `uploads <room>`           List uploads waiting for a message\n" +
	"  `withdraw <room> <upload>` Delete an upload waiting for a message\n" +
	"  `limits`                   Show room limits and the profiles a new room can seat\n" +
	"  `new <name> <profile>...`  Create a room (use peer/profile for remote members)\n" +
	"  `send <room> <text>`       Send a message for members to answer in turn\n" +
	"  `stop <room>`              Stop active and queued replies and end current discussions\n" +
	"  `continue <room>`          Resume a paused discussion for another round of replies\n" +
	"  `retry <room> [member]`    Retry a deferred reply or a stalled room\n" +
	"  `discard <room> <member>`  Discard a deferred reply or a reply with an unknown outcome\n" +
	"  `approve <room> [member]`  Approve a member's action once\n" +
	"  `deny <room> [member]`     Deny a member's action\n" +
	"  `rename <room> <name>`     Rename a room\n" +
	"  `settings <room> [what]`   Show or change the purpose, notes, routing, or lead\n" +
	"  `members <room> add|remove <profile>...`  Change the members of an idle room\n" +
	"  `disband <room>`           Permanently disband a room\n" +
	"  `peers [room]`             List peers and room sharing status\n" +
	"  `share <room> <peer>`      Let the users of a peer read and take part in the room\n" +
	"  `unshare <room> <peer>`    Stop sharing with a peer\n" +
	"  `replica <room>`           Show sync status and pending work for a shared room\n" +
	"  `promote <room> [reason]`  Take over hosting a room shared by another icebath\n" +
	"  `demote <room> <host> <epoch>`  Yield a room to the icebath that took it over\n" +
	"  `work <room>`              Show hosting history and the work each host reported\n" +
	"\n" +
	"Identify rooms by ID or a unique name. Use /rooms help <command> for syntax."

// verb describes one /rooms subcommand, its aliases, flags, raw text offset, permission level, and handler.
type verb struct {
	name    string
	aliases []string
	usage   string
	// Space-separated boolean flag names.
	flags string
	// Number of leading positional arguments before preserving the remainder verbatim (0 = none).
	raw int
	// True for read-only commands accessible to limited chat callers.
	reads bool
	run   func(c *call) (string, error)
}

// call stores the parsed context and arguments for one /rooms subcommand invocation.
type call struct {
	ctx  context.Context
	from From
	verb verb
	slash.Given
}

// catalog returns all /rooms subcommands in help display order.
func (v *Verbs) catalog() []verb {
	return []verb{
		{name: "list", aliases: []string{"ls"}, usage: "list [--all] [page]", flags: "all", reads: true, run: v.listed},
		{name: "show", usage: "show <room>", reads: true, run: v.shown},
		{name: "log", usage: "log <room> [count]", reads: true, run: v.logged},
		{name: "files", usage: "files <room> [count]", reads: true, run: v.filed},
		{name: "uploads", usage: "uploads <room>", reads: true, run: v.staged},
		{name: "withdraw", usage: "withdraw <room> <upload>", run: v.withdrawn},
		{name: "limits", aliases: []string{"capabilities"}, usage: "limits", reads: true, run: v.limited},
		{name: "new", aliases: []string{"create"}, usage: "new <name> <profile> <profile> [profile...]", run: v.made},
		{name: "send", usage: "send <room> <text>", raw: 1, run: v.sent},
		{name: "stop", usage: "stop <room>", run: v.halted},
		{name: "continue", usage: "continue <room>", run: v.continued},
		{name: "retry", usage: "retry <room> [member]", run: v.retried},
		{name: "discard", usage: "discard <room> <member>", run: v.discarded},
		{name: "approve", usage: "approve <room> [member]", run: v.approved},
		{name: "deny", usage: "deny <room> [member]", run: v.denied},
		{name: "rename", usage: "rename <room> <name>", raw: 1, run: v.renamed},
		{name: "settings", aliases: []string{"context"}, usage: "settings <room> [purpose|notes|routing|lead] [value]", raw: 2, run: v.setup},
		{name: "members", usage: "members <room> add|remove <profile> [profile...]", run: v.staffed},
		{name: "disband", usage: "disband <room>", run: v.ended},
		{name: "peers", usage: "peers [room]", reads: true, run: v.peered},
		{name: "share", usage: "share <room> <peer>", run: v.shared},
		{name: "unshare", usage: "unshare <room> <peer>", run: v.unshared},
		{name: "replica", usage: "replica <room>", reads: true, run: v.copied},
		{name: "promote", usage: "promote <room> [reason]", raw: 1, run: v.promoted},
		{name: "demote", usage: "demote <room> <installation> <epoch>", run: v.demoted},
		{name: "work", usage: "work <room>", reads: true, run: v.worked},
	}
}

// Run executes a /rooms command string and returns output, whether syntax was valid, and any operational error.
// Chat gateway callers receive plain refusal strings without truncation because the gateway paginates long output.
func (v *Verbs) Run(ctx context.Context, from From, words string) (string, bool, error) {
	said, ok, err := v.answered(ctx, from, words)
	if err != nil && from.Chat {
		return "", ok, errors.New(worded(err))
	}
	return said, ok, err
}

// answered parses and dispatches one /rooms command.
func (v *Verbs) answered(ctx context.Context, from From, line string) (string, bool, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return wrong(Usage, err.Error())
	}
	if len(words) > 0 && slash.Helping(words[0].Text) {
		if len(words) == 1 {
			return guide, true, nil
		}
		found, ok := v.find(words[1].Text)
		if !ok {
			return unknown(words[1].Text)
		}
		return "/rooms " + found.usage, true, nil
	}
	// Default to "list" when no subcommand name is provided.
	name, rest := "list", words
	if len(words) > 0 && !strings.HasPrefix(words[0].Text, "-") {
		name, rest = words[0].Text, words[1:]
	}
	found, ok := v.find(name)
	if !ok {
		return unknown(name)
	}
	if slash.Asked(rest, found.raw) {
		return "/rooms " + found.usage, true, nil
	}
	if from.Limited && !found.reads {
		return "", true, fmt.Errorf("Only command admins can run /rooms %s here. Read-only commands: %s.",
			found.name, strs.And(v.readers()))
	}
	given, err := slash.Parse("rooms", found.name, found.usage, slash.Options{Flags: found.flags, Raw: found.raw}, line, rest)
	if err != nil {
		return err.Error(), false, nil
	}
	said, err := found.run(&call{ctx: ctx, from: from, verb: found, Given: given})
	// Return verb usage errors directly as command output with ok=false.
	if usage, kept := slash.Answered(said, err); err != nil && kept == nil {
		return usage, false, nil
	}
	return said, true, err
}

// wrong formats a /rooms syntax error with command usage and reason.
func wrong(usage, why string) (string, bool, error) {
	return slash.Wrong("rooms", usage, why).Error(), false, nil
}

// unknown reports an unrecognized /rooms subcommand.
func unknown(word string) (string, bool, error) {
	return wrong(Usage, fmt.Sprintf("Unknown command %s. Run /rooms help to list commands.", strs.Typed(word)))
}

// find looks up a subcommand by name or alias (case-insensitive).
func (v *Verbs) find(word string) (verb, bool) {
	word = strings.ToLower(word)
	for _, found := range v.catalog() {
		if found.name == word || slices.Contains(found.aliases, word) {
			return found, true
		}
	}
	return verb{}, false
}

// readers returns read-only subcommand names in help order, ending with help.
func (v *Verbs) readers() []string {
	var names []string
	for _, found := range v.catalog() {
		if found.reads {
			names = append(names, found.name)
		}
	}
	return append(names, "help")
}

// pick resolves a room by ID (including replicas and optionally disbanded rooms) or by unique live room/replica name.
// Returns room.ErrOwner if an owned room ID belongs to another caller.
func (v *Verbs) pick(ctx context.Context, word string, disbanded bool) (room.Room, error) {
	word = strings.TrimSpace(word)
	if word == "" {
		return room.Room{}, refuse(room.ErrInvalid, "Specify a room ID or name. Run /rooms to list rooms.")
	}
	found, err := v.store.Room(ctx, word, disbanded)
	if err == nil {
		if err := v.admits(ctx, found); err != nil {
			return room.Room{}, err
		}
		return found, nil
	}
	// Fall back to replica IDs or room names when word is not a local room ID.
	if !errors.Is(err, room.ErrNoRoom) && !errors.Is(err, room.ErrInvalid) {
		return room.Room{}, err
	}
	switch copied, read := v.store.Replica(ctx, word, disbanded); {
	case read == nil:
		if err := reachable(ctx, copied); err != nil {
			return room.Room{}, err
		}
		return copied.Room, nil
	case !errors.Is(read, room.ErrNoRoom):
		return room.Room{}, read
	}
	matches, failed := v.called(ctx, word)
	if failed != nil {
		return room.Room{}, failed
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		if errors.Is(err, room.ErrExpired) {
			return room.Room{}, err
		}
		return room.Room{}, refuse(room.ErrNoRoom, "No room matches %s. Run /rooms to list rooms.", strs.Typed(word))
	}
	ids := make([]string, len(matches))
	for i, each := range matches {
		ids[i] = each.ID
	}
	return room.Room{}, refuse(room.ErrInvalid, "%d rooms match %s. Specify an ID: %s.", len(matches), word,
		strs.Or(ids))
}

// identified returns the ID of the room word names in a request that takes a room ID or a unique room name: word itself when this
// icebath has a room, a copy, or the record of one under that ID, disbanded ones included, and otherwise the ID of the one live room or
// copy the caller owns that is named word. A word that names no room comes back as it is, for the read of the room to refuse, and a
// name several rooms share is refused with their IDs.
func (v *Verbs) identified(ctx context.Context, word string) (string, error) {
	word = strings.TrimSpace(word)
	_, err := v.store.Room(ctx, word, true)
	switch {
	case err == nil, errors.Is(err, room.ErrExpired), errors.Is(err, room.ErrUncopied):
		return word, nil
	case !errors.Is(err, room.ErrNoRoom) && !errors.Is(err, room.ErrInvalid):
		return "", err
	}
	switch _, err := v.store.Replica(ctx, word, true); {
	case err == nil, errors.Is(err, room.ErrUncopied):
		return word, nil
	case !errors.Is(err, room.ErrNoRoom):
		return "", err
	}
	matches, err := v.called(ctx, word)
	if err != nil {
		return "", err
	}
	switch len(matches) {
	case 0:
		return word, nil
	case 1:
		return matches[0].ID, nil
	}
	ids := make([]string, len(matches))
	for i, each := range matches {
		ids[i] = each.ID
	}
	return "", refuse(room.ErrInvalid, "%d rooms match %s. Specify an ID: %s.", len(matches), word, strs.Or(ids))
}

// called returns owned live rooms and replicas matching name (preferring exact case matches over case-insensitive matches).
func (v *Verbs) called(ctx context.Context, name string) ([]room.Room, error) {
	var exact, folded []room.Room
	if err := v.owned(ctx, false, func(found room.Room) bool {
		switch {
		case found.Name == name:
			exact = append(exact, found)
		case strings.EqualFold(found.Name, name):
			folded = append(folded, found)
		}
		return true
	}); err != nil {
		return nil, err
	}
	replicas, err := v.store.Replicas(ctx, false)
	if err != nil {
		return nil, err
	}
	for _, copied := range replicas {
		switch {
		case !server.Reaches(ctx, copied.Profile):
		case copied.Room.Name == name:
			exact = append(exact, copied.Room)
		case strings.EqualFold(copied.Room.Name, name):
			folded = append(folded, copied.Room)
		}
	}
	if len(exact) > 0 {
		return exact, nil
	}
	return folded, nil
}

// seated finds a room member case-insensitively by handle (ignoring a leading @), ID, or name.
func seated(found room.Room, word string) (room.Member, error) {
	word = strings.TrimPrefix(strings.TrimSpace(word), "@")
	for _, field := range []func(room.Member) string{
		func(member room.Member) string { return member.Handle },
		func(member room.Member) string { return member.ID },
		func(member room.Member) string { return member.Name },
	} {
		for _, member := range found.Members {
			if strings.EqualFold(field(member), word) {
				return member, nil
			}
		}
	}
	handles := make([]string, len(found.Members))
	for i, member := range found.Members {
		handles[i] = "@" + member.Handle
	}
	return room.Member{}, refuse(room.ErrInvalid, "%s does not contain member %s. Members: %s.", found.Name, strs.Typed(word),
		strs.And(handles))
}

// target resolves the room identified by all remaining command words.
func (v *Verbs) target(c *call, disbanded bool) (room.Room, error) {
	if len(c.Words) == 0 {
		return room.Room{}, c.Wrong("Specify a room ID or name.")
	}
	return v.pick(c.ctx, c.Rest(0), disbanded)
}

// listed handles /rooms list: one page of rooms by latest activity, the first unless the command names another.
func (v *Verbs) listed(c *call) (string, error) {
	page := 1
	switch len(c.Words) {
	case 0:
	case 1:
		n, err := strconv.Atoi(c.Words[0])
		if err != nil || n < 1 || n > math.MaxInt/room.PageLimit {
			return "", c.Wrong(fmt.Sprintf("The page to list must be a number of 1 or more, and %s is not.", strs.Typed(c.Words[0])))
		}
		page = n
	default:
		return "", c.Wrong("Name at most one page to list, such as /rooms list 2.")
	}
	states, more, err := v.List(c.ctx, c.from, c.Has("all"), room.PageLimit, (page-1)*room.PageLimit)
	if err != nil {
		return "", err
	}
	return roster(states, more, c.Has("all"), page), nil
}

// shown handles /rooms show.
func (v *Verbs) shown(c *call) (string, error) {
	found, err := v.target(c, true)
	if err != nil {
		return "", err
	}
	state, err := v.State(c.ctx, c.from, found.ID, true)
	if err != nil {
		return "", err
	}
	return described(state), nil
}

// logged handles /rooms log, showing up to count (default logCount) newest events.
func (v *Verbs) logged(c *call) (string, error) {
	words, count, counted := c.Words, logCount, false
	if n := len(words); n > 1 {
		if asked, err := strconv.Atoi(words[n-1]); err == nil {
			words, count, counted = words[:n-1], asked, true
		}
	}
	if len(words) == 0 {
		return "", c.Wrong(fmt.Sprintf("Specify a room ID or name and an optional event count (default %d).",
			logCount))
	}
	found, err := v.pick(c.ctx, strings.Join(words, " "), true)
	// Handle room names that end with a number if splitting off the trailing count found no room.
	if counted && errors.Is(err, room.ErrNoRoom) {
		if whole, failed := v.pick(c.ctx, strings.Join(c.Words, " "), true); failed == nil {
			found, count, err = whole, logCount, nil
		}
	}
	if err != nil {
		return "", err
	}
	if count < 1 || count > room.PageLimit {
		return "", c.Wrong(fmt.Sprintf("Event count must be between 1 and %d (got %d).", room.PageLimit, count))
	}
	page, err := v.Log(c.ctx, c.from, found.ID, 0, count, true, true)
	if err != nil {
		return "", err
	}
	// Resolve the historical roster at the last returned event when byte-budget truncation omits newer membership changes.
	if page.More && len(page.Events) > 0 {
		if found.Members, err = v.seatedAt(c.ctx, found, page); err != nil {
			return "", err
		}
	}
	return chronicle(found, page), nil
}

// seatedAt returns the active roster at the last event in page by looking up membership edits after page.Cursor.
func (v *Verbs) seatedAt(ctx context.Context, found room.Room, page room.Page) ([]room.Member, error) {
	rosters, err := v.store.Rosters(ctx, found.ID, page.Events[len(page.Events)-1:])
	switch {
	case err == nil:
		return rosters[0], nil
	case !errors.Is(err, room.ErrNoRoom) || errors.Is(err, room.ErrExpired):
		return nil, err
	}
	for after := page.Cursor; after < page.Latest; {
		next, err := v.store.ReplicaEvents(ctx, found.ID, after, room.PageLimit)
		if err != nil {
			return nil, err
		}
		for _, event := range next.Events {
			if edit, ok := event.Payload.(room.Membership); ok {
				return edit.Previous, nil
			}
		}
		// Stop if no more replica events remain (including if the host compacted/shortened the log concurrently).
		if !next.More {
			break
		}
		after = next.Cursor
	}
	return found.Members, nil
}

// made handles /rooms new.
func (v *Verbs) made(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Specify a room name followed by member profiles, e.g. /rooms new review alice bob.")
	}
	members := make([]room.Member, len(c.Words)-1)
	for i, name := range c.Words[1:] {
		// peer/profile syntax targets a remote peer profile (empty profile selects the peer server's default profile).
		if peer, there, remote := strings.Cut(strings.TrimSpace(name), "/"); remote {
			members[i] = room.Member{Peer: &room.Peer{Name: peer, Profile: there}}
			continue
		}
		members[i] = room.Member{Profile: strings.TrimSpace(name)}
	}
	made, fresh, err := v.Create(c.ctx, c.from, room.Spec{Name: c.Words[0], Members: members})
	if err != nil {
		return "", err
	}
	return welcomed(made, fresh), nil
}

// sent handles /rooms send.
func (v *Verbs) sent(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Specify the room and message text.")
	}
	found, err := v.pick(c.ctx, c.Words[0], false)
	if err != nil {
		return "", err
	}
	if _, _, err := v.Send(c.ctx, c.from, found.ID, "", "", "", c.Text(1), nil); err != nil {
		return "", err
	}
	return fmt.Sprintf("Sent to %s. Members reply in turn. Run /rooms log %s to read their replies.", found.Name, found.ID), nil
}

// halted handles /rooms stop.
func (v *Verbs) halted(c *call) (string, error) {
	found, err := v.target(c, false)
	if err != nil {
		return "", err
	}
	_, stopped, _, err := v.Stop(c.ctx, c.from, found.ID, "")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Stopped work in %s. %s", found.Name, stops(stopped, "")), nil
}

// continued handles /rooms continue.
func (v *Verbs) continued(c *call) (string, error) {
	found, err := v.target(c, false)
	if err != nil {
		return "", err
	}
	event, err := v.Continue(c.ctx, c.from, found.ID, "")
	if err != nil {
		return "", err
	}
	if event.Seq == 0 {
		return found.Name + " will continue when its host applies the queued change.", nil
	}
	said := "The discussion in " + found.Name + " continues."
	if granted, ok := event.Payload.(room.Continuation); ok {
		left := room.MaxContinues - granted.Grant
		if left == 0 {
			return said + " No continuations remain after this one.", nil
		}
		return said + fmt.Sprintf(" %s remaining after this one.", strs.Count(left, "continuation")), nil
	}
	return said, nil
}

// retried handles /rooms retry for all pending items or a specific member/task.
func (v *Verbs) retried(c *call) (string, error) {
	if len(c.Words) < 1 || len(c.Words) > 2 {
		return "", c.Wrong("Specify the room and optional member to retry (omit member to retry all pending items).")
	}
	return v.settle(c, func(waiting Pending) bool { return waiting.Retry }, "retry",
		func(found room.Room, waiting Pending) (string, error) {
			if _, err := v.Retry(c.ctx, c.from, found.ID, waiting.Task, waiting.Generation, waiting.Cancels); err != nil {
				return "", err
			}
			if waiting.Member == "" {
				return "Retrying room preparation for " + found.Name + ".", nil
			}
			return "Queued retry for " + memberOf(found, waiting.Member) + ".", nil
		})
}

// discarded handles /rooms discard for a specific member or task.
func (v *Verbs) discarded(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Specify the room and the member whose reply to discard.")
	}
	return v.settle(c, func(waiting Pending) bool { return waiting.Discard }, "discard",
		func(found room.Room, waiting Pending) (string, error) {
			if _, err := v.Discard(c.ctx, c.from, found.ID, waiting.Task, waiting.Generation, waiting.Cancels); err != nil {
				return "", err
			}
			return "Discarded the reply from " + memberOf(found, waiting.Member) + ", and the discussion continues.", nil
		})
}

// settle executes move across matching pending items in a room, returning per-item results and failing only if all attempts fail.
func (v *Verbs) settle(c *call, takes func(Pending) bool, what string, move func(room.Room, Pending) (string, error)) (string, error) {
	found, err := v.pick(c.ctx, c.Words[0], false)
	if err != nil {
		return "", err
	}
	state, err := v.State(c.ctx, c.from, found.ID, false)
	if err != nil {
		return "", err
	}
	word, member := "", ""
	if len(c.Words) == 2 {
		word = strings.TrimSpace(c.Words[1])
		if !slices.ContainsFunc(state.Pending(), func(waiting Pending) bool { return waiting.Task == word }) {
			seat, err := seated(found, word)
			if err != nil {
				return "", err
			}
			member = seat.ID
		}
	}
	var picked []Pending
	for _, waiting := range state.Pending() {
		if takes(waiting) && (word == "" || waiting.Task == word || member != "" && waiting.Member == member) {
			picked = append(picked, waiting)
		}
	}
	if len(picked) == 0 {
		if member != "" {
			return fmt.Sprintf("%s does not have a pending reply to %s in %s.", memberOf(found, member), what, found.Name), nil
		}
		return fmt.Sprintf("Nothing pending to %s in %s.", what, found.Name), nil
	}
	var lines, failures []string
	for _, waiting := range picked {
		said, err := move(found, waiting)
		if err != nil {
			who := "Room preparation"
			if waiting.Member != "" {
				who = "Reply from " + memberOf(found, waiting.Member)
			}
			failures = append(failures, who+": "+worded(err))
			continue
		}
		lines = append(lines, said)
	}
	if len(lines) == 0 {
		return "", errors.New(strings.Join(failures, "\n"))
	}
	return strings.Join(append(lines, failures...), "\n"), nil
}

// approved handles /rooms approve.
func (v *Verbs) approved(c *call) (string, error) {
	return v.answer(c, approvals.Once)
}

// denied handles /rooms deny.
func (v *Verbs) denied(c *call) (string, error) {
	return v.answer(c, approvals.Deny)
}

// answer submits choice for the specified member's open approval (or the sole open approval if omitted).
func (v *Verbs) answer(c *call, choice string) (string, error) {
	if len(c.Words) < 1 || len(c.Words) > 2 {
		return "", c.Wrong("Specify the room and optional member (omit member if only one approval is pending).")
	}
	found, err := v.pick(c.ctx, c.Words[0], false)
	if err != nil {
		return "", err
	}
	// Read asks through State so a replica answers from the host's last reported approvals.
	state, err := v.State(c.ctx, c.from, found.ID, false)
	if err != nil {
		return "", err
	}
	member := ""
	if len(c.Words) == 2 {
		seat, err := seated(found, c.Words[1])
		if err != nil {
			return "", err
		}
		member = seat.ID
	}
	// A replica keeps showing an ask as open until the host reports its answer, so skip asks already answered in the outbox.
	var sent map[string]bool
	if state.Replica != nil {
		if sent, err = v.answering(c.ctx, found.ID); err != nil {
			return "", err
		}
	}
	queued := 0
	open := slices.DeleteFunc(slices.Clone(state.Asks), func(ask room.Ask) bool {
		switch {
		case ask.Choice != "" || member != "" && ask.Member != member:
			return true
		case sent[answerKey(ask.Member, ask.Task, ask.Request)]:
			queued++
			return true
		}
		return false
	})
	switch {
	case len(open) == 0 && queued > 0 && member != "":
		return fmt.Sprintf("%s already has an answer queued for host %s, which applies it at the next sync.", memberOf(found, member),
			state.Replica.Label), nil
	case len(open) == 0 && queued > 0:
		return fmt.Sprintf("Every pending approval in %s already has an answer queued for host %s, which applies it at the next sync.",
			found.Name, state.Replica.Label), nil
	case len(open) == 0 && member != "":
		return fmt.Sprintf("%s is not waiting for approval in %s.", memberOf(found, member), found.Name), nil
	case len(open) == 0:
		return fmt.Sprintf("No approvals are pending in %s.", found.Name), nil
	case len(open) > 1:
		handles := make([]string, len(open))
		for i, ask := range open {
			handles[i] = "@" + handleOf(found, ask.Member)
		}
		return "", c.Wrong(fmt.Sprintf("Multiple approvals pending in %s (%s). Specify which member to answer.", found.Name,
			strs.And(handles)))
	}
	// A client answering through RoomsService.Command or a session command is held as RoomsService.Approve holds it. The profile's owner
	// on the HTTP API answers here as it answers a run's approval there.
	if !c.from.API {
		if err := server.Demand(c.ctx, server.CanApprove, "/rooms "+c.verb.name); err != nil {
			return "", err
		}
	}
	if _, err := v.Approve(c.ctx, c.from, found.ID, open[0].Member, open[0].Task, open[0].Generation, open[0].Request, choice); err != nil {
		return "", err
	}
	who, what := memberOf(found, open[0].Member), asked(open[0])
	if state.Replica != nil {
		syncs := " Host " + state.Replica.Label + " applies it at the next sync."
		switch {
		case choice == approvals.Deny && what == "":
			return "Queued a denial for " + who + "." + syncs, nil
		case choice == approvals.Deny:
			return fmt.Sprintf("Queued a denial for %s not to run %s.%s", who, what, syncs), nil
		case what == "":
			return "Queued a one-time approval for " + who + "." + syncs, nil
		}
		return fmt.Sprintf("Queued a one-time approval for %s to run %s.%s", who, what, syncs), nil
	}
	switch {
	case choice == approvals.Deny && what == "":
		return "Denied: " + who + " will continue without permission.", nil
	case choice == approvals.Deny:
		return fmt.Sprintf("Denied: %s will not run %s.", who, what), nil
	case what == "":
		return "Approved once: " + who + " will continue.", nil
	}
	return fmt.Sprintf("Approved once: %s will run %s.", who, what), nil
}

// renamed handles /rooms rename.
func (v *Verbs) renamed(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Specify the room and its new name.")
	}
	found, err := v.pick(c.ctx, c.Words[0], false)
	if err != nil {
		return "", err
	}
	renamed, _, _, err := v.Rename(c.ctx, c.from, found.ID, c.Rest(1), "")
	if err != nil {
		return "", err
	}
	return "Renamed to " + renamed.Name + ".", nil
}

// ended handles /rooms disband.
func (v *Verbs) ended(c *call) (string, error) {
	found, err := v.target(c, true)
	if err != nil {
		return "", err
	}
	left, stopped, err := v.Disband(c.ctx, c.from, found.ID)
	if err != nil {
		return "", err
	}
	if left.Replayed {
		return found.Name + " is already disbanded.", nil
	}
	return fmt.Sprintf("Disbanded %s. %s", found.Name, stops(stopped, " with it")), nil
}
