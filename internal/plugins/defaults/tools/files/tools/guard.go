package tools

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Unwritable checks whether external plugin writes to a host path are blocked by path guards or interactive approval rules.
func (r *registrant) Unwritable(cfg *config.Config, path string) string {
	o := &ops{r: r, cfg: cfg, host: true}
	if refusal := o.denied(path, "Write", false); refusal != "" {
		return refusal
	}
	if at := o.asked(path, path); at >= 0 {
		return "Write denied: '" + path + "' is a user " + askedWrites[at].noun + " and requires interactive approval."
	}
	return ""
}

// Unreadable checks whether external plugin reads from a host path are blocked by path guards.
func (r *registrant) Unreadable(cfg *config.Config, path string) string {
	o := &ops{r: r, cfg: cfg, host: true}
	return o.readBlock(path, fsx.Resolved(o.hostTilde(path)))
}
