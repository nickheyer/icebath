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

// programFor is how long what a program's name resolves to on this computer, and the version of each file it keeps its sign-in in, stand
// before they are looked at again: the time the ACP transport keeps a lookup of a program, so a program installed or signed in to while a
// page is open is seen within seconds
const programFor = 2 * time.Second

// identity returns what the route's listing depends on beyond its provider, kind, address and account, as a digest that reveals no
// secret: for a route that runs a program, the parts program gives; then the route's API, region, project, headers and Query parameters,
// and who its credential signs in as, or the command its key comes from, otherwise a digest of its key
func (m *Models) identity(cfg *config.Config, route provider.Route) string {
	parts, _ := m.program(cfg, route)
	parts = append(parts, "mode="+string(route.Mode), "region="+route.Region, "project="+route.Project)
	// A header is named in any case, so the names are sorted and written in lower case, and two spellings of one name each keep a part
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

// program returns the parts of a route that runs a program, false for one that runs none, in a fixed order: the value of each variable
// that may choose the program or its arguments, unset ones included; the program and the arguments a launch takes, or why the arguments
// can't be read; the file the program's name resolves to on this process's search path with every link followed, and its version; then
// the version and the digest of each file the kind names as holding the program's sign-in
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
	// A route that names its own program runs that, whatever its provider would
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
	// The program runs with the profile's environment, so a file of its sign-in under the home folder is under the HOME of that environment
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

// launcher returns the provider whose program the route runs, found the way the ACP transport finds it: the provider of the profile with
// the route's provider name, otherwise the route's kind as a provider nobody added, with the settings kept under the kind's name. A route
// of neither names its own program and gets a provider of no kind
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

// located returns what the program's name resolves to as a launch finds it, provider.Locate with the profile's environment, with every
// link followed and with the version of the file it ends at, empty when there is none; then a part for each sign-in file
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

// signedIn returns the version of a sign-in file with the digest of its bytes, missing for a file that is not there, and for any other
// file that can't be read the reason, so that file still has a part that stays while nothing changes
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
