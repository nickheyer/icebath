package migrate

import (
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	corehooks "github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
)

type landers struct {
	shell *hooks.Registrant
}

// Commands another agent ran on its events, added as shell hooks of the same events, each running only once the person allows it, as
// every hook added here does
func Register(registry *migrate.Registry, shell *hooks.Registrant) {
	l := landers{shell: shell}
	registry.Register(migrate.Landers{{Kind: migrate.Hook{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// Whether the profile has a hook of the event that runs the command, as it is written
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
		return migrate.Fit{State: migrate.Refused, Why: "icebath has no hook event " + v.Event + " a command can run on."}
	case strings.TrimSpace(v.Command) == "":
		return migrate.Fit{State: migrate.Refused, Why: "It runs no command."}
	}
	title := shellconfig.PointOf(v.Event).Title
	fit := migrate.Fit{To: "Hooks › " + title, Note: "It runs once you allow it on the Hooks page, as every hook added here does."}
	if l.has(cfg, v.Event, strings.TrimSpace(v.Command)) {
		fit.State, fit.Does = migrate.Same, "A hook runs it on "+title+" already"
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

// Takes the hook the import added out again, with any consent given to it since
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
		return "The hook was gone already.", nil
	}
	return "Removed the hook " + strings.Join(landed.Parts, ", ") + ".", nil
}
