// Package slash implements the /pairing command for managing chat app access.
// Local clients can manage any profile. Chat app calls require an approver in a direct chat for
// that profile, and guarded callers (such as runs scheduled by a chat sender) can only list.
package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const usage = "/pairing [@profile] [list | <code> | approve <code> | deny <request> | add <app> <id> [name] | revoke <app> <id> | " +
	"block <app> <id> | unblock <app> <id> | clear [app]]"

// changing lists the /pairing verbs that change who can reach the bot.
var changing = []string{"approve", "deny", "add", "revoke", "block", "unblock", "clear"}

type commands struct {
	config   *config.Config
	access   *access.Access
	sessions *sessions.Registry
}

func Register(host *slash.Slash, cfg *config.Config, engine *access.Access, stores *sessions.Registry) {
	host.Register(commands{config: cfg, access: engine, sessions: stores})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "pairing", UiAction: slash.OpenView("pairing"), Usage: strings.TrimPrefix(usage, "/pairing "), Help: "Approve, deny, add, revoke, or block chat app users",
		Run: c.run}}
}

// allowed resolves the target profile config and caller standing. Chat app calls require an
// approver in a direct chat for that profile, evaluated against the original author (access.Standing)
// even when triggered later from a window-hosted session.
func (c commands) allowed(ctx context.Context, call *slash.Call, named string) (*config.Config, access.Standing, error) {
	store, err := c.sessions.Of(c.config)
	if err != nil {
		return nil, access.Standing{}, err
	}
	session, err := store.Get(ctx, call.SessionID)
	if err != nil {
		return nil, access.Standing{}, err
	}
	cfg := c.config.In(session.GetProfile())
	at := c.access.Standing(ctx, cfg, call.Platform, session.GetPeer())
	if at.Local {
		if named == "" {
			return cfg, at, nil
		}
		// The profile the prefix names has to be one this connection reaches, as it has to be for every RPC about a profile.
		cfg, err := views.Profile(ctx, c.config, named)
		return cfg, at, err
	}
	if at.Approver && (named == "" || named == cfg.Profile()) {
		return cfg, at, nil
	}
	return nil, at, errors.New("Only approvers in a direct chat with the bot can change access from a chat app. Run /pairing in " +
		"your icebath client, or add yourself to the approvers with /settings " + accessconfig.Admins + ".")
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	named, argument := profile.Split(call.Argument)
	cfg, at, err := c.allowed(ctx, call, named)
	if err != nil {
		return "", err
	}
	words := strings.Fields(argument)
	verb, rest := "list", words
	if len(words) > 0 {
		verb, rest = strings.ToLower(words[0]), words[1:]
	}
	// Treat a bare pairing code as an approve subcommand.
	if len(words) == 1 && access.Coded(words[0]) {
		verb, rest = "approve", words
	}
	// Every verb but the list changes who can reach the bot, which a sender who may not lower a protection may not do.
	if slices.Contains(changing, verb) {
		if err := at.Lowers("/pairing "+verb, "changes who can reach the bot"); err != nil {
			return "", err
		}
	}
	takes := func(least, most int) error {
		if len(rest) < least || len(rest) > most {
			return errors.New("Invalid syntax for /pairing " + verb + ".\nUsage: " + usage)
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
			return "", errors.New("Provide the pairing code to approve, for example: /pairing approve ABCD2345.")
		}
		person, err := c.access.Redeem(ctx, cfg, strings.Join(rest, ""))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s can now message on %s.", called(person), c.access.Title(cfg, person.Platform)), nil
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
		return "Denied " + cmp.Or(asking.Name, asking.User) + ". They can request a new code later.", nil
	case "add":
		if len(rest) < 2 {
			return "", takes(2, 2)
		}
		person, err := c.access.Add(ctx, cfg, rest[0], rest[1], strings.Join(rest[2:], " "))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s can now message on %s.", called(person), c.access.Title(cfg, person.Platform)), nil
	case "revoke":
		if err := takes(2, 2); err != nil {
			return "", err
		}
		revoked, err := c.access.Revoke(ctx, cfg, rest[0], rest[1])
		if err != nil {
			return "", err
		}
		if revoked.Still != "" {
			return called(revoked.Person) + " still has access. " + revoked.Still, nil
		}
		return fmt.Sprintf("Revoked %s on %s.", called(revoked.Person), c.access.Title(cfg, revoked.Person.Platform)), nil
	case "block":
		if err := takes(2, 2); err != nil {
			return "", err
		}
		person, err := c.access.Block(ctx, cfg, rest[0], rest[1], "")
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Blocked %s on %s.", called(person), c.access.Title(cfg, person.Platform)), nil
	case "unblock":
		if err := takes(2, 2); err != nil {
			return "", err
		}
		person, err := c.access.Unblock(ctx, cfg, rest[0], rest[1])
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Unblocked %s. They are now an unknown user on %s again.", called(person), c.access.Title(cfg, person.Platform)), nil
	case "clear":
		if err := takes(0, 1); err != nil {
			return "", err
		}
		cleared, err := c.access.Clear(ctx, cfg, strings.Join(rest, ""))
		if err != nil {
			return "", err
		}
		if cleared == 0 {
			return "No pending pairing codes.", nil
		}
		return "Cleared " + strs.Count(cleared, "pairing code") + ". Unknown users will receive a new code if they message again.", nil
	}
	return "", errors.New("Unknown /pairing subcommand " + verb + ".\nUsage: " + usage)
}

// called formats a user display label with their ID when the display name differs.
func called(person access.Person) string {
	if person.Name == "" || strings.EqualFold(person.Name, person.User) {
		return person.User
	}
	return person.Name + " (ID: " + person.User + ")"
}

// waiting finds a pending pairing request by exact ID or unique ID prefix.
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
		return access.Asking{}, fmt.Errorf("No pending pairing request %s. Run /pairing to list pending requests.", id)
	}
	return access.Asking{}, fmt.Errorf("Multiple pairing requests match prefix %s. Provide more characters.", id)
}

// list formats pending requests, allowed users, allowlisted entries, and blocked users.
func (c commands) list(cfg *config.Config) (string, error) {
	pending, err := c.access.Pending(cfg)
	if err != nil {
		return "", err
	}
	approved, blocked, err := c.access.People(cfg)
	if err != nil {
		return "", err
	}
	// List per-app allowlisted users followed by shared allowlisted users.
	apps := c.access.Apps(cfg)
	title := access.Titles(apps)
	var listed []string
	for _, app := range apps {
		for _, entry := range c.access.Listed(cfg, app.Name) {
			listed = append(listed, entry+" on "+title(app.Name))
		}
	}
	for _, entry := range c.access.Shared(cfg) {
		listed = append(listed, entry+" on all chat apps")
	}
	if len(pending)+len(approved)+len(blocked)+len(listed) == 0 {
		return "No pending requests, approved users, or blocked users. Unknown users receive a pairing code that can be approved with " +
			"/pairing approve.", nil
	}
	var b strings.Builder
	if len(pending) > 0 {
		b.WriteString("Pending approval:\n")
		for _, asking := range pending {
			fmt.Fprintf(&b, "  %s on %s (request %s, expires in %s)\n", called(access.Person{User: asking.User, Name: asking.Name}),
				title(asking.Platform), asking.ID, strs.About(max(c.access.Until(cfg, asking), 0)))
		}
		b.WriteString("Approve with /pairing approve <code> or /pairing approve <request>, or deny with /pairing deny <request>.\n")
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
	section("Allowed", on(approved))
	section("Listed in settings", listed)
	section("Blocked", on(blocked))
	return strings.TrimRight(b.String(), "\n"), nil
}
