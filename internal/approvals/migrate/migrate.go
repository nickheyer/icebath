package migrate

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
)

type landers struct {
	approvals *approvals.Approvals
}

// Register adds approval rule migration landers.
func Register(host *migrate.Migrate, ap *approvals.Approvals) {
	l := landers{approvals: ap}
	host.Register(migrate.Landers{{Kind: migrate.Rule{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// list returns the config key and UI section for a migrated rule.
func list(v migrate.Rule) (string, string) {
	if v.Deny {
		return approvalsconfig.Deny, "Approvals › Blocked always"
	}
	return approvalsconfig.Allowlist, "Approvals › Allowed"
}

func (l landers) plan(_ context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Rule)
	pattern := strings.TrimSpace(v.Pattern)
	if pattern == "" {
		return migrate.Fit{State: migrate.Refused, Why: "Missing command pattern."}
	}
	key, where := list(v)
	fit := migrate.Fit{To: where}
	if slices.Contains(cfg.GetStringSlice(key), pattern) {
		fit.State, fit.Does = migrate.Same, "Already listed"
		return fit
	}
	fit.State = migrate.Fresh
	if v.Deny {
		fit.Does = "Always blocks " + pattern + ", even when approvals are off"
		return fit
	}
	fit.Does = "Allows " + pattern + " without prompting"
	if other := approvalsconfig.Deny; slices.Contains(cfg.GetStringSlice(other), pattern) {
		fit.Note = "Also listed under blocked commands, which takes precedence over the allowlist."
	}
	return fit
}

func (l landers) land(_ context.Context, cfg *config.Config, thing migrate.Thing, _ migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Rule)
	pattern := strings.TrimSpace(v.Pattern)
	var added []string
	var err error
	if v.Deny {
		added, err = l.approvals.Forbid(cfg, []string{pattern})
	} else {
		added, _, err = l.approvals.Allow(cfg, []string{pattern})
	}
	if err != nil {
		return migrate.Landed{}, err
	}
	key, where := list(v)
	said := "Added " + pattern + " to " + where + "."
	if len(added) == 0 {
		said = pattern + " is already in " + where + "."
	}
	return migrate.Landed{Did: migrate.Merged, Name: key, Parts: added, Said: said}, nil
}

// undo removes rules added during migration unless already removed.
func (l landers) undo(_ context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	if len(landed.Parts) == 0 {
		return "Rule existed before the import and was kept.", nil
	}
	var removed bool
	var err error
	if landed.Name == approvalsconfig.Deny {
		removed, err = l.approvals.Unforbid(cfg, landed.Parts)
	} else {
		removed, err = l.approvals.Disallow(cfg, landed.Parts)
	}
	switch {
	case err != nil:
		return "", err
	case !removed:
		return strings.Join(landed.Parts, ", ") + " was already removed.", nil
	}
	return "Removed " + strings.Join(landed.Parts, ", ") + " from the list.", nil
}
