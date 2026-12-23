package security

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct {
	approvals *approvals.Approvals
}

// Register adds security checks for approval modes, unattended execution, allowlists, and channels.
func Register(host *security.Security, guard *approvals.Approvals) {
	host.Register(checks{approvals: guard})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "approvals.mode", Title: "Command approval prompts", Run: c.mode},
		{Name: "approvals.launch", Title: "Startup approval mode", Global: true, Run: c.launch},
		{Name: "approvals.unattended", Title: "Unattended execution", Run: unattended},
		{Name: "approvals.allowlist", Title: "Permissive allowlist rules", Run: c.allowlist},
		{Name: "approvals.transport", Title: "Approval channel", Run: transport},
	}
}

// transport checks whether an external approval channel can add permanent allowlist rules or sole-approve code.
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
			Title: "Approval channel can permanently allow commands",
			About: "Channel " + written + " can return Always allow, adding commands to the permanent allowlist. icebath cannot verify whether " +
				"a human or the channel itself sent that response.",
			Fix:     "Disable Lasting answers under Advanced in /approvals.",
			Repairs: "Disables Lasting answers.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(approvalsconfig.TransportLasting, false); err != nil {
					return "", err
				}
				return "Channel approvals now apply once only.", nil
			}})
	}
	// Unattended modes configured to ask the channel ignore Session too.
	alone := !cfg.GetBool(approvalsconfig.TransportBeside) || slices.ContainsFunc([]string{approvalsconfig.CronMode, approvalsconfig.SingleQueryMode,
		approvalsconfig.UnattendedMode}, func(key string) bool { return cfg.GetString(key) == approvalsconfig.AskChannel })
	if slices.Contains(kinds, approvalsconfig.Code) && alone {
		rest := slices.DeleteFunc(slices.Clone(kinds), func(kind string) bool { return kind == approvalsconfig.Code })
		out = append(out, security.Finding{Key: "code", Severity: security.Medium,
			Title:   "Approval channel decides whether code runs",
			About:   "Channel " + written + " solely decides whether code runs.",
			Fix:     "Remove Code from Through the channel under Advanced in /approvals.",
			Repairs: "Removes Code from Through the channel.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(approvalsconfig.TransportKinds, rest); err != nil {
					return "", err
				}
				return "Code approvals now prompt in the session.", nil
			}})
	}
	return out, nil
}

// mode reports a high-severity finding when approval prompts are disabled.
func (c checks) mode(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if approvals.Mode(cfg) != approvalsconfig.Off {
		return nil, nil
	}
	finding := security.Finding{Severity: security.High, Title: "Risky commands run without approval",
		About: "Approval mode is Never, so prompt injection from web pages, files, or chat messages can run arbitrary commands.",
		Fix:   "Set Mode to Always or Smart in /approvals."}
	_, setting, _ := cfg.Setting(approvalsconfig.Mode)
	if source, variable := cfg.Source(setting); source == config.FromFile || source == config.FromDefault {
		finding.Repairs = "Sets Mode to Always so risky commands require approval."
		finding.Repair = func(context.Context) (string, error) {
			return c.approvals.SetMode(cfg, approvalsconfig.Manual)
		}
	} else if variable != "" {
		finding.Fix = "Unset " + variable + " before starting icebath, then set Mode to Always or Smart in /approvals."
	} else if locked := cfg.Lock(approvalsconfig.Mode); locked != nil && locked.By == config.ByDeclaration {
		finding.Fix = "Set Mode to Always or Smart. " + locked.Reason()
	} else {
		finding.Fix = "Mode is managed by your administrator. Ask them to set it to Always or Smart."
	}
	return []security.Finding{finding}, nil
}

// launch reports a finding when ICEBATH_YOLO_MODE was set at startup and disables approval prompts for the profile unless overridden by a
// stricter managed policy pin.
func (c checks) launch(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !c.approvals.Launching(cfg) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.High, Title: "All sessions skip approval prompts",
		About: "icebath started with ICEBATH_YOLO_MODE set, so no session in any profile prompts before risky commands until restart.",
		Fix:   "Restart icebath without ICEBATH_YOLO_MODE, and use /yolo per session when needed."}}, nil
}

// unattended checks whether risky commands auto-approve in scheduled, one-shot, or unattended contexts.
func unattended(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	places := []struct{ key, title, where string }{
		{approvalsconfig.CronMode, "Scheduled", "scheduled jobs"},
		{approvalsconfig.SingleQueryMode, "Oneshot", "one-off queries"},
		{approvalsconfig.UnattendedMode, "Unattended", "unattended contexts such as webhooks"},
	}
	var out []security.Finding
	for _, place := range places {
		if strings.ToLower(strings.TrimSpace(cfg.GetString(place.key))) != approvalsconfig.Allow {
			continue
		}
		key := place.key
		out = append(out, security.Finding{Key: strings.TrimPrefix(place.key, approvalsconfig.Key+"."), Severity: security.Medium,
			Title:   "Risky commands auto-approve in " + place.where,
			About:   "These runs are unattended, so commands injected via webhooks or fetched pages execute without user review.",
			Fix:     "Set " + place.title + " to Deny in advanced Approvals settings.",
			Repairs: "Sets " + place.title + " to Deny.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(key, approvalsconfig.Refuse); err != nil {
					return "", err
				}
				return place.title + " set to Deny.", nil
			}})
	}
	return out, nil
}

// Commands besides the shells, PowerShell and the wrappers and package runners the shell package reads that execute arbitrary arguments,
// making wildcard allowlist entries overly broad.
var runsAnything = []string{"cmd", "cmd.exe", "eval", "python", "python3", "node", "perl", "ruby", "php", "deno", "curl", "wget",
	"osascript"}

// catchAll reports whether an allowlist pattern matches arbitrary commands.
func catchAll(pattern string) bool {
	words := strings.Fields(pattern)
	if len(words) == 0 {
		return false
	}
	if strings.Trim(pattern, "* ") == "" || strings.HasPrefix(words[0], "*") {
		return true
	}
	program := strings.ToLower(words[0][strings.LastIndexAny(words[0], `/\`)+1:])
	_, isShell := shell.ShellName(program)
	_, isPowerShell := shell.PowerShellName(program)
	_, isWrapper := shell.WrapperName(program)
	runs := isShell || isPowerShell || isWrapper || slices.Contains(runsAnything, program)
	return runs && strings.Contains(strings.Join(words[1:], " "), "*")
}

// allowlist checks for overly broad allowlist patterns.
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
		quoted[i] = `"` + entry + `"`
	}
	return []security.Finding{{Severity: security.Medium, Title: "Allowlist matches arbitrary commands",
		About: fmt.Sprintf("Allowed contains %s, which %s any command, allowing prompt injections to run unprompted.",
			strings.Join(quoted, ", "), plural(len(wide), "matches", "match")),
		Fix:     "Remove those patterns from Allowed in /approvals and allow specific commands instead.",
		Repairs: "Removes " + strings.Join(quoted, ", ") + " from Allowed.",
		Repair: func(context.Context) (string, error) {
			if _, err := c.approvals.Disallow(cfg, wide); err != nil {
				return "", err
			}
			return "Removed " + strings.Join(quoted, ", ") + " from Allowed.", nil
		}}}, nil
}

// plural returns the singular form when n is 1, or the plural form otherwise.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
