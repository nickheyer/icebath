package models

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// programFor is the cache duration for resolving CLI binaries and credential files.
const programFor = 2 * time.Second

// identity returns a non-secret fingerprint of the route's launched program, API mode, region, project, headers, query params, and credentials.
func (m *Models) identity(cfg *config.Config, route provider.Route) string {
	parts, _ := m.program(cfg, route)
	parts = append(parts, "mode="+string(route.Mode), "region="+route.Region, "project="+route.Project)
	// Sort header names case-insensitively while preserving distinct case variants.
	names := slices.SortedFunc(maps.Keys(route.Headers), func(a, b string) int {
		return cmp.Or(strings.Compare(strings.ToLower(a), strings.ToLower(b)), strings.Compare(a, b))
	})
	for _, name := range names {
		parts = append(parts, "header:"+strings.ToLower(name)+"="+route.Headers[name])
	}
	if route.Sign == nil && route.Provider != "" {
		if query := provider.QueryOf(cfg.View(providerconfig.Key).View(route.Provider)); len(query) > 0 {
			parts = append(parts, "query="+query.Encode())
		}
	}
	if who := strings.TrimSpace(route.Identity); who != "" {
		parts = append(parts, "who="+who)
	} else {
		parts = append(parts, "key="+fingerprint(strings.TrimSpace(route.APIKey)))
	}
	return fingerprint(strings.Join(parts, "|"))
}

// program collects identifying inputs for a route that launches a subprocess, returning false if none applies.
func (m *Models) program(cfg *config.Config, route provider.Route) ([]string, bool) {
	if route.Mode != provider.ModeACP && route.Command == "" && m.Spec(route).ProcessCommand == "" {
		return nil, false
	}
	instance := m.launcher(cfg, route)
	spec := instance.Spec
	var parts []string
	for _, name := range append(slices.Clone(spec.ProcessCommandEnvVars), spec.ProcessArgsEnvVar) {
		if name != "" {
			value, _ := cfg.LookupEnv(name)
			parts = append(parts, name+"="+value)
		}
	}
	// Explicit route commands override provider defaults.
	command, args, failure := route.Command, route.Args, error(nil)
	if command == "" {
		command, args, failure = instance.Launch(cfg.LookupEnv)
	}
	parts = append(parts, "command="+command)
	if failure != nil {
		parts = append(parts, "args-error="+failure.Error())
	} else {
		parts = append(parts, "args="+strings.Join(args, "\x00"))
	}
	// Expand catalog credential paths using the profile's environment.
	var files []string
	for _, file := range spec.CatalogFiles {
		if file = strings.TrimSpace(file); file != "" {
			files = append(files, fsx.ExpandFrom(file, cfg.Getenv))
		}
	}
	key := strings.Join(append([]string{command, os.Expand(command, cfg.Getenv), fsx.ExpandFrom("~", cfg.Getenv), os.Getenv("PATH"),
		os.Getenv("PATHEXT")}, files...), "\x00")
	found := m.of(cfg).programs.Get(context.Background(), key, false, func(context.Context) ([]string, time.Duration) {
		return located(command, cfg.LookupEnv, files), programFor
	})
	return append(parts, found...), true
}

// launcher resolves the provider instance or spec responsible for launching the route's subprocess.
func (m *Models) launcher(cfg *config.Config, route provider.Route) provider.Instance {
	if instance, ok := m.providers.Instance(cfg, route.Provider); ok {
		return instance
	}
	spec, ok := m.providers.RouteSpec(route)
	if !ok && route.Spec == "" {
		spec, ok = m.providers.Spec(route.Provider)
	}
	if !ok {
		return provider.Instance{}
	}
	view := cfg.View(providerconfig.Key).View(spec.Name)
	if route.Resolved == nil && spec.Resolve != nil {
		spec = spec.Resolve(spec, view)
	}
	return provider.Instance{ID: spec.Name, Spec: spec, Known: true, Settings: view}
}

// located resolves the binary path and version plus state metadata for each credential file.
func located(command string, lookup func(name string) (string, bool), files []string) []string {
	binary := ""
	if found, ok := provider.Locate(command, lookup); ok {
		if real, err := filepath.EvalSymlinks(found); err == nil {
			if whole, err := filepath.Abs(real); err == nil {
				real = whole
			}
			binary = real + "@" + fsx.Version(real)
		}
	}
	parts := []string{"binary=" + binary}
	for _, path := range files {
		parts = append(parts, path+"@"+signedIn(path))
	}
	return parts
}

// signedIn returns a version and content digest for a credential file, or "missing" or the stat error.
func signedIn(path string) string {
	_, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "missing"
	case err != nil:
		return err.Error()
	}
	version := fsx.Version(path)
	digest, err := fsx.Digest(path)
	if err != nil {
		return err.Error()
	}
	return version + ":" + digest
}
