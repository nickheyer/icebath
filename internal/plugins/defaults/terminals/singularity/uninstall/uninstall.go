package uninstall

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	singularityterminal "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/singularity/terminal"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns what the profiles' Singularity sandboxes keep on this computer. The images icebath built and its own image cache with
// Apptainer's downloads are removed with the program. The overlays and other scratch folder entries outside the profile folders are
// removed with their profile's data, or with every profile's data when several profiles share them.
func (left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	var images, overlays []string
	of := map[string][]string{}
	for _, name := range names {
		made, built := singularityterminal.Made(cfg.In(name))
		for _, path := range made {
			if fsx.Within(fsx.Resolved(path), fsx.Resolved(cfg.ProfileDir(name))) {
				continue
			}
			if len(of[path]) == 0 {
				overlays = append(overlays, path)
			}
			of[path] = append(of[path], name)
		}
		for _, path := range built {
			if len(of[path]) == 0 {
				images = append(images, path)
			}
			of[path] = append(of[path], name)
		}
	}
	var out []uninstall.Leftover
	for _, path := range overlays {
		owner := ""
		if len(of[path]) == 1 {
			owner = of[path][0]
		}
		out = append(out, uninstall.Leftover{Title: "Singularity sandbox overlay", Where: path, Part: uninstall.Data, Profile: owner,
			Paths: []string{path}})
	}
	for _, path := range images {
		title := "Singularity sandbox image"
		if !strings.HasSuffix(path, ".sif") {
			title = "Singularity image cache folder"
		}
		out = append(out, uninstall.Leftover{Title: title, Where: path, Part: uninstall.Program, Paths: []string{path}})
	}
	return out
}
