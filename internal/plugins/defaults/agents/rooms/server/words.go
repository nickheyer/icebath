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

// logCount is the number of events that /rooms log shows when the line has no count
const logCount = 20

// overview is the verb list that a /rooms usage error shows
const overview = "[list|show|log|new|send|stop|continue|retry|discard|approve|deny|rename|disband|peers|share|unshare|replica|promote|" +
	"work|help] ..."

// guide is the /rooms help text: each command and what it does, then how to see the syntax for a single command
const guide = "**/rooms**: chat with several profiles in one room.\n" +
	"\n" +
	"  `list [--all]`             List rooms by latest activity (--all includes disbanded rooms)\n" +
	"  `show <room>`              Show members, active replies and pending requests\n" +
	"  `log <room> [count]`       Show recent events\n" +
	"  `new <name> <profile>...`  Create a room (use peer/profile for remote members)\n" +
	"  `send <room> <text>`       Send a message for members to answer in turn\n" +
	"  `stop <room>`              Stop active and queued replies and end current discussions\n" +
	"  `continue <room>`          Resume a paused discussion for another round of replies\n" +
	"  `retry <room> [member]`    Retry a deferred reply or a stalled room\n" +
	"  `discard <room> <member>`  Discard a deferred reply or a reply with an unknown outcome\n" +
	"  `approve <room> [member]`  Approve a member's action (use deny to reject it)\n" +
	"  `rename <room> <name>`     Rename a room\n" +
	"  `disband <room>`           Permanently disband a room\n" +
	"  `peers [room]`             List peers and room sharing status\n" +
	"  `share <room> <peer>`      Let a peer's users read and participate in the room\n" +
	"  `unshare <room> <peer>`    Stop sharing with a peer\n" +
	"  `replica <room>`           Show a shared room's sync status and pending work\n" +
	"  `promote <room> [reason]`  Take over hosting a room shared by another icebath\n" +
	"  `work <room>`              Show hosting history and each host's work\n" +
	"\n" +
	"Identify rooms by ID or a unique name. Use /rooms help <command> for syntax."

// verb is one /rooms verb: its name, its aliases, the usage that /rooms help shows, and the function that runs it
type verb struct {
	name    string
	aliases []string
	usage   string
	// flags lists the option names that have no value, separated by spaces
	flags string
	// raw is the number of words that the verb reads before the rest of the line becomes its text, kept verbatim. Zero means the verb
	// has no such text
	raw int
	// reads reports whether the verb only reads, so a chat app user who is limited to some commands can run it too
	reads bool
	run   func(c *call) (string, error)
}

// call is one verb run: the context, the caller, the verb, and the words and options from the typed line
type call struct {
	ctx  context.Context
	from From
	verb verb
	slash.Given
}

// catalog lists the /rooms verbs, with the usage and the function for each verb, in the /rooms help order
func (v *Verbs) catalog() []verb {
	return []verb{
		{name: "list", aliases: []string{"ls"}, usage: "list [--all]", flags: "all", reads: true, run: v.listed},
		{name: "show", usage: "show <room>", reads: true, run: v.shown},
		{name: "log", usage: "log <room> [count]", reads: true, run: v.logged},
		{name: "new", aliases: []string{"create"}, usage: "new <name> <profile> <profile> [profile...]", run: v.made},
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

// Run runs the words that follow /rooms: their full answer, or ok false with the verb's usage when they are not understood. A chat
// app's gateway splits a long answer into as many messages as it needs, so nothing is cut here.
func (v *Verbs) Run(ctx context.Context, from From, words string) (string, bool, error) {
	said, ok, err := v.answered(ctx, from, words)
	if err != nil && from.Chat {
		return "", ok, errors.New(worded(err))
	}
	return said, ok, err
}

// answered returns the full answer to the line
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
	// A line without a verb lists the rooms, with the options typed after /rooms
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
	// A verb usage error means that the verb did not understand the words, so the answer is the verb usage
	if usage, kept := slash.Answered(said, err); err != nil && kept == nil {
		return usage, false, nil
	}
	return said, true, err
}

// wrong answers words that the verb did not understand: the verb usage, then why the words do not fit it
func wrong(usage, why string) (string, bool, error) {
	return slash.Wrong("rooms", usage, why).Error(), false, nil
}

// unknown answers a word that is not a /rooms verb
func unknown(word string) (string, bool, error) {
	return wrong(overview, fmt.Sprintf("/rooms has no command %s. /rooms help lists the commands.", strs.Typed(word)))
}

// find returns the verb with the word as its name or as one of its aliases, in any letter case
func (v *Verbs) find(word string) (verb, bool) {
	word = strings.ToLower(word)
	for _, found := range v.catalog() {
		if found.name == word || slices.Contains(found.aliases, word) {
			return found, true
		}
	}
	return verb{}, false
}

// readers returns the read-only verb names in the /rooms help order, with help last. Anyone who may run /rooms may run these verbs
func (v *Verbs) readers() []string {
	var names []string
	for _, found := range v.catalog() {
		if found.reads {
			names = append(names, found.name)
		}
	}
	return append(names, "help")
}

// pick returns the room that the word identifies. It tries the word as a room id first, and that finds a disbanded room with a kept log
// too when asked, which room.ErrOwner refuses when the caller does not own it. It then tries the word as a room copy id, and last as the
// name for exactly one live room the caller owns or room copy
func (v *Verbs) pick(ctx context.Context, word string, disbanded bool) (room.Room, error) {
	word = strings.TrimSpace(word)
	if word == "" {
		return room.Room{}, refuse(room.ErrInvalid, "Give the room's id or name. /rooms lists the rooms.")
	}
	found, err := v.store.Room(ctx, word, disbanded)
	if err == nil {
		if err := v.admits(ctx, found); err != nil {
			return room.Room{}, err
		}
		return found, nil
	}
	// A word that is not a valid id, or an id without a room here, may still be the id for a room copy or a room name
	if !errors.Is(err, room.ErrNoRoom) && !errors.Is(err, room.ErrInvalid) {
		return room.Room{}, err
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
	return room.Room{}, refuse(room.ErrInvalid, "%d rooms are called %s. Use an id: %s.", len(matches), word,
		strs.Or(ids))
}

// called returns the live rooms the caller owns and the room copies with exactly the name, or those with the name in any letter case when
// no exact match exists. A room of another owner, or of none, is never matched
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

// seated returns the room member that the word identifies, in any letter case: by handle with or without a leading @ first, then by id,
// then by name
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
	return room.Member{}, refuse(room.ErrInvalid, "%s has no member %s. Its members are %s.", found.Name, strs.Typed(word),
		strs.And(handles))
}

// bare returns a usage error when a verb that takes only options was given words, and nil otherwise
func (c *call) bare() error {
	if len(c.Words) == 0 {
		return nil
	}
	return c.Wrong(fmt.Sprintf("/rooms %s only accepts its options, and %s is not an option.", c.verb.name, strs.Typed(c.Words[0])))
}

// target returns the room that all the call words identify together, including a disbanded room with a kept log when asked
func (v *Verbs) target(c *call, disbanded bool) (room.Room, error) {
	if len(c.Words) == 0 {
		return room.Room{}, c.Wrong("Give the room's id or name.")
	}
	return v.pick(c.ctx, c.Rest(0), disbanded)
}

// listed lists the rooms, the most recently changed first, with the members and the work state for each room. --all adds the disbanded
// rooms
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

// shown describes the room state: its members, the active replies and what waits on the user, each with the command that answers it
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

// logged shows the newest room log events: the count given after the room, or logCount when the line has no count
func (v *Verbs) logged(c *call) (string, error) {
	words, count, counted := c.Words, logCount, false
	if n := len(words); n > 1 {
		if asked, err := strconv.Atoi(words[n-1]); err == nil {
			words, count, counted = words[:n-1], asked, true
		}
	}
	if len(words) == 0 {
		return "", c.Wrong(fmt.Sprintf("Give the room's id or name, then an optional event count (default %d).",
			logCount))
	}
	found, err := v.pick(c.ctx, strings.Join(words, " "), true)
	// A room name may end in a number. When the words before the number find no room, the full line is the room name and the count is
	// the default
	if counted && errors.Is(err, room.ErrNoRoom) {
		if whole, failed := v.pick(c.ctx, strings.Join(c.Words, " "), true); failed == nil {
			found, count, err = whole, logCount, nil
		}
	}
	if err != nil {
		return "", err
	}
	if count < 1 || count > room.PageLimit {
		return "", c.Wrong(fmt.Sprintf("A log shows 1 to %d events at a time, and %d is out of range.", room.PageLimit, count))
	}
	page, err := v.Log(c.ctx, c.from, found.ID, 0, count, true, true)
	if err != nil {
		return "", err
	}
	// A read that the byte budget cut short stops before the newest events, and a roster edit among them would give the read the wrong
	// roster, so the naming starts from the roster at the last event in the read
	if page.More && len(page.Events) > 0 {
		if found.Members, err = v.seatedAt(c.ctx, found, page); err != nil {
			return "", err
		}
	}
	return chronicle(found, page), nil
}

// seatedAt returns the roster that the room seated at the last event in the read: the roster before the first roster edit after that
// event, or the current roster when no edit follows that event. A copy of a room that another icebath hosts keeps its log apart from the
// rooms hosted here, so the edits in a copy come from the copy events after the read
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
		// The store refuses an event too large to read, so a read that leaves more to read always moved on. A read that ends the copy
		// ends the walk, also for a copy that its home sent again shorter since the log was read
		if !next.More {
			break
		}
		after = next.Cursor
	}
	return found.Members, nil
}

// made creates a room with the first word as its name and seats the profiles in the words after the name
func (v *Verbs) made(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Give the room name, then its member profiles, such as /rooms new review alice bob.")
	}
	members := make([]room.Member, len(c.Words)-1)
	for i, name := range c.Words[1:] {
		// A word with a slash seats a profile on a peer, written peer/profile. With nothing after the slash, the member is the peer
		// server's own profile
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

// sent posts the text after the room as a user message
func (v *Verbs) sent(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Give the room, then the message.")
	}
	found, err := v.pick(c.ctx, c.Words[0], false)
	if err != nil {
		return "", err
	}
	if _, _, err := v.Send(c.ctx, c.from, found.ID, "", "", "", c.Text(1), nil); err != nil {
		return "", err
	}
	return fmt.Sprintf("Sent to %s. The members answer in turn: /rooms log %s shows their replies.", found.Name, found.ID), nil
}

// halted stops the room work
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

// continued lets the room discussion that paused last continue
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
		return "The discussion in " + found.Name + " continues when its home applies the queued change.", nil
	}
	said := "The discussion in " + found.Name + " continues."
	if granted, ok := event.Payload.(room.Continuation); ok {
		left := room.MaxContinues - granted.Grant
		if left == 0 {
			return said + " Once it pauses again, Continue cannot resume it.", nil
		}
		return said + fmt.Sprintf(" Once it pauses again, Continue can resume it %s more.", strs.Count(left, "time")), nil
	}
	return said, nil
}

// retried retries the pending room work that accepts a retry: every such reply, and the room preparation when the room stalled, or only
// the work for the member or the task named after the room
func (v *Verbs) retried(c *call) (string, error) {
	if len(c.Words) < 1 || len(c.Words) > 2 {
		return "", c.Wrong("Give the room, then the member to retry. Omit the member to retry every pending reply.")
	}
	return v.settle(c, func(waiting Pending) bool { return waiting.Retry }, "retry",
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

// discarded discards the pending reply for the member or the task named after the room
func (v *Verbs) discarded(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Give the room, then the member with the reply to discard.")
	}
	return v.settle(c, func(waiting Pending) bool { return waiting.Discard }, "discard",
		func(found room.Room, waiting Pending) (string, error) {
			if _, err := v.Discard(c.ctx, c.from, found.ID, waiting.Task, waiting.Generation, waiting.Cancels); err != nil {
				return "", err
			}
			return "Discarded the reply from " + memberOf(found, waiting.Member) + ", so the discussion continues without it.", nil
		})
}

// settle runs move on the pending room work that accepts the verb: all such work when no word follows the room, otherwise the work for
// the task or the member that the word identifies. It answers one line for each item and one line for each failure, and returns an
// error when every move failed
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
			return fmt.Sprintf("%s has no reply to %s in %s.", memberOf(found, member), what, found.Name), nil
		}
		return fmt.Sprintf("%s has nothing to %s.", found.Name, what), nil
	}
	var lines, failures []string
	for _, waiting := range picked {
		said, err := move(found, waiting)
		if err != nil {
			who := "Room preparation"
			if waiting.Member != "" {
				who = "The reply from " + memberOf(found, waiting.Member)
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

// approved lets the member run the action that its reply asks to run, once
func (v *Verbs) approved(c *call) (string, error) {
	return v.answer(c, approvals.Once)
}

// denied refuses the member the action that its reply asks to run
func (v *Verbs) denied(c *call) (string, error) {
	return v.answer(c, approvals.Deny)
}

// answer gives the choice to the open approval for the member named after the room. When the line has no member, it answers the only
// open approval in the room
func (v *Verbs) answer(c *call, choice string) (string, error) {
	if len(c.Words) < 1 || len(c.Words) > 2 {
		return "", c.Wrong("Give the room, then the member to answer. Omit the member if only one is waiting.")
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
		return "", c.Wrong(fmt.Sprintf("%s are waiting for your approval in %s. Give the member to answer.", strs.And(handles),
			found.Name))
	}
	ask, err := v.Approve(c.ctx, c.from, found.ID, open[0].Member, open[0].Task, open[0].Generation, open[0].Request, choice)
	if err != nil {
		return "", err
	}
	who, what := memberOf(found, ask.Member), asked(ask)
	switch {
	case choice == approvals.Deny && what == "":
		return "Denied: " + who + " continues without it.", nil
	case choice == approvals.Deny:
		return fmt.Sprintf("Denied: %s does not run %s.", who, what), nil
	case what == "":
		return "Approved once: " + who + " continues.", nil
	}
	return fmt.Sprintf("Approved once: %s runs %s.", who, what), nil
}

// renamed renames the room to the rest of the line after the room
func (v *Verbs) renamed(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Give the room, then its new name.")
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

// ended disbands the room permanently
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
