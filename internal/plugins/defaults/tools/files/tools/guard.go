package tools

import (
	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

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
		if at == 2 {
			if kind := o.actsLaterPath(path, resolved); kind != "" {
				return autoRunRisk, kind
			}
		}
		return askedWrites[at].risk, askedWrites[at].noun
	}
	return "", ""
}

// actsLaterPath returns the kind of file raw or resolved is when something runs it later (an icebath hook, a user service unit or
// launch agent, a file the shell reads through BASH_ENV or ENV, a git config, a cron entry, or a shell startup file), or "".
func (o *ops) actsLaterPath(raw, resolved string) string {
	return approvals.ActsLaterPath(o.cfg, o.homes(raw), o.icebath(), o.lexical(raw), o.canonical(resolved))
}

// Unreadable checks whether external plugin reads from a host path are blocked by path guards.
func (r *registrant) Unreadable(cfg *config.Config, path string) string {
	o := &ops{r: r, cfg: cfg, host: true}
	return o.readBlock(path, o.resolve(path))
}
