package tools

import (
	"path/filepath"
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// autoRunPath matches deferred execution and persistence locations that external unprompted writers must never modify.
var autoRunPath = regexp.MustCompile(`(?i)(^|/)(\.bashrc|\.bash_profile|\.bash_login|\.bash_logout|\.profile|\.zshrc|\.zshenv|\.zprofile|\.zlogin|` +
	`\.zlogout|\.kshrc|\.mkshrc|\.cshrc|\.tcshrc|\.login|\.logout|\.envrc|bash\.bashrc|profile(\.d/[^/]+)?|config\.fish|conf\.d/[^/]+\.fish|` +
	`[^/]*profile\.ps1|\.git/(hooks/[^/]+|config)|cron\.(d|daily|hourly|weekly|monthly)/[^/]+|crontab|spool/cron/.+|crontabs/.+)$`)

// Unwritable checks whether external plugin writes to a host path are blocked by path guards or interactive approval rules.
func (r *registrant) Unwritable(cfg *config.Config, path string) string {
	o := &ops{r: r, cfg: cfg, host: true}
	resolved := o.resolve(path)
	if refusal := o.denied(path, "Write", true); refusal != "" {
		return refusal
	}
	if refusal := o.denied(resolved, "Write", false); refusal != "" {
		return refusal
	}
	if refusal := o.sensitive(path, resolved); refusal != "" {
		return refusal
	}
	if label := o.instructionFile(path, resolved); label != "" {
		return "Write denied: '" + path + "' is a protected agent instruction file (" + label + ") and requires interactive approval."
	}
	if reason := o.actsLaterPath(path, resolved); reason != "" {
		return reason
	}
	if at := o.asked(path, resolved); at >= 0 {
		return "Write denied: '" + path + "' is a user " + askedWrites[at].noun + " and requires interactive approval."
	}
	return ""
}

// actsLaterPath refuses unprompted writes to auto-executed hooks, user service units, launch agents, git configs, and shell startup files.
func (o *ops) actsLaterPath(raw, resolved string) string {
	candidates := []string{o.lexical(raw), o.canonical(resolved)}
	for _, dir := range o.icebath() {
		hooksDir := fsx.Fold(fsx.Resolved(filepath.Join(dir, "hooks")))
		for _, c := range candidates {
			if fsx.Within(fsx.Fold(c), hooksDir) {
				return "Write denied: '" + raw + "' is inside an icebath hooks directory and cannot be modified without approval."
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
				return "Write denied: '" + raw + "' is a persistent service or launch agent file and cannot be modified."
			}
		}
	}
	for _, name := range []string{"BASH_ENV", "ENV"} {
		if value := strings.TrimSpace(o.cfg.Getenv(name)); value != "" {
			target := fsx.Fold(fsx.Resolved(o.hostTilde(value)))
			for _, c := range candidates {
				if fsx.Fold(c) == target {
					return "Write denied: '" + raw + "' is executed automatically via " + name + "."
				}
			}
		}
	}
	for _, c := range candidates {
		if autoRunPath.MatchString(strings.ReplaceAll(c, `\`, "/")) {
			return "Write denied: '" + raw + "' is an automatically executed hook, git configuration, cron, or startup file."
		}
	}
	return ""
}

// Unreadable checks whether external plugin reads from a host path are blocked by path guards.
func (r *registrant) Unreadable(cfg *config.Config, path string) string {
	o := &ops{r: r, cfg: cfg, host: true}
	return o.readBlock(path, o.resolve(path))
}
