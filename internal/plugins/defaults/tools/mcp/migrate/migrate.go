package migrate

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/osv"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type landers struct {
	manager *tools.Manager
}

// MCP servers of another agent's setup, each through the way every server is saved here: its name and shape checked for an attack, the
// package a launcher runs checked for malware, and its secrets kept among the values servers name as ${NAME}, which the settings show as a
// mask and commands never see
func Register(registry *migrate.Registry, manager *tools.Manager) {
	l := landers{manager: manager}
	registry.Register(migrate.Landers{{Kind: migrate.Server{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// Longest the malware check of a server's package may take while a plan is made
const checking = 12 * time.Second

// Characters a name of a value may not hold
var valueChars = regexp.MustCompile(`[^A-Z0-9_]+`)

// Name of the value a secret of a server is kept under: the server's name and the secret's, so two servers never share one
func valueName(server, name string) string {
	return strings.Trim(valueChars.ReplaceAllString(strings.ToUpper("MCP_"+server+"_"+name), "_"), "_")
}

// Name of the server here: its own when the settings take it, else one made of it
func serverName(v migrate.Server) string {
	name := strings.ToLower(strings.TrimSpace(v.Name))
	if config.Named(name) {
		return name
	}
	return migrate.Slug(v.Name, "server")
}

// Turns the server into the settings that keep it, its secrets named as ${NAME}, with the values those names stand for beside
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
			// A bearer token keeps its word in the header and its token alone in the value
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

// Why the server can't be saved: a name or a shape the servers refuse, settings that look like an attack once their values are put in, or
// a package its launcher runs that OSV lists as malware; empty when it can
func (l landers) refused(ctx context.Context, cfg *config.Config, name string, v migrate.Server, out map[string]any,
	values map[string]string) string {
	if issues := l.manager.Check(name, out); len(issues) > 0 {
		return strings.Join(issues, " ")
	}
	if issues := l.manager.Attacks(cfg, name, out, values); len(issues) > 0 {
		return "Its settings look like an attack: " + strings.Join(issues, " ")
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

// What a server is as the profile keeps it, for comparing: its settings, its values left out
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
		fit.Note = "Its package is checked for malware again each time it starts."
	}
	given := 0
	for _, value := range values {
		if value != "" {
			given++
		}
	}
	if given > 0 {
		fit.Note = strings.TrimSpace(fit.Note + " Its " + strs.Count(given, "secret") + " are kept among the values of MCP servers, " +
			"never shown and never given to commands.")
	}
	switch {
	case held == nil:
		fit.State, fit.Does = migrate.Fresh, "Adds the MCP server "+name
	case same(held, out):
		fit.State, fit.Does = migrate.Same, "The MCP server "+name+" is set so already"
	default:
		fit.State, fit.Held = migrate.Differs, "an MCP server "+name+" set otherwise"
		fit.Does, fit.Settles = "Sets the MCP server "+name+" as it is there", []migrate.Settle{migrate.Replace, migrate.Rename}
	}
	return fit
}

// Whether the server the profile keeps is the one the settings make: its arguments, kept as one line a shell splits, read as words
func same(held, out map[string]any) bool {
	kept := maps.Clone(held)
	if line, ok := kept[mcpconfig.Args].(string); ok {
		if words, err := strs.Shell(line); err == nil {
			kept[mcpconfig.Args] = anyList(words)
		}
	}
	return config.Equal(kept, out)
}

// A name of the server no server of the profile has, from the one it has: name-imported, then numbered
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
		// A secret that came without its value is named in the settings, for the person to give on the server's page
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
		landed.Said = "Set the MCP server " + name + " as it was there."
	default:
		landed.Said = "Added the MCP server " + name + "."
	}
	return landed, nil
}

// Removes a server the import added, or sets one it changed back, with the values it kept for it; unless it changed since
func (l landers) undo(_ context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	held := l.manager.Stored(cfg, landed.Name)
	if held == nil {
		return "The MCP server " + landed.Name + " was gone already.", nil
	}
	if digest(held) != landed.Digest {
		return "The MCP server " + landed.Name + " changed since, so it stays as it is.", nil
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
		return "Set the MCP server " + landed.Name + " back as it was.", nil
	}
	return "Removed the MCP server " + landed.Name + ".", nil
}
