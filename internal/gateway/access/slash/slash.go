// /pairing: who may write to the chat apps of the profile, from any client that runs the server's commands. At this computer anyone may use
// it, on any profile; from a chat app only an approver writing in a chat of their own with the bot, on the profile of that chat
package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const usage = "/pairing [@profile] [list | <code> | approve <code> | deny <request> | add <app> <id> [name] | revoke <app> <id> | " +
	"block <app> <id> | unblock <app> <id> | clear [app]]"

type commands struct {
	config   *config.Config
	access   *access.Access
	sessions *sessions.Registry
}

func Register(host *slash.Slash, cfg *config.Config, engine *access.Access, stores *sessions.Registry) {
	host.Register(commands{config: cfg, access: engine, sessions: stores})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "pairing", Usage: strings.TrimPrefix(usage, "/pairing "), Help: "Let people in on your chat apps, or shut them out",
		Run: c.run}}
}

// Settings of the profile the command works on, the session's own unless one is named, or why the one who typed it may not change who is
// let in there: from a chat app only an approver may, in a chat of their own with the bot and on the profile of that chat alone, and a
// session nobody types into never may
func (c commands) allowed(ctx context.Context, call *slash.Call, named string) (*config.Config, error) {
	store, err := c.sessions.Of(c.config)
	if err != nil {
		return nil, err
	}
	session, err := store.Get(ctx, call.SessionID)
	if err != nil {
		return nil, err
	}
	cfg := c.config.In(session.GetProfile())
	// Where the command was typed is the surface that has the session now, which a message typed there takes up first
	source := sessions.Surface(session)
	if access.Local(source) {
		if named == "" {
			return cfg, nil
		}
		return c.config.Of(named)
	}
	peer := session.GetPeer()
	if peer.GetChatType() == access.Direct && c.access.Approver(cfg, source, peer.GetUserId()) && (named == "" || named == cfg.Profile()) {
		return cfg, nil
	}
	return nil, errors.New("Only an approver may change who is let in from a chat app, in a chat of their own with the bot. Open icebath " +
		"on your computer and type /pairing, or list yourself under Approvers in the settings of the chat apps.")
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	named, argument := profile.Split(call.Argument)
	cfg, err := c.allowed(ctx, call, named)
	if err != nil {
		return "", err
	}
	words := strings.Fields(argument)
	verb, rest := "list", words
	if len(words) > 0 {
		verb, rest = strings.ToLower(words[0]), words[1:]
	}
	// A code alone approves it, as the line a stranger was sent has it
	if len(words) == 1 && access.Coded(words[0]) {
		verb, rest = "approve", words
	}
	takes := func(least, most int) error {
		if len(rest) < least || len(rest) > most {
			return errors.New("That is not how /pairing " + verb + " is written.\nUsage: " + usage)
		}
		return nil
	}
	switch verb {
	case "list":
		if err := takes(0, 0); err != nil {
			return "", err
		}
		return c.list(cfg)
	case "approve":
		if len(rest) == 0 {
			return "", errors.New("Give the pairing code the person was sent, such as /pairing approve ABCD2345.")
		}
		person, err := c.access.Redeem(ctx, cfg, strings.Join(rest, ""))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s may write on %s now.", called(person), c.access.Title(cfg, person.Platform)), nil
	case "deny":
		if err := takes(1, 1); err != nil {
			return "", err
		}
		asking, err := c.waiting(cfg, rest[0])
		if err != nil {
			return "", err
		}
		if _, err := c.access.Deny(ctx, cfg, asking.Platform, asking.ID, false); err != nil {
			return "", err
		}
		return "Denied " + cmp.Or(asking.Name, asking.User) + ". They may ask again later.", nil
	case "add":
		if len(rest) < 2 {
			return "", takes(2, 2)
		}
		person, err := c.access.Add(ctx, cfg, rest[0], rest[1], strings.Join(rest[2:], " "))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s may write on %s now.", called(person), c.access.Title(cfg, person.Platform)), nil
	case "revoke":
		if err := takes(2, 2); err != nil {
			return "", err
		}
		revoked, err := c.access.Revoke(ctx, cfg, rest[0], rest[1])
		if err != nil {
			return "", err
		}
		if revoked.Still != "" {
			return called(revoked.Person) + " is still let in. " + revoked.Still, nil
		}
		return fmt.Sprintf("Revoked %s. %s answers them no more.", called(revoked.Person), c.access.Title(cfg, revoked.Person.Platform)), nil
	case "block":
		if err := takes(2, 2); err != nil {
			return "", err
		}
		person, err := c.access.Block(ctx, cfg, rest[0], rest[1], "")
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Blocked %s. %s never answers them again.", called(person), c.access.Title(cfg, person.Platform)), nil
	case "unblock":
		if err := takes(2, 2); err != nil {
			return "", err
		}
		person, err := c.access.Unblock(ctx, cfg, rest[0], rest[1])
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Unblocked %s. They are a stranger to %s again.", called(person), c.access.Title(cfg, person.Platform)), nil
	case "clear":
		if err := takes(0, 1); err != nil {
			return "", err
		}
		cleared, err := c.access.Clear(ctx, cfg, strings.Join(rest, ""))
		if err != nil {
			return "", err
		}
		if cleared == 0 {
			return "No pairing code waited.", nil
		}
		return "Cleared " + strs.Count(cleared, "pairing code") + ". A stranger who writes again gets a new one.", nil
	}
	return "", errors.New("/pairing does not know " + verb + ".\nUsage: " + usage)
}

// A person as a line names them: what they are called with their id, or the id alone
func called(person access.Person) string {
	if person.Name == "" || strings.EqualFold(person.Name, person.User) {
		return person.User
	}
	return person.Name + " with the id " + person.User
}

// The request that waits under the id, or under the start of one that no other request starts with
func (c commands) waiting(cfg *config.Config, id string) (access.Asking, error) {
	pending, err := c.access.Pending(cfg)
	if err != nil {
		return access.Asking{}, err
	}
	id = strings.ToLower(strings.TrimSpace(id))
	var found []access.Asking
	for _, asking := range pending {
		if asking.ID == id {
			return asking, nil
		}
		if strings.HasPrefix(asking.ID, id) {
			found = append(found, asking)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return access.Asking{}, fmt.Errorf("No pairing request %s waits. Type /pairing to see those that do.", id)
	}
	return access.Asking{}, fmt.Errorf("More than one pairing request starts with %s. Type more of it.", id)
}

// The strangers who wait, the people let in and those blocked, then the people the settings list, as lines
func (c commands) list(cfg *config.Config) (string, error) {
	pending, err := c.access.Pending(cfg)
	if err != nil {
		return "", err
	}
	approved, blocked, err := c.access.People(cfg)
	if err != nil {
		return "", err
	}
	// The people of each app's own lists under the app, then those of the list every app shares, each app titled from the one listing of
	// the apps
	apps := c.access.Apps(cfg)
	title := access.Titles(apps)
	var listed []string
	for _, app := range apps {
		for _, entry := range c.access.Listed(cfg, app.Name) {
			listed = append(listed, entry+" on "+title(app.Name))
		}
	}
	for _, entry := range c.access.Shared(cfg) {
		listed = append(listed, entry+" on every chat app")
	}
	if len(pending)+len(approved)+len(blocked)+len(listed) == 0 {
		return "Nobody waits to be let in, and nobody was let in or blocked here. A stranger who writes to one of your chat apps gets a " +
			"pairing code to send you, which /pairing approve takes.", nil
	}
	var b strings.Builder
	if len(pending) > 0 {
		b.WriteString("Waiting to be let in:\n")
		for _, asking := range pending {
			fmt.Fprintf(&b, "  %s on %s, request %s, good for %s more\n", called(access.Person{User: asking.User, Name: asking.Name}),
				title(asking.Platform), asking.ID, strs.About(max(c.access.Until(cfg, asking), 0)))
		}
		b.WriteString("Approve one with /pairing approve and its code or its request, or deny it with /pairing deny and its request.\n")
	}
	section := func(heading string, lines []string) {
		if len(lines) == 0 {
			return
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(heading + ":\n")
		for _, line := range lines {
			b.WriteString("  " + line + "\n")
		}
	}
	on := func(people []access.Person) []string {
		var lines []string
		for _, person := range people {
			lines = append(lines, called(person)+" on "+title(person.Platform))
		}
		return lines
	}
	section("Let in", on(approved))
	section("Listed in the settings", listed)
	section("Blocked", on(blocked))
	return strings.TrimRight(b.String(), "\n"), nil
}
