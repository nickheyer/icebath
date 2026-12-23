package migrate

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/osv"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type landers struct {
	manager *tools.Servers
}

// Register registers migration landers for MCP servers, validating names, commands, packages, and ${NAME} secret placeholders.
func Register(registry *migrate.Registry, manager *tools.Servers) {
	l := landers{manager: manager}
	registry.Register(migrate.Landers{{Kind: migrate.Server{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// Maximum time allowed for checking a server package for malware during planning.
const checking = 12 * time.Second

// Characters disallowed in environment variable names, compiled on first use.
var valueChars = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[^A-Z0-9_]+`) })

// valueName returns the scoped secret variable name for a server and key so two servers do not collide.
func valueName(server, name string) string {
	return strings.Trim(valueChars().ReplaceAllString(strings.ToUpper("MCP_"+server+"_"+name), "_"), "_")
}

// serverName returns a valid MCP server name from v.Name.
func serverName(v migrate.Server) string {
	name := strings.ToLower(strings.TrimSpace(v.Name))
	if config.Named(name) {
		return name
	}
	return migrate.Slug(v.Name, "server")
}

// settings converts a migrated server into its config map and a separate map of ${NAME} secret values.
func settings(name string, v migrate.Server) (map[string]any, map[string]string) {
	out := map[string]any{}
	values := map[string]string{}
	if v.URL != "" {
		out[mcpconfig.URL] = v.URL
		headers := map[string]any{}
		for header, value := range v.Headers {
			headers[header] = value
		}
		for header, value := range v.SecretHeaders {
			variable := valueName(name, header)
			values[variable] = value
			// Store only the raw token in the secret variable while keeping the "Bearer " prefix in the header.
			if token, ok := strings.CutPrefix(value, "Bearer "); ok && strings.EqualFold(header, "authorization") {
				values[variable] = token
				headers[header] = "Bearer ${" + variable + "}"
				continue
			}
			headers[header] = "${" + variable + "}"
		}
		if len(headers) > 0 {
			out[mcpconfig.Headers] = headers
		}
	} else {
		out[mcpconfig.Command] = v.Command
		if len(v.Args) > 0 {
			args := make([]any, len(v.Args))
			for i, arg := range v.Args {
				args[i] = arg
			}
			out[mcpconfig.Args] = args
		}
		env := map[string]any{}
		for variable, value := range v.Env {
			env[variable] = value
		}
		for variable, value := range v.Secrets {
			kept := valueName(name, variable)
			values[kept] = value
			env[variable] = "${" + kept + "}"
		}
		for _, variable := range v.Passed {
			if _, ok := env[variable]; !ok {
				env[variable] = "${" + variable + "}"
			}
		}
		if len(env) > 0 {
			out[mcpconfig.Env] = env
		}
		if v.Cwd != "" {
			out["cwd"] = v.Cwd
		}
	}
	if v.Off {
		out[mcpconfig.Enabled] = false
	}
	if v.Timeout > 0 {
		out["timeout"] = v.Timeout
	}
	if v.Connect > 0 {
		out["connect_timeout"] = v.Connect
	}
	if len(v.Include) > 0 || len(v.Exclude) > 0 {
		filter := map[string]any{}
		if len(v.Include) > 0 {
			filter[mcpconfig.Include] = anyList(v.Include)
		}
		if len(v.Exclude) > 0 {
			filter[mcpconfig.Exclude] = anyList(v.Exclude)
		}
		out[mcpconfig.Filter] = filter
	}
	return out, values
}

func anyList(values []string) []any {
	out := make([]any, len(values))
	for i, value := range values {
		out[i] = value
	}
	return out
}

// refused returns an error description if the server fails validation, looks malicious, or launches a known-malicious OSV package.
func (l landers) refused(ctx context.Context, cfg *config.Config, name string, v migrate.Server, out map[string]any,
	values map[string]string) string {
	if issues := l.manager.Check(name, out); len(issues) > 0 {
		return strings.Join(issues, " ")
	}
	if issues := l.manager.Attacks(cfg, name, out, values); len(issues) > 0 {
		return "Unsafe server settings: " + strings.Join(issues, " ")
	}
	if v.Command != "" {
		ctx, stop := context.WithTimeout(ctx, checking)
		defer stop()
		if message := osv.Launch(ctx, cfg, v.Command, v.Args); message != "" {
			return message
		}
	}
	return ""
}

// digest returns a comparison digest for a stored server configuration, excluding secret values.
func digest(held map[string]any) string {
	if held == nil {
		return ""
	}
	return migrate.Digest(held)
}

func (l landers) plan(ctx context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Server)
	name := serverName(v)
	out, values := settings(name, v)
	if why := l.refused(ctx, cfg, name, v, out, values); why != "" {
		return migrate.Fit{State: migrate.Refused, Why: strs.Sentence(why)}
	}
	held := l.manager.Stored(cfg, name)
	fit := migrate.Fit{To: "MCP servers › " + name, Digest: digest(held)}
	if v.Command != "" {
		fit.Note = "The package is checked for malware each time the server starts."
	}
	given := 0
	for _, value := range values {
		if value != "" {
			given++
		}
	}
	if given > 0 {
		fit.Note = strings.TrimSpace(fit.Note + " Stores " + strs.Count(given, "secret") + " as masked MCP server values, " +
			"hidden from display and commands.")
	}
	switch {
	case held == nil:
		fit.State, fit.Does = migrate.Fresh, "Adds the MCP server "+name
	case same(held, out):
		fit.State, fit.Does = migrate.Same, "MCP server "+name+" already matches these settings"
	default:
		fit.State, fit.Held = migrate.Differs, "existing MCP server "+name+" with different settings"
		fit.Does, fit.Settles = "Imports the MCP server "+name, []migrate.Settle{migrate.Replace, migrate.Rename}
	}
	return fit
}

// same reports whether a stored server config matches out, splitting string args into tokens if needed.
func same(held, out map[string]any) bool {
	kept := maps.Clone(held)
	if line, ok := kept[mcpconfig.Args].(string); ok {
		if words, err := strs.Shell(line); err == nil {
			kept[mcpconfig.Args] = anyList(words)
		}
	}
	return config.Equal(kept, out)
}

// free returns an unused server name derived from name by appending "-imported" and a numeric suffix if needed.
func (l landers) free(cfg *config.Config, name string) string {
	taken := l.manager.StoredNames(cfg)
	candidate := name + "-imported"
	for n := 2; slices.Contains(taken, candidate); n++ {
		candidate = name + "-imported-" + strconv.Itoa(n)
	}
	return candidate
}

func (l landers) land(ctx context.Context, cfg *config.Config, thing migrate.Thing, settle migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Server)
	name := serverName(v)
	held := l.manager.Stored(cfg, name)
	landed := migrate.Landed{Did: migrate.Added}
	if held != nil {
		switch settle {
		case migrate.Rename:
			name, landed.Did = l.free(cfg, name), migrate.Renamed
		default:
			landed.Did, landed.Before = migrate.Replaced, held
		}
	}
	out, values := settings(name, v)
	if why := l.refused(ctx, cfg, name, v, out, values); why != "" {
		return migrate.Landed{}, errors.New(strs.Sentence(why))
	}
	for _, variable := range slices.Sorted(maps.Keys(values)) {
		// Skip empty secret placeholders so the user can fill them in later with /mcp.
		if values[variable] == "" {
			continue
		}
		if err := l.manager.SetValue(cfg, variable, values[variable]); err != nil {
			return migrate.Landed{}, err
		}
		landed.Parts = append(landed.Parts, variable)
	}
	issues, err := l.manager.Save(cfg, name, out)
	if err != nil {
		return migrate.Landed{}, err
	}
	if len(issues) > 0 {
		return migrate.Landed{}, errors.New(strings.Join(issues, " "))
	}
	landed.Name, landed.Digest = name, digest(l.manager.Stored(cfg, name))
	switch landed.Did {
	case migrate.Replaced:
		landed.Said = "Imported the MCP server " + name + "."
	default:
		landed.Said = "Added the MCP server " + name + "."
	}
	return landed, nil
}

// undo reverts an added or replaced server and clears its stored secret values unless the config changed after import.
func (l landers) undo(_ context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	held := l.manager.Stored(cfg, landed.Name)
	if held == nil {
		return "MCP server " + landed.Name + " is already removed.", nil
	}
	if digest(held) != landed.Digest {
		return "MCP server " + landed.Name + " was modified after import and was left unchanged.", nil
	}
	if before, ok := landed.Before.(map[string]any); ok && landed.Did == migrate.Replaced {
		issues, err := l.manager.Save(cfg, landed.Name, before)
		if err != nil {
			return "", err
		}
		if len(issues) > 0 {
			return "", errors.New(strings.Join(issues, " "))
		}
	} else if _, err := l.manager.Remove(cfg, landed.Name); err != nil {
		return "", err
	}
	for _, variable := range landed.Parts {
		if err := l.manager.SetValue(cfg, variable, ""); err != nil {
			return "", err
		}
	}
	if landed.Did == migrate.Replaced {
		return "Restored the MCP server " + landed.Name + ".", nil
	}
	return "Removed the MCP server " + landed.Name + ".", nil
}
