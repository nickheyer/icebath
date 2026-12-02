package migrate

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/migrate"
)

type landers struct {
	access *access.Access
}

// People another agent let write to it on a chat app, let in on the same app here as a person approved
func Register(host *migrate.Migrate, ga *access.Access) {
	l := landers{access: ga}
	host.Register(migrate.Landers{{Kind: migrate.Person{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// The chat app of the name, false for one this build has none of
func (l landers) app(cfg *config.Config, name string) (access.App, bool) {
	apps := l.access.Apps(cfg)
	at := slices.IndexFunc(apps, func(app access.App) bool { return strings.EqualFold(app.Name, name) })
	if at < 0 {
		return access.App{}, false
	}
	return apps[at], true
}

// Whether one of the people is the id on the app
func among(people []access.Person, app, id string) bool {
	return slices.ContainsFunc(people, func(p access.Person) bool { return strings.EqualFold(p.Platform, app) && p.User == id })
}

func (l landers) plan(_ context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Person)
	app, ok := l.app(cfg, v.App)
	switch {
	case !ok:
		return migrate.Fit{State: migrate.Refused, Why: "This build of icebath has no chat app named " + v.App + "."}
	case app.Shape.Trusted:
		return migrate.Fit{State: migrate.Refused, Why: app.Title + " lets in whoever reaches the bot there, so it lists nobody."}
	case strings.TrimSpace(v.ID) == "" || v.ID == "*":
		return migrate.Fit{State: migrate.Refused, Why: "It names no person, and letting everyone in is not brought over."}
	}
	approved, blocked, err := l.access.People(cfg)
	if err != nil {
		return migrate.Fit{State: migrate.Refused, Why: "The people of the profile can't be read: " + err.Error()}
	}
	fit := migrate.Fit{To: "Who may write › " + app.Title}
	switch {
	case among(approved, app.Name, v.ID) || slices.Contains(l.access.Listed(cfg, app.Name), v.ID):
		fit.State, fit.Does = migrate.Same, "They may write there already"
	case among(blocked, app.Name, v.ID):
		fit.State, fit.Held, fit.Settles = migrate.Differs, "they are blocked there", []migrate.Settle{migrate.Replace}
		fit.Does = "Lets " + v.ID + " write to the bot on " + app.Title
	default:
		fit.State, fit.Does = migrate.Fresh, "Lets "+v.ID+" write to the bot on "+app.Title
	}
	if !app.On {
		fit.Note = app.Title + " is not set up in this profile yet; they may write once it is."
	}
	return fit
}

func (l landers) land(ctx context.Context, cfg *config.Config, thing migrate.Thing, _ migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Person)
	app, ok := l.app(cfg, v.App)
	if !ok {
		return migrate.Landed{}, errors.New("This build of icebath has no chat app named " + v.App + ".")
	}
	person, err := l.access.Add(ctx, cfg, app.Name, v.ID, v.Name)
	if err != nil {
		return migrate.Landed{}, err
	}
	return migrate.Landed{Did: migrate.Added, Name: app.Name, Parts: []string{person.User},
		Said: "Let " + person.User + " write to the bot on " + app.Title + "."}, nil
}

// Takes back the leave the import gave, unless the person was let in otherwise since
func (l landers) undo(ctx context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	var said []string
	for _, id := range landed.Parts {
		revoked, err := l.access.Revoke(ctx, cfg, landed.Name, id)
		if err != nil {
			return "", err
		}
		line := "Took back the leave of " + id + " to write on " + landed.Name + "."
		if revoked.Still != "" {
			line += " " + revoked.Still
		}
		said = append(said, line)
	}
	return strings.Join(said, " "), nil
}
