package migrate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	hub "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type landers struct {
	skills *skills.Registry
	hub    *hub.Hub
}

// Register adds the skill migration lander, which stages, scans, and installs imported skills through the hub pipeline.
func Register(registry *migrate.Registry, skillset *skills.Registry, h *hub.Hub) {
	l := landers{skills: skillset, hub: h}
	registry.Register(migrate.Landers{{Kind: migrate.Skill{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// Normalizes the imported skill name into a local slug.
func name(v migrate.Skill) string {
	return migrate.Slug(v.Name, "skill")
}

// Builds a local hub adoption payload for an imported skill.
func local(v migrate.Skill, named, source string) hub.Local {
	return hub.Local{Name: named, Folder: v.Folder, Files: v.Files, Category: v.Category, Source: source}
}

// Returns the source label recorded in the lockfile and audit log.
func source(v migrate.Skill) string {
	if v.Category != "" {
		return v.Category
	}
	return "imported"
}

// Computes a content digest for an imported skill's files.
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
			fit.State, fit.Does = migrate.Same, "Skill "+named+" already matches the source files"
			return fit
		}
	}
	looked, err := l.hub.Adopt(ctx, scope, local(v, named, source(v)), false, true, nil)
	switch {
	case err != nil:
		return migrate.Fit{State: migrate.Refused, Why: "Scan failed: " + err.Error()}
	case looked.Outcome == hub.Failed && !looked.Asks:
		return migrate.Fit{State: migrate.Refused, Why: looked.Why}
	case looked.Asks:
		fit.Ask = looked.Why
	}
	if there {
		fit.State, fit.Held = migrate.Differs, "existing skill "+named+" with different files in "+fsx.Tilde(held)
		fit.Does, fit.Settles = "Replaces skill "+named+" with the imported copy", []migrate.Settle{migrate.Replace, migrate.Rename}
		return fit
	}
	fit.State, fit.Does = migrate.Fresh, "Installs skill "+named
	return fit
}

// Returns an unused skill name derived from named.
func free(scope *skills.Scope, named string) string {
	candidate := named + "-imported"
	for n := 2; ; n++ {
		if _, taken := scope.Find(candidate); !taken {
			return candidate
		}
		candidate = named + "-imported-" + strconv.Itoa(n)
	}
}

// Returns the backup path where a replaced skill is moved before import.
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
			// Skills from external folders remain untouched; the profile copy takes precedence.
			landed.Did = migrate.Replaced
		default:
			// Back up the existing profile skill so undo can restore it.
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
			err = errors.New("Skill installation failed.")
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
	landed.Said = "Installed skill " + named + " at " + fsx.Tilde(adopted.Dir) + " (scan: " + adopted.Verdict + ")."
	return landed, nil
}

// Uninstalls an imported skill and restores any replaced skill if unmodified.
func (l landers) undo(ctx context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	scope := l.skills.Scope(cfg, "")
	dir, there := scope.Find(landed.Name)
	if !there {
		return "Skill " + landed.Name + " was already removed.", nil
	}
	if migrate.TreeDigest(dir, ".git", "node_modules", "__pycache__", ".venv") != landed.Digest {
		return "Skill " + landed.Name + " was modified after import and was left untouched.", nil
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
		return "Restored the previous " + landed.Name + " skill.", nil
	}
	return "Removed skill " + landed.Name + ".", nil
}
