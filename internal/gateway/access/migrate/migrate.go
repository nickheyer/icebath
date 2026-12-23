package migrate

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
)

type landers struct {
	access *access.Access
}

// Register registers migration landers that import allowed chat app users.
func Register(host *migrate.Migrate, ga *access.Access) {
	l := landers{access: ga}
	host.Register(migrate.Landers{{Kind: migrate.Person{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// app returns the matching chat app, or false if unavailable in this build.
func (l landers) app(cfg *config.Config, name string) (access.App, bool) {
	apps := l.access.Apps(cfg)
	at := slices.IndexFunc(apps, func(app access.App) bool { return strings.EqualFold(app.Name, name) })
	if at < 0 {
		return access.App{}, false
	}
	return apps[at], true
}

// among reports whether id appears for app in people.
func among(people []access.Person, app, id string) bool {
	return slices.ContainsFunc(people, func(p access.Person) bool { return strings.EqualFold(p.Platform, app) && p.User == id })
}

func (l landers) plan(_ context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Person)
	app, ok := l.app(cfg, v.App)
	switch {
	case !ok:
		return migrate.Fit{State: migrate.Refused, Why: "This build of icebath does not include a chat app named " + v.App + "."}
	case app.Shape.Trusted:
		return migrate.Fit{State: migrate.Refused, Why: app.Title + " allows anyone who reaches the bot, so it has no user list."}
	case strings.TrimSpace(v.ID) == "" || v.ID == "*":
		return migrate.Fit{State: migrate.Refused, Why: "User ID is empty, and wildcard open access is not imported."}
	}
	approved, blocked, err := l.access.People(cfg)
	if err != nil {
		return migrate.Fit{State: migrate.Refused, Why: "Cannot read profile approved users: " + err.Error()}
	}
	fit := migrate.Fit{To: "Allowed users › " + app.Title}
	switch {
	case among(approved, app.Name, v.ID) || slices.Contains(l.access.Listed(cfg, app.Name), v.ID):
		fit.State, fit.Does = migrate.Same, "Already allowed"
	case among(blocked, app.Name, v.ID):
		fit.State, fit.Held, fit.Settles = migrate.Differs, "currently blocked", []migrate.Settle{migrate.Replace}
		fit.Does = "Allows " + v.ID + " to message the bot on " + app.Title
	default:
		fit.State, fit.Does = migrate.Fresh, "Allows "+v.ID+" to message the bot on "+app.Title
	}
	if !app.On {
		fit.Note = app.Title + " is not configured in this profile yet. Access will apply once it is."
	}
	return fit
}

func (l landers) land(ctx context.Context, cfg *config.Config, thing migrate.Thing, _ migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Person)
	app, ok := l.app(cfg, v.App)
	if !ok {
		return migrate.Landed{}, errors.New("This build of icebath does not include a chat app named " + v.App + ".")
	}
	person, err := l.access.Add(ctx, cfg, app.Name, v.ID, v.Name)
	if err != nil {
		return migrate.Landed{}, err
	}
	return migrate.Landed{Did: migrate.Added, Name: app.Name, Parts: []string{person.User},
		Said: "Allowed " + person.User + " to message the bot on " + app.Title + "."}, nil
}

// undo revokes access granted during import unless another rule still grants it.
func (l landers) undo(ctx context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	var said []string
	for _, id := range landed.Parts {
		revoked, err := l.access.Revoke(ctx, cfg, landed.Name, id)
		if err != nil {
			return "", err
		}
		line := "Revoked messaging access on " + landed.Name + " for " + id + "."
		if revoked.Still != "" {
			line += " " + revoked.Still
		}
		said = append(said, line)
	}
	return strings.Join(said, " "), nil
}
