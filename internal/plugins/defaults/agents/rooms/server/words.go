package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Events /rooms log gives when the words name no count
const logCount = 20

// Verbs of /rooms as a usage error names them
const overview = "[list|show|log|new|send|stop|continue|retry|discard|approve|deny|rename|disband|peers|share|unshare|replica|promote|" +
	"work|help] …"

// The commands of /rooms, each with what it does, and how to learn what one takes
const guide = "**/rooms** — rooms where several profiles answer you together.\n" +
	"\n" +
	"  `list [--all]`              Rooms, the one that changed last first; --all adds the disbanded ones\n" +
	"  `show <room>`               Its members, the replies going on and what waits on you\n" +
	"  `log <room> [count]`        Its newest events, as many as the count names\n" +
	"  `new <name> <profile>…`     Make a room that seats the profiles; peer/profile seats a profile of a peer\n" +
	"  `send <room> <text>`        Post a message, which the members answer in turn\n" +
	"  `stop <room>`               Stop the reply that runs, those that wait and every discussion so far\n" +
	"  `continue <room>`           Let the discussion that paused go on for as many replies again\n" +
	"  `retry <room> [member]`     Have a reply that was put off tried again, or the replies of a room that stalled\n" +
	"  `discard <room> <member>`   Let go of a reply that was put off or whose outcome is not known\n" +
	"  `approve <room> [member]`   Let a member run what it asks to; `deny` refuses it\n" +
	"  `rename <room> <name>`      Give the room another name\n" +
	"  `disband <room>`            Disband the room for good\n" +
	"  `peers [room]`              Your peers, and those the room is shared with\n" +
	"  `share <room> <peer>`       Share the room with a peer, whose people read it and take part\n" +
	"  `unshare <room> <peer>`     Stop sharing the room with a peer\n" +
	"  `replica <room>`            How a room another icebath shares with you is synced, and what waits for it\n" +
	"  `promote <room> [reason]`   Continue a room another icebath shared with you here, as its host\n" +
	"  `work <room>`               Who hosted the room, and what each host was doing in it\n" +
	"\n" +
	"A room is named by its id, or by its name when one room has it. `/rooms help <command>` shows what a command takes."

// A verb of /rooms: its name and the names it also answers to, what it takes as /rooms help shows it, and what it does
type verb struct {
	name    string
	aliases []string
	usage   string
	// Names of the options that stand alone, separated by spaces
	flags string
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

// Verbs of /rooms, each with what it takes and does, in the order /rooms help names them
func (v *Verbs) catalog() []verb {
	return []verb{
		{name: "list", aliases: []string{"ls"}, usage: "list [--all]", flags: "all", reads: true, run: v.listed},
		{name: "show", usage: "show <room>", reads: true, run: v.shown},
		{name: "log", usage: "log <room> [count]", reads: true, run: v.logged},
		{name: "new", aliases: []string{"create"}, usage: "new <name> <profile> <profile> [profile…]", run: v.made},
		{name: "send", usage: "send <room> <text>", raw: 1, run: v.sent},
		{name: "stop", usage: "stop <room>", run: v.halted},
		{name: "continue", usage: "continue <room>", run: v.continued},
		{name: "retry", usage: "retry <room> [member]", run: v.retried},
		{name: "discard", usage: "discard <room> <member>", run: v.discarded},
		{name: "approve", usage: "approve <room> [member]", run: v.approved},
		{name: "deny", usage: "deny <room> [member]", run: v.denied},
		{name: "rename", usage: "rename <room> <name>", raw: 1, run: v.renamed},
		{name: "disband", usage: "disband <room>", run: v.ended},
		{name: "peers", usage: "peers [room]", reads: true, run: v.peered},
		{name: "share", usage: "share <room> <peer>", run: v.shared},
		{name: "unshare", usage: "unshare <room> <peer>", run: v.unshared},
		{name: "replica", usage: "replica <room>", reads: true, run: v.copied},
		{name: "promote", usage: "promote <room> [reason]", raw: 1, run: v.promoted},
		{name: "work", usage: "work <room>", reads: true, run: v.worked},
	}
}

// Runs the words that follow /rooms: what they answered, or ok false with what the verb takes when they are not understood. Typed in a
// session or a chat app, the answer is cut to what one message of a chat app takes
func (v *Verbs) Run(ctx context.Context, from From, words string) (string, bool, error) {
	said, ok, err := v.answered(ctx, from, words)
	if !from.Chat {
		return said, ok, err
	}
	if err != nil {
		return "", ok, errors.New(clipped(worded(err)))
	}
	return clipped(said), ok, nil
}

// What the line answers, uncut
func (v *Verbs) answered(ctx context.Context, from From, line string) (string, bool, error) {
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
		return "/rooms " + found.usage, true, nil
	}
	// No verb lists the rooms, with the options typed after /rooms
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
		return "", true, fmt.Errorf("Only the command admins may run /rooms %s here. You may run the /rooms commands that read: %s.",
			found.name, strs.And(v.readers()))
	}
	given, err := slash.Parse("rooms", found.name, found.usage, slash.Options{Flags: found.flags, Raw: found.raw}, line, rest)
	if err != nil {
		return err.Error(), false, nil
	}
	said, err := found.run(&call{ctx: ctx, from: from, verb: found, Given: given})
	// A usage error of the verb is words it did not understand, answered with what it takes
	if usage, kept := slash.Answered(said, err); err != nil && kept == nil {
		return usage, false, nil
	}
	return said, true, err
}

// Words not understood: what the verb takes, then why the words given don't fit it
func wrong(usage, why string) (string, bool, error) {
	return slash.Wrong("rooms", usage, why).Error(), false, nil
}

// Words that name no verb of /rooms
func unknown(word string) (string, bool, error) {
	return wrong(overview, fmt.Sprintf("/rooms has no command %s. /rooms help lists the commands.", strs.Typed(word)))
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

// Names of the verbs that only read, which anyone who may run /rooms runs, in the order /rooms help names them
func (v *Verbs) readers() []string {
	var names []string
	for _, found := range v.catalog() {
		if found.reads {
			names = append(names, found.name)
		}
	}
	return append(names, "help")
}

// The room the word names: by its id, a disbanded one whose log is kept too when asked; else by its name, when one room that lives has it
func (v *Verbs) pick(ctx context.Context, word string, disbanded bool) (room.Room, error) {
	word = strings.TrimSpace(word)
	if word == "" {
		return room.Room{}, refuse(room.ErrInvalid, "Name the room by its id or its name. /rooms lists the rooms.")
	}
	found, err := v.store.Room(ctx, word, disbanded)
	// A word that is no id, or the id of no room, may be the id of a copy of a room another icebath shares, or the name of one
	if err == nil || !errors.Is(err, room.ErrNoRoom) && !errors.Is(err, room.ErrInvalid) {
		return found, err
	}
	if copied, read := v.store.Replica(ctx, word, disbanded); read == nil {
		return copied.Room, nil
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
		return room.Room{}, refuse(room.ErrNoRoom, "No room has the id or the name %s. /rooms lists the rooms.", strs.Typed(word))
	}
	ids := make([]string, len(matches))
	for i, each := range matches {
		ids[i] = each.ID
	}
	return room.Room{}, refuse(room.ErrInvalid, "%d rooms are called %s. Name the one you mean by its id: %s.", len(matches), word,
		strs.Or(ids))
}

// Rooms that live called the name: those called it as it is written, else those called it in any case
func (v *Verbs) called(ctx context.Context, name string) ([]room.Room, error) {
	var exact, folded []room.Room
	for offset := 0; ; offset += room.PageLimit {
		listed, err := v.store.List(ctx, false, room.PageLimit, offset)
		if err != nil {
			return nil, err
		}
		for _, found := range listed {
			switch {
			case found.Name == name:
				exact = append(exact, found)
			case strings.EqualFold(found.Name, name):
				folded = append(folded, found)
			}
		}
		if len(listed) < room.PageLimit {
			break
		}
	}
	replicas, err := v.store.Replicas(ctx, false)
	if err != nil {
		return nil, err
	}
	for _, copied := range replicas {
		switch {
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

// The member of the room the word names: by its handle, with or without the @ before it, else by its id, else by its name, in any case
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
	return room.Member{}, refuse(room.ErrInvalid, "%s seats no member %s. Its members are %s.", found.Name, strs.Typed(word),
		strs.And(handles))
}

// Usage error of a verb that takes no words but its options when it was given some, nil otherwise
func (c *call) bare() error {
	if len(c.Words) == 0 {
		return nil
	}
	return c.Wrong(fmt.Sprintf("/rooms %s takes no words but its options, and %s is none of them.", c.verb.name, strs.Typed(c.Words[0])))
}

// The room every word of the call names together, a disbanded one whose log is kept too when asked
func (v *Verbs) target(c *call, disbanded bool) (room.Room, error) {
	if len(c.Words) == 0 {
		return room.Room{}, c.Wrong("Name the room by its id or its name.")
	}
	return v.pick(c.ctx, c.Rest(0), disbanded)
}

// Lists the rooms, the one that changed last first, each with its members and how its work stands; the disbanded ones too with --all
func (v *Verbs) listed(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	states, more, err := v.List(c.ctx, c.from, c.Has("all"), room.PageLimit, 0)
	if err != nil {
		return "", err
	}
	return roster(states, more, c.Has("all")), nil
}

// Tells how the room stands: its members, the replies going on and what waits on the person, each with the words that answer it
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

// Tells the newest events of the log of the room, as many as the number after the room asks for, else logCount
func (v *Verbs) logged(c *call) (string, error) {
	words, count, counted := c.Words, logCount, false
	if n := len(words); n > 1 {
		if asked, err := strconv.Atoi(words[n-1]); err == nil {
			words, count, counted = words[:n-1], asked, true
		}
	}
	if len(words) == 0 {
		return "", c.Wrong(fmt.Sprintf("Name the room by its id or its name, then how many of its newest events to tell if not %d.",
			logCount))
	}
	found, err := v.pick(c.ctx, strings.Join(words, " "), true)
	// A name that ends in a number names the room whole when the words before the number name none
	if counted && errors.Is(err, room.ErrNoRoom) {
		if whole, failed := v.pick(c.ctx, strings.Join(c.Words, " "), true); failed == nil {
			found, count, err = whole, logCount, nil
		}
	}
	if err != nil {
		return "", err
	}
	if count < 1 || count > room.PageLimit {
		return "", c.Wrong(fmt.Sprintf("A log is told 1 to %d events at a time, and %d is not within that.", room.PageLimit, count))
	}
	page, err := v.Log(c.ctx, c.from, found.ID, 0, count, true, true)
	if err != nil {
		return "", err
	}
	return chronicle(found, page), nil
}

// Makes a room of the name that seats the profiles named after it
func (v *Verbs) made(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Name the room, then the profiles it seats, such as /rooms new review alice bob.")
	}
	members := make([]room.Member, len(c.Words)-1)
	for i, name := range c.Words[1:] {
		// A word with a slash names a profile of a peer, the peer's own where nothing follows the slash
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

// Posts the text after the room as a message of the person
func (v *Verbs) sent(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Name the room, then write the message after it.")
	}
	found, err := v.pick(c.ctx, c.Words[0], false)
	if err != nil {
		return "", err
	}
	if _, _, err := v.Send(c.ctx, c.from, found.ID, "", "", "", c.Text(1), nil); err != nil {
		return "", err
	}
	return fmt.Sprintf("Sent to %s. The members answer in turn: /rooms log %s tells their replies.", found.Name, found.ID), nil
}

// Stops the work of the room
func (v *Verbs) halted(c *call) (string, error) {
	found, err := v.target(c, false)
	if err != nil {
		return "", err
	}
	_, stopped, _, err := v.Stop(c.ctx, c.from, found.ID, "")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Stopped the work in %s. %s", found.Name, stops(stopped, "")), nil
}

// Lets the discussion of the room that paused last go on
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
		return "The discussion in " + found.Name + " goes on once its home takes the change queued for it.", nil
	}
	said := "The discussion in " + found.Name + " goes on."
	if granted, ok := event.Payload.(room.Continuation); ok {
		left := room.MaxContinues - granted.Grant
		if left == 0 {
			return said + " Once it pauses again it goes on no more.", nil
		}
		return said + fmt.Sprintf(" Once it pauses again, Continue lets it go on %s more.", strs.Count(left, "time")), nil
	}
	return said, nil
}

// Has what waits on the person to be tried again tried again: every such reply of the room and its preparation when it stalled, or
// those of the member or the task named after the room
func (v *Verbs) retried(c *call) (string, error) {
	if len(c.Words) < 1 || len(c.Words) > 2 {
		return "", c.Wrong("Name the room, then the member whose reply to try again, or no member to try again everything that waits.")
	}
	return v.settle(c, func(waiting Pending) bool { return waiting.Retry }, "to be tried again",
		func(found room.Room, waiting Pending) (string, error) {
			if _, err := v.Retry(c.ctx, c.from, found.ID, waiting.Task, waiting.Generation, waiting.Cancels); err != nil {
				return "", err
			}
			if waiting.Member == "" {
				return "The members of " + found.Name + " are given their replies again.", nil
			}
			return memberOf(found, waiting.Member) + " waits to answer again.", nil
		})
}

// Lets go of what of the member or the task named after the room waits to be tried again or let go
func (v *Verbs) discarded(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Name the room, then the member whose reply to let go.")
	}
	return v.settle(c, func(waiting Pending) bool { return waiting.Discard }, "to be let go",
		func(found room.Room, waiting Pending) (string, error) {
			if _, err := v.Discard(c.ctx, c.from, found.ID, waiting.Task, waiting.Generation, waiting.Cancels); err != nil {
				return "", err
			}
			return "The reply of " + memberOf(found, waiting.Member) + " was let go, so the discussion goes on without it.", nil
		})
}

// Does the move to what waits on the person in the room that the verb takes: everything for no word after the room, else what of the
// task or the member the word names. A line for each, what failed among them told too; an error when nothing was done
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
			return fmt.Sprintf("%s has no reply in %s %s.", memberOf(found, member), found.Name, what), nil
		}
		return fmt.Sprintf("Nothing in %s waits %s.", found.Name, what), nil
	}
	var lines, failures []string
	for _, waiting := range picked {
		said, err := move(found, waiting)
		if err != nil {
			who := "The preparation of the room"
			if waiting.Member != "" {
				who = "The reply of " + memberOf(found, waiting.Member)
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

// Lets the member run what its reply asks to, once
func (v *Verbs) approved(c *call) (string, error) {
	return v.answer(c, approvals.Once)
}

// Refuses the member what its reply asks to run
func (v *Verbs) denied(c *call) (string, error) {
	return v.answer(c, approvals.Deny)
}

// Answers the approval the reply of the member named after the room waits on with the choice, the one approval that waits when no member
// is named
func (v *Verbs) answer(c *call, choice string) (string, error) {
	if len(c.Words) < 1 || len(c.Words) > 2 {
		return "", c.Wrong("Name the room, then the member whose approval you answer, or no member when one alone waits.")
	}
	found, err := v.pick(c.ctx, c.Words[0], false)
	if err != nil {
		return "", err
	}
	asks, err := v.store.Waiting(c.ctx, found.ID)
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
	open := slices.DeleteFunc(asks, func(ask room.Ask) bool { return ask.Choice != "" || member != "" && ask.Member != member })
	switch {
	case len(open) == 0 && member != "":
		return fmt.Sprintf("%s waits on no approval in %s.", memberOf(found, member), found.Name), nil
	case len(open) == 0:
		return fmt.Sprintf("Nothing in %s waits on your approval.", found.Name), nil
	case len(open) > 1:
		handles := make([]string, len(open))
		for i, ask := range open {
			handles[i] = "@" + handleOf(found, ask.Member)
		}
		return "", c.Wrong(fmt.Sprintf("%s wait on your approval in %s. Name the member whose approval you answer.", strs.And(handles),
			found.Name))
	}
	ask, err := v.Approve(c.ctx, c.from, found.ID, open[0].Member, open[0].Task, open[0].Generation, open[0].Request, choice)
	if err != nil {
		return "", err
	}
	who, what := memberOf(found, ask.Member), asked(ask)
	switch {
	case choice == approvals.Deny && what == "":
		return "Denied: " + who + " goes on without it.", nil
	case choice == approvals.Deny:
		return fmt.Sprintf("Denied: %s does not run %s.", who, what), nil
	case what == "":
		return "Approved once: " + who + " goes on.", nil
	}
	return fmt.Sprintf("Approved once: %s runs %s.", who, what), nil
}

// Gives the room the name after it
func (v *Verbs) renamed(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Name the room, then give its new name.")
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

// Disbands the room for good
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
		return found.Name + " was disbanded already.", nil
	}
	return fmt.Sprintf("Disbanded %s. %s", found.Name, stops(stopped, " with it")), nil
}
