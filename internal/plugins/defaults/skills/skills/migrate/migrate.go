package migrate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	hub "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type landers struct {
	skills *skills.Registry
	hub    *hub.Hub
}

// Skills of another agent's setup, brought in through the pipeline a skill from the hub goes through: set aside, scanned with the guard of
// the hub as a skill of the community, then placed and recorded. One the scan finds risky patterns in comes only when the user takes it
func Register(registry *migrate.Registry, skillset *skills.Registry, h *hub.Hub) {
	l := landers{skills: skillset, hub: h}
	registry.Register(migrate.Landers{{Kind: migrate.Skill{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// What the skill is called here, made of what it is called there
func name(v migrate.Skill) string {
	return migrate.Slug(v.Name, "skill")
}

// The skill as the hub takes a skill of this computer, under the name given
func local(v migrate.Skill, named, source string) hub.Local {
	return hub.Local{Name: named, Folder: v.Folder, Files: v.Files, Category: v.Category, Source: source}
}

// Program a skill comes from, as the lock and the audit name its source: the category it goes in, otherwise imported
func source(v migrate.Skill) string {
	if v.Category != "" {
		return v.Category
	}
	return "imported"
}

// Sums up the files of a skill as the thing makes them, which a skill the profile holds is compared with
func digest(v migrate.Skill) string {
	if v.Folder != "" {
		return migrate.TreeDigest(v.Folder, ".git", "node_modules", "__pycache__", ".venv")
	}
	return migrate.FilesDigest(v.Files)
}

func (l landers) plan(ctx context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Skill)
	named := name(v)
	scope := l.skills.Scope(cfg, "")
	held, there := scope.Find(named)
	fit := migrate.Fit{To: "Skills › " + strings.Trim(v.Category+"/"+named, "/")}
	if there {
		fit.Digest = migrate.TreeDigest(held, ".git", "node_modules", "__pycache__", ".venv")
		if fit.Digest == digest(v) {
			fit.State, fit.Does = migrate.Same, "The skill "+named+" holds the same files already"
			return fit
		}
	}
	looked, err := l.hub.Adopt(ctx, scope, local(v, named, source(v)), false, true, nil)
	switch {
	case err != nil:
		return migrate.Fit{State: migrate.Refused, Why: "It could not be scanned: " + err.Error()}
	case looked.Outcome == hub.Failed && !looked.Asks:
		return migrate.Fit{State: migrate.Refused, Why: looked.Why}
	case looked.Asks:
		fit.Ask = looked.Why
	}
	if there {
		fit.State, fit.Held = migrate.Differs, "a skill "+named+" with other files, in "+fsx.Tilde(held)
		fit.Does, fit.Settles = "Puts the skill "+named+" as it is there", []migrate.Settle{migrate.Replace, migrate.Rename}
		return fit
	}
	fit.State, fit.Does = migrate.Fresh, "Adds the skill "+named
	return fit
}

// A name of the skill no skill of the profile has: the name and imported, then numbered
func free(scope *skills.Scope, named string) string {
	candidate := named + "-imported"
	for n := 2; ; n++ {
		if _, taken := scope.Find(candidate); !taken {
			return candidate
		}
		candidate = named + "-imported-" + strconv.Itoa(n)
	}
}

// Folder a skill the import replaces is kept in until the import is taken back, beside the hub's own files
func aside(scope *skills.Scope, named string) string {
	return filepath.Join(scope.Dir(), ".hub", "replaced", time.Now().UTC().Format("20060102T150405")+"-"+named)
}

func (l landers) land(ctx context.Context, cfg *config.Config, thing migrate.Thing, settle migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Skill)
	scope := l.skills.Scope(cfg, "")
	named := name(v)
	landed := migrate.Landed{Did: migrate.Added}
	held, there := scope.Find(named)
	kept := ""
	if there {
		switch {
		case settle == migrate.Rename:
			named, landed.Did = free(scope, named), migrate.Renamed
		case scope.ExternalPath(held):
			// A skill of an extra folder belongs to others and stays where it is: the profile's own copy is found before it
			landed.Did = migrate.Replaced
		default:
			// What the profile held is set aside, so taking the import back puts it in place again
			kept = aside(scope, named)
			if err := os.MkdirAll(filepath.Dir(kept), 0o700); err != nil {
				return migrate.Landed{}, err
			}
			if err := os.Rename(held, kept); err != nil {
				return migrate.Landed{}, err
			}
			landed.Did, landed.Before = migrate.Replaced, map[string]any{"dir": held, "kept": kept}
		}
	}
	adopted, err := l.hub.Adopt(ctx, scope, local(v, named, source(v)), true, false, nil)
	if err == nil && adopted.Outcome != hub.Installed {
		err = errors.New(adopted.Why)
		if adopted.Why == "" {
			err = errors.New("The skill was not installed.")
		}
	}
	if err != nil {
		if kept != "" {
			os.Rename(kept, held)
		}
		return migrate.Landed{}, err
	}
	landed.Name = named
	landed.Parts = []string{adopted.Dir}
	landed.Digest = migrate.TreeDigest(adopted.Dir, ".git", "node_modules", "__pycache__", ".venv")
	landed.Said = "Added the skill " + named + " in " + fsx.Tilde(adopted.Dir) + ", scanned: " + adopted.Verdict + "."
	return landed, nil
}

// Uninstalls a skill the import added, putting back the one it replaced, unless it changed since
func (l landers) undo(ctx context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	scope := l.skills.Scope(cfg, "")
	dir, there := scope.Find(landed.Name)
	if !there {
		return "The skill " + landed.Name + " was gone already.", nil
	}
	if migrate.TreeDigest(dir, ".git", "node_modules", "__pycache__", ".venv") != landed.Digest {
		return "The skill " + landed.Name + " changed since, so it stays as it is.", nil
	}
	if _, _, err := l.hub.Uninstall(ctx, scope, landed.Name); err != nil {
		return "", err
	}
	before, _ := landed.Before.(map[string]any)
	kept, _ := before["kept"].(string)
	original, _ := before["dir"].(string)
	if kept != "" && original != "" && fsx.IsDir(kept) {
		if err := os.Rename(kept, original); err != nil {
			return "", err
		}
		return "Put back the skill " + landed.Name + " the import replaced.", nil
	}
	return "Removed the skill " + landed.Name + ".", nil
}
