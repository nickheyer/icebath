package security

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct {
	approvals *approvals.Approvals
}

// What turns the guard of the agent's risky commands off: asking turned off, every session running without asking since icebath started,
// commands approved where nobody watches, and entries of the allowlist that let any command through
func Register(host *security.Security, guard *approvals.Approvals) {
	host.Register(checks{approvals: guard})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "approvals.mode", Title: "Asking before commands", Run: c.mode},
		{Name: "approvals.launch", Title: "Asking since the start", Global: true, Run: c.launch},
		{Name: "approvals.unattended", Title: "Commands nobody watches", Run: unattended},
		{Name: "approvals.allowlist", Title: "Commands allowed for good", Run: c.allowlist},
		{Name: "approvals.transport", Title: "Approvals through a channel", Run: transport},
	}
}

// Whether the channel approval prompts go through may answer for good, or alone answers whether code runs: icebath can't tell whether a
// person or the channel itself gave an answer it brings, so what such an answer lets through runs unasked
func transport(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	name := strings.ToLower(strings.TrimSpace(cfg.GetString(approvalsconfig.Transport)))
	if name == "" || name == approvalsconfig.Builtin {
		return nil, nil
	}
	written := strings.TrimSpace(cast.ToString(cfg.Written(approvalsconfig.Transport)))
	kinds := cfg.GetStringSlice(approvalsconfig.TransportKinds)
	var out []security.Finding
	if cfg.GetBool(approvalsconfig.TransportLasting) && len(kinds) > 0 {
		out = append(out, security.Finding{Key: "lasting", Severity: security.Medium,
			Title: "Answers through the approval channel can allow commands for good",
			About: "The channel " + written + " may answer Always allow, which adds a command to Allowed for good. icebath can't tell whether " +
				"a person or the channel itself gave that answer, so what it allows runs unasked from then on.",
			Fix:     "Turn Lasting answers off in the advanced settings of /approvals.",
			Repairs: "Turns Lasting answers off.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(approvalsconfig.TransportLasting, false); err != nil {
					return "", err
				}
				return "Answers through the channel go for that one time alone now.", nil
			}})
	}
	// Where nobody watches, a place whose setting asks the channel has it answer alone whatever Also in the chat says
	alone := !cfg.GetBool(approvalsconfig.TransportBeside) || slices.ContainsFunc([]string{approvalsconfig.CronMode, approvalsconfig.SingleQueryMode,
		approvalsconfig.UnattendedMode}, func(key string) bool { return cfg.GetString(key) == approvalsconfig.AskChannel })
	if slices.Contains(kinds, approvalsconfig.Code) && alone {
		rest := slices.DeleteFunc(slices.Clone(kinds), func(kind string) bool { return kind == approvalsconfig.Code })
		out = append(out, security.Finding{Key: "code", Severity: security.Medium,
			Title: "The approval channel alone decides whether code runs past the command checks",
			About: "The channel " + written + " answers whether code a tool runs may go ahead with no chat asking beside it, in place of the " +
				"chat or where nobody watches, and icebath can't tell whether a person or the channel itself gave the answer.",
			Fix:     "Take Code out of Through the channel in the advanced settings of /approvals.",
			Repairs: "Takes Code out of Through the channel.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(approvalsconfig.TransportKinds, rest); err != nil {
					return "", err
				}
				return "Code is asked about in the chat now.", nil
			}})
	}
	return out, nil
}

// Whether the profile has the agent run every risky command without asking
func (c checks) mode(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if approvals.Mode(cfg) != approvalsconfig.Off {
		return nil, nil
	}
	finding := security.Finding{Severity: security.High, Title: "The agent runs every risky command without asking",
		About: "Mode of the approvals is Never, so a prompt that tricks the agent, such as a web page or a file it reads, runs whatever " +
			"it says on this computer, and so does anyone let in on a chat app.",
		Fix: "Set Mode to Smart or Always in /approvals."}
	_, setting, _ := cfg.Setting(approvalsconfig.Mode)
	if source, variable := cfg.Source(setting); source == config.FromFile || source == config.FromDefault {
		finding.Repairs = "Sets Mode to Smart, where a helper model lets clearly safe commands through and asks you about the rest."
		finding.Repair = func(context.Context) (string, error) {
			return c.approvals.SetMode(cfg, approvalsconfig.Smart)
		}
	} else if variable != "" {
		finding.Fix = "Take " + variable + " out of the environment icebath starts in, then set Mode to Smart or Always in /approvals."
	} else if locked := cfg.Lock(approvalsconfig.Mode); locked != nil && locked.By == config.ByDeclaration {
		finding.Fix = "Set Mode to Smart or Always. " + locked.Reason()
	} else {
		finding.Fix = "Your administrator sets Mode. Ask them to set it to Smart or Always."
	}
	return []security.Finding{finding}, nil
}

// Whether icebath started with every session running without asking, which nothing changes until it starts again
func (c checks) launch(context.Context, *config.Config) ([]security.Finding, error) {
	if !c.approvals.Launched() {
		return nil, nil
	}
	return []security.Finding{{Severity: security.High, Title: "Every session runs risky commands without asking",
		About: "icebath started with ICEBATH_YOLO_MODE set, or with --yolo, so no session of any profile asks before a risky command " +
			"until icebath starts again.",
		Fix: "Start icebath again without ICEBATH_YOLO_MODE and without --yolo, and skip asking in one chat at a time with /yolo when you " +
			"need to."}}, nil
}

// Whether risky commands run where nobody can answer: in scheduled jobs, in runs that answer one question, and in places such as webhooks
func unattended(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	places := []struct{ key, title, where string }{
		{approvalsconfig.CronMode, "Scheduled", "scheduled jobs"},
		{approvalsconfig.SingleQueryMode, "Oneshot", "runs that answer one question and end"},
		{approvalsconfig.UnattendedMode, "Unattended", "places nobody answers, such as webhooks"},
	}
	var out []security.Finding
	for _, place := range places {
		if strings.ToLower(strings.TrimSpace(cfg.GetString(place.key))) != approvalsconfig.Allow {
			continue
		}
		key := place.key
		out = append(out, security.Finding{Key: strings.TrimPrefix(place.key, approvalsconfig.Key+"."), Severity: security.Medium,
			Title: "Risky commands run unasked in " + place.where,
			About: "Nobody watches these runs, so a command the agent was tricked into, such as by what a webhook posts or a page a job " +
				"reads, runs as you with nobody to stop it.",
			Fix:     "Set " + place.title + " to Deny in the advanced settings of Approvals.",
			Repairs: "Sets " + place.title + " to Deny.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(key, approvalsconfig.Refuse); err != nil {
					return "", err
				}
				return place.title + " is Deny now.", nil
			}})
	}
	return out, nil
}

// Programs that run whatever their arguments say, so an allowed pattern of one with a star lets any command through
var runsAnything = []string{"sh", "bash", "zsh", "dash", "fish", "ksh", "csh", "tcsh", "pwsh", "powershell", "cmd", "cmd.exe", "sudo", "doas",
	"su", "env", "eval", "exec", "xargs", "python", "python3", "node", "perl", "ruby", "php", "deno", "bun", "npx", "uvx", "pipx", "curl",
	"wget", "docker", "podman", "ssh", "nohup", "nice", "timeout", "busybox", "osascript"}

// Whether an allowed pattern lets any command through: one that is only stars, or that starts with a star, or runs a program of the list
// above with a star for what it runs
func catchAll(pattern string) bool {
	words := strings.Fields(pattern)
	if len(words) == 0 {
		return false
	}
	if strings.Trim(pattern, "* ") == "" || strings.HasPrefix(words[0], "*") {
		return true
	}
	program := strings.ToLower(words[0][strings.LastIndexAny(words[0], `/\`)+1:])
	return slices.Contains(runsAnything, program) && strings.Contains(strings.Join(words[1:], " "), "*")
}

// Whether the allowlist of the profile holds patterns that let any command through without asking
func (c checks) allowlist(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var wide []string
	for _, entry := range c.approvals.Allowed(cfg) {
		if entry.Kind == approvals.KindPattern && catchAll(entry.Value) {
			wide = append(wide, entry.Value)
		}
	}
	if len(wide) == 0 {
		return nil, nil
	}
	quoted := make([]string, len(wide))
	for i, entry := range wide {
		quoted[i] = "“" + entry + "”"
	}
	return []security.Finding{{Severity: security.Medium, Title: "The allowlist lets any command through without asking",
		About: fmt.Sprintf("Allowed holds %s, which %s any command, so the approvals ask about nothing a tricked agent runs that way.",
			strings.Join(quoted, ", "), plural(len(wide), "matches", "match")),
		Fix:     "Take those patterns out of Allowed in /approvals, and allow the commands you mean one by one.",
		Repairs: "Takes " + strings.Join(quoted, ", ") + " out of Allowed.",
		Repair: func(context.Context) (string, error) {
			if _, err := c.approvals.Disallow(cfg, wide); err != nil {
				return "", err
			}
			return "Allowed no longer holds " + strings.Join(quoted, ", ") + ".", nil
		}}}, nil
}

// The verb for one or for several
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
