// /security: the security audit from any client that runs the server's commands. At this computer anyone may use it, on any profile; from a
// chat app only an approver writing in a chat of their own with the bot, on the profile of that chat, since the report tells where the
// installation is weak
package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

const usage = "/security [@profile] [list | run | fix <number or id>… | fix all | dismiss <number or id>… | restore <number or id>…]"

type commands struct {
	config   *config.Config
	security *security.Security
	access   *access.Access
	sessions *sessions.Registry
}

func Register(host *slash.Slash, cfg *config.Config, audit *security.Security, engine *access.Access, stores *sessions.Registry) {
	host.Register(commands{config: cfg, security: audit, access: engine, sessions: stores})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "security", Usage: strings.TrimPrefix(usage, "/security "),
		Help: "See what makes icebath unsafe here, and put it right", Run: c.run}}
}

// Settings of the profile the command works on, the session's own unless one is named, or why the one who typed it may not see the audit
// there: from a chat app only an approver may, in a chat of their own with the bot and on the profile of that chat alone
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
	return nil, errors.New("Only an approver may see the security audit from a chat app, in a chat of their own with the bot, since it " +
		"tells where icebath is weak. Open icebath on your computer and type /security.")
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	named, argument := profile.Split(call.Argument)
	words := strings.Fields(argument)
	verb, rest := "list", words
	if len(words) > 0 {
		verb, rest = strings.ToLower(words[0]), words[1:]
	}
	if slash.Helping(verb) {
		return "Usage: " + usage + "\nWith nothing after it, /security shows the last audit, auditing first when there is none. run audits " +
			"again, fix puts right what icebath can, dismiss keeps a finding you accept out of the count and restore counts it again.", nil
	}
	cfg, err := c.allowed(ctx, call, named)
	if err != nil {
		return "", err
	}
	switch verb {
	case "list", "ls", "show":
		if len(rest) > 0 {
			return "", wrong(verb)
		}
		report, ok := c.security.Last(cfg)
		if !ok {
			if report, err = c.security.Audit(ctx, cfg, security.Audit{}); err != nil {
				return "", err
			}
		}
		return Said(report), nil
	case "run", "audit":
		if len(rest) > 0 {
			return "", wrong(verb)
		}
		report, err := c.security.Audit(ctx, cfg, security.Audit{})
		if err != nil {
			return "", err
		}
		return Said(report), nil
	case "fix", "repair":
		if len(rest) == 0 {
			return "", errors.New("Name the findings to put right by their numbers or ids, or all, such as /security fix 2.\nUsage: " + usage)
		}
		var ids []string
		if !(len(rest) == 1 && strings.EqualFold(rest[0], "all")) {
			if ids, err = c.named(cfg, rest); err != nil {
				return "", err
			}
		}
		repaired, report, err := c.security.Repair(ctx, cfg, ids)
		if err != nil {
			return "", err
		}
		return Repaired(repaired) + "\n\n" + Said(report), nil
	case "dismiss", "restore":
		if len(rest) == 0 {
			return "", errors.New("Name the findings by their numbers or ids, such as /security " + verb + " 3.\nUsage: " + usage)
		}
		ids, err := c.named(cfg, rest)
		if err != nil {
			return "", err
		}
		report, err := c.security.Dismiss(cfg, ids, verb == "restore")
		if err != nil {
			return "", err
		}
		done := "Dismissed " + strs.Count(len(ids), "finding") + ". It is still listed, and counts for nothing until you restore it."
		if len(ids) > 1 {
			done = "Dismissed " + strs.Count(len(ids), "finding") + ". They are still listed, and count for nothing until you restore them."
		}
		if verb == "restore" {
			done = "Counting " + strs.Count(len(ids), "finding") + " again."
		}
		return done + "\n\n" + Said(report), nil
	}
	return "", errors.New("/security does not know " + verb + ".\nUsage: " + usage)
}

// Usage error of a verb given words it takes none of
func wrong(verb string) error {
	return errors.New("/security " + verb + " takes nothing after it.\nUsage: " + usage)
}

// Ids of the findings the words name, each a number of the last report, an id or the start of one
func (c commands) named(cfg *config.Config, words []string) ([]string, error) {
	report, ok := c.security.Last(cfg)
	if !ok {
		return nil, errors.New("The profile was never audited, so no finding has a number yet. Type /security run first.")
	}
	var ids []string
	for _, word := range words {
		found, err := report.Find(word)
		if err != nil {
			return nil, err
		}
		ids = append(ids, found.ID)
	}
	return ids, nil
}

// What the repairs came to, one line each
func Repaired(repaired []security.Repaired) string {
	if len(repaired) == 0 {
		return "Nothing that stands is something icebath can put right itself."
	}
	var lines []string
	for _, done := range repaired {
		title := strs.Capital(strings.TrimSpace(done.Title))
		if title == "" {
			title = done.ID
		}
		if done.Failure != "" {
			lines = append(lines, fmt.Sprintf("Not put right: %s. %s", title, done.Failure))
			continue
		}
		lines = append(lines, fmt.Sprintf("Put right: %s. %s", title, done.Said))
	}
	return strings.Join(lines, "\n")
}

// The report as a session reads it: when it was made and how many findings stand at each severity, every finding numbered with what to do
// about it, then the checks that could not look
func Said(report security.Report) string {
	var b strings.Builder
	counts := report.Counts()
	var tally []string
	for severity := security.Critical; severity >= security.Unknown; severity-- {
		if n := counts[severity]; n > 0 {
			tally = append(tally, fmt.Sprintf("%d %s", n, severity))
		}
	}
	fmt.Fprintf(&b, "Security audit of %s, %s: ", report.Profile, render.Relative(report.At))
	if len(tally) == 0 {
		b.WriteString("nothing unsafe found.")
	} else {
		b.WriteString(strings.Join(tally, ", ") + ".")
	}
	for i, found := range report.Findings {
		if i == 0 || found.Dismissed != report.Findings[i-1].Dismissed {
			if found.Dismissed {
				b.WriteString("\n\nDismissed:")
			} else {
				b.WriteString("\n")
			}
		}
		fmt.Fprintf(&b, "\n%d. %s: %s", i+1, found.Severity.Title(), found.Title)
		if found.Dismissed {
			continue
		}
		if found.Fix != "" {
			b.WriteString("\n   " + found.Fix)
		}
		if found.Repairs != "" {
			fmt.Fprintf(&b, "\n   /security fix %d: %s", i+1, found.Repairs)
		}
	}
	var failed []string
	for _, ran := range report.Checks {
		if ran.Failure != "" {
			failed = append(failed, ran.Title+": "+ran.Failure)
		}
	}
	if len(failed) > 0 {
		b.WriteString("\n\nCould not check:\n" + strings.Join(failed, "\n"))
	}
	return b.String()
}
