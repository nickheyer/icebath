package migrate

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	corehooks "github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
)

type landers struct {
	shell *hooks.Registrant
}

// Register registers migration handlers for importing shell hooks into the profile.
func Register(registry *migrate.Registry, shell *hooks.Registrant) {
	l := landers{shell: shell}
	registry.Register(migrate.Landers{{Kind: migrate.Hook{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// has reports whether the profile already configures command for event.
func (l landers) has(cfg *config.Config, event, command string) bool {
	return slices.ContainsFunc(l.shell.Configured(cfg), func(spec hooks.Spec) bool {
		return spec.Event == event && (spec.Written == command || spec.Command == command)
	})
}

func (l landers) plan(_ context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Hook)
	point, known := corehooks.PointOf(v.Event)
	switch {
	case !known || point.NoShell:
		return migrate.Fit{State: migrate.Refused, Why: "icebath has no shell hook event named " + v.Event + "."}
	case strings.TrimSpace(v.Command) == "":
		return migrate.Fit{State: migrate.Refused, Why: "Hook command is empty."}
	}
	title := shellconfig.PointOf(v.Event).Title
	fit := migrate.Fit{To: "Hooks › " + title, Note: "Imported hooks run once approved with " + hooks.Slash("allow", v.Event,
		strings.TrimSpace(v.Command)) + "."}
	if l.has(cfg, v.Event, strings.TrimSpace(v.Command)) {
		fit.State, fit.Does = migrate.Same, "Already configured on "+title
		return fit
	}
	fit.State, fit.Does = migrate.Fresh, "Runs "+strings.TrimSpace(v.Command)+" on "+title
	if v.Matcher != "" {
		fit.Does += ", for " + v.Matcher
	}
	return fit
}

func (l landers) land(_ context.Context, cfg *config.Config, thing migrate.Thing, _ migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Hook)
	command := strings.TrimSpace(v.Command)
	said, err := l.shell.AddHook(cfg, hooks.Hook{Event: v.Event, Command: command, Matcher: v.Matcher, Timeout: v.Timeout}, false)
	if err != nil {
		return migrate.Landed{}, err
	}
	return migrate.Landed{Did: migrate.Added, Name: v.Event, Parts: []string{command}, Said: said}, nil
}

// undo removes hooks added by this migration along with their allowlist entries.
func (l landers) undo(_ context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	removed := 0
	for _, command := range landed.Parts {
		n, err := l.shell.Remove(cfg, landed.Name, command)
		if err != nil {
			return "", err
		}
		removed += n
	}
	if removed == 0 {
		return "Hook was already removed.", nil
	}
	return "Removed hook " + strings.Join(landed.Parts, ", ") + ".", nil
}
