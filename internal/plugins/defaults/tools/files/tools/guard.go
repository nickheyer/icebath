package tools

import (
	"path/filepath"
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// autoRunPath matches deferred execution and persistence paths that require interactive user approval before writing.
var autoRunPath = regexp.MustCompile(`(?i)(^|/)(\.bashrc|\.bash_profile|\.bash_login|\.bash_logout|\.profile|\.zshrc|\.zshenv|\.zprofile|\.zlogin|` +
	`\.zlogout|\.kshrc|\.mkshrc|\.cshrc|\.tcshrc|\.login|\.logout|\.envrc|bash\.bashrc|profile(\.d/[^/]+)?|config\.fish|conf\.d/[^/]+\.fish|` +
	`[^/]*profile\.ps1|\.git/(hooks/[^/]+|config)|cron\.(d|daily|hourly|weekly|monthly)/[^/]+|crontab|spool/cron/.+|crontabs/.+)$`)

// Unwritable returns a refusal reason for host paths blocked for all external writers (protected system or credential files, paths
// outside writable roots, icebath config files, or locked skills). Interactive approval paths are handled by Approval.
func (r *registrant) Unwritable(cfg *config.Config, path string) string {
	o := &ops{r: r, cfg: cfg, host: true}
	resolved := o.resolve(path)
	if refusal := o.denied(path, "Write", true); refusal != "" {
		return refusal
	}
	if refusal := o.denied(resolved, "Write", false); refusal != "" {
		return refusal
	}
	return o.sensitive(path, resolved)
}

// Approval returns the approval risk key and file category noun for host paths requiring user confirmation (agent instructions, SSH
// config, home shell startup files, or auto-run files), or ("", "") when no approval is required.
func (r *registrant) Approval(cfg *config.Config, path string) (risk, noun string) {
	o := &ops{r: r, cfg: cfg, host: true}
	resolved := o.resolve(path)
	if o.instructionFile(path, resolved) != "" {
		return instructionsRisk, "protected agent instruction file"
	}
	if at := o.asked(path, resolved); at >= 0 {
		return askedWrites[at].risk, askedWrites[at].noun
	}
	if kind := o.actsLaterPath(path, resolved); kind != "" {
		return autoRunRisk, kind
	}
	return "", ""
}

// actsLaterPath returns the kind of file raw or resolved is when something runs it later (an icebath hook, a user service unit or
// launch agent, a file the shell reads through BASH_ENV or ENV, a git config, a cron entry or a shell startup file), or "".
func (o *ops) actsLaterPath(raw, resolved string) string {
	candidates := []string{o.lexical(raw), o.canonical(resolved)}
	for _, dir := range o.icebath() {
		hooksDir := fsx.Fold(fsx.Resolved(filepath.Join(dir, "hooks")))
		for _, c := range candidates {
			if fsx.Within(fsx.Fold(c), hooksDir) {
				return "icebath hook file"
			}
		}
	}
	var serviceDirs []string
	for _, home := range o.homes(raw) {
		serviceDirs = append(serviceDirs,
			filepath.Join(home, "Library", "LaunchAgents"),
			filepath.Join(home, ".config", "systemd", "user"),
			filepath.Join(home, ".local", "share", "systemd", "user"),
		)
	}
	if xdg := strings.TrimSpace(o.cfg.Getenv("XDG_CONFIG_HOME")); xdg != "" && filepath.IsAbs(xdg) {
		serviceDirs = append(serviceDirs, filepath.Join(xdg, "systemd", "user"))
	}
	serviceDirs = append(serviceDirs, "/Library/LaunchAgents", "/Library/LaunchDaemons", "/etc/systemd/user",
		"/usr/local/lib/systemd/user", "/usr/lib/systemd/user", "/lib/systemd/user")
	for _, svc := range serviceDirs {
		folded := fsx.Fold(fsx.Resolved(svc))
		for _, c := range candidates {
			if fsx.Within(fsx.Fold(c), folded) {
				return "service or launch agent file"
			}
		}
	}
	for _, name := range []string{"BASH_ENV", "ENV"} {
		if value := strings.TrimSpace(o.cfg.Getenv(name)); value != "" {
			target := fsx.Fold(fsx.Resolved(o.hostTilde(value)))
			for _, c := range candidates {
				if fsx.Fold(c) == target {
					return name + " startup file"
				}
			}
		}
	}
	for _, c := range candidates {
		if autoRunPath.MatchString(strings.ReplaceAll(c, `\`, "/")) {
			return "automatically executed file"
		}
	}
	return ""
}

// Unreadable checks whether external plugin reads from a host path are blocked by path guards.
func (r *registrant) Unreadable(cfg *config.Config, path string) string {
	o := &ops{r: r, cfg: cfg, host: true}
	return o.readBlock(path, o.resolve(path))
}
