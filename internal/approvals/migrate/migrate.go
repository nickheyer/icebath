package migrate

import (
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
)

type landers struct {
	approvals *approvals.Approvals
}

// Commands another agent ran without asking, added to the allowlist, and those it never ran, added to the commands blocked always
func Register(host *migrate.Migrate, ap *approvals.Approvals) {
	l := landers{approvals: ap}
	host.Register(migrate.Landers{{Kind: migrate.Rule{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// Key of the list a rule goes in, and the list as a person finds it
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
		return migrate.Fit{State: migrate.Refused, Why: "It names no command."}
	}
	key, where := list(v)
	fit := migrate.Fit{To: where}
	if slices.Contains(cfg.GetStringSlice(key), pattern) {
		fit.State, fit.Does = migrate.Same, "It is listed already"
		return fit
	}
	fit.State = migrate.Fresh
	if v.Deny {
		fit.Does = "Blocks " + pattern + " always, even when approvals are off"
		return fit
	}
	fit.Does = "Lets " + pattern + " run without asking"
	if other := approvalsconfig.Deny; slices.Contains(cfg.GetStringSlice(other), pattern) {
		fit.Note = "It is blocked always too, which wins over the allowlist."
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
		said = pattern + " was in " + where + " already."
	}
	return migrate.Landed{Did: migrate.Merged, Name: key, Parts: added, Said: said}, nil
}

// Takes out of its list what the import added there, unless it is gone already
func (l landers) undo(_ context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	if len(landed.Parts) == 0 {
		return "It was listed before the import, so it stays.", nil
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
		return strings.Join(landed.Parts, ", ") + " was gone already.", nil
	}
	return "Took " + strings.Join(landed.Parts, ", ") + " out of the list again.", nil
}
