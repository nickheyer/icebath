// /security: the security audit for any client that runs the server commands. At this computer anyone may use it, on any profile. From a
// chat app only an approver in a direct chat with the bot may use it, and only on the profile for that chat, because the report shows where
// the installation is weak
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
)

const usage = "/security [@profile] [list | run | fix <number or id>... | fix all | dismiss <number or id>... | restore <number or id>...]"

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
		Help: "Audit icebath's security and fix findings", Run: c.run}}
}

// allowed returns the settings for the profile that the command audits: the session profile, or the named profile. It returns an error
// when the user who typed the command may not see that audit. From a chat app only an approver may see it, in a direct chat with the bot
// and only on the profile for that chat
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
	return nil, errors.New("Security audits contain sensitive details. In chat apps, only approvers can view them in a direct chat with the bot. You can also use /security in the terminal app.")
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	named, argument := profile.Split(call.Argument)
	words := strings.Fields(argument)
	verb, rest := "list", words
	if len(words) > 0 {
		verb, rest = strings.ToLower(words[0]), words[1:]
	}
	if slash.Helping(verb) {
		return "Usage: " + usage + "\n" +
			"/security shows the latest audit, running one if needed. Use run to audit again, fix to repair supported findings, dismiss to exclude accepted findings from the count, or restore to count them again.", nil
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
			return "", errors.New("Specify finding numbers, IDs or all. For example, /security fix 2.\n" +
				"Usage: " + usage)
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
			return "", errors.New("Specify finding numbers or IDs. For example, /security " + verb + " 3.\nUsage: " + usage)
		}
		ids, err := c.named(cfg, rest)
		if err != nil {
			return "", err
		}
		report, err := c.security.Dismiss(cfg, ids, verb == "restore")
		if err != nil {
			return "", err
		}
		done := "Dismissed " + strs.Count(len(ids), "finding") + ". It remains listed but is excluded from the count until restored."
		if len(ids) > 1 {
			done = "Dismissed " + strs.Count(len(ids), "finding") + ". They remain listed but are excluded from the count until restored."
		}
		if verb == "restore" {
			done = "Counting " + strs.Count(len(ids), "finding") + " again."
		}
		return done + "\n\n" + Said(report), nil
	}
	return "", errors.New("Unknown /security command: " + verb + ".\nUsage: " + usage)
}

// wrong returns the usage error for a verb that takes no arguments but received some
func wrong(verb string) error {
	return errors.New("/security " + verb + " takes no arguments.\n" +
		"Usage: " + usage)
}

// named returns the finding IDs for the words. Each word is a finding number from the last report, a finding ID or the start of an ID
func (c commands) named(cfg *config.Config, words []string) ([]string, error) {
	report, ok := c.security.Last(cfg)
	if !ok {
		return nil, errors.New("No audit exists for this profile. Run /security run first.")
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

// Repaired describes the repair results, one line per repair
func Repaired(repaired []security.Repaired) string {
	if len(repaired) == 0 {
		return "No findings can be fixed automatically."
	}
	var lines []string
	for _, done := range repaired {
		title := strs.Capital(strings.TrimSpace(done.Title))
		if title == "" {
			title = done.ID
		}
		if done.Failure != "" {
			lines = append(lines, fmt.Sprintf("Could not fix: %s. %s", title, done.Failure))
			continue
		}
		lines = append(lines, fmt.Sprintf("Fixed: %s. %s", title, done.Said))
	}
	return strings.Join(lines, "\n")
}

// Said renders the report for a session: the audit time and the count of open findings at each severity, then every finding numbered with
// its fix, then the checks that could not run
func Said(report security.Report) string {
	var b strings.Builder
	counts := report.Counts()
	var tally []string
	for severity := security.Critical; severity >= security.Unknown; severity-- {
		if n := counts[severity]; n > 0 {
			tally = append(tally, fmt.Sprintf("%d %s", n, severity))
		}
	}
	fmt.Fprintf(&b, "Security audit of %s, %s: ", report.Profile, strs.Relative(report.At))
	if len(tally) == 0 {
		b.WriteString("no issues found.")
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
