package tools

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Hand returns the MCP server configurations for the current workspace that can be handed off to an external runtime, sorted by name.
// Servers requiring icebath-only features or failing local resolution remain managed by icebath with Kept explaining why.
func (m *Servers) Hand(ctx context.Context, cfg *config.Config, cwd string) []tools.Handed {
	if cfg == nil || safe(cfg) {
		return nil
	}
	own := m.pool(cfg)
	if safe(own.cfg) {
		return nil
	}
	specs := own.configured(table(own.cfg.Written(mcpconfig.Servers)), keptValues(own.cfg), cwd)
	pools := map[string]*pool{}
	for name := range specs {
		pools[name] = own
	}
	// When auto_reload is off, hand off changed or removed servers using their applied specs and defer newly added servers.
	if !own.cfg.GetBool(mcpconfig.AutoReload) {
		// Snapshot applied specs because concurrent connects may mutate the pool map.
		own.mu.Lock()
		applied := maps.Clone(own.applied)
		own.mu.Unlock()
		if applied != nil {
			now := entriesOf(own.specs())
			for name, entry := range applied {
				if !reflect.DeepEqual(now[name], entry) {
					specs[name], pools[name] = parseLent(own.cfg, name, entry, own.workspaceDir()), own
				}
			}
			for name := range now {
				if _, ran := applied[name]; !ran {
					delete(specs, name)
					delete(pools, name)
				}
			}
		}
	}
	// Profile servers take precedence over lent servers with the same name.
	if held := m.lentTo(cfg, cwd); held != nil {
		for name, s := range held.specs() {
			if _, taken := specs[name]; !taken {
				specs[name], pools[name] = s, held
			}
		}
	}
	workspace := cmp.Or(cwd, own.dir())
	keys := slices.Sorted(maps.Keys(specs))
	out := make([]tools.Handed, len(keys))
	var starts []int
	for i, name := range keys {
		out[i] = pools[name].handing(specs[name], workspace)
		if out[i].Kept == "" && out[i].Enabled && out[i].URL == "" {
			starts = append(starts, i)
		}
	}
	limit := own.cfg.GetInt(mcpconfig.DiscoveryConcurrency)
	if limit <= 0 {
		limit = len(starts)
	}
	slots := make(chan struct{}, max(limit, 1))
	var wg sync.WaitGroup
	for _, i := range starts {
		wg.Go(func() {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
			}
			s := specs[keys[i]]
			if ctx.Err() != nil {
				out[i] = tools.Handed{Name: s.Name, Enabled: s.Enabled, Kept: unchecked}
				return
			}
			pools[keys[i]].launched(ctx, s, &out[i])
		})
	}
	wg.Wait()
	return out
}

// unchecked explains why a local server remains managed by icebath when the handoff request is canceled before startup resolution.
const unchecked = "Startup was not checked because the request was canceled."

// Translates a server spec into a Handed descriptor based on static configuration, deferring local command resolution to launched.
func (p *pool) handing(s *spec, workspace string) tools.Handed {
	kept := func(reason string) tools.Handed { return tools.Handed{Name: s.Name, Enabled: s.Enabled, Kept: reason} }
	if reason := s.keptFor(); reason != "" {
		return kept(reason)
	}
	include, exclude, ok := p.toolFilter(s)
	if !ok {
		return kept("Its tool filter uses patterns, and no cached or live tool list is available to expand them.")
	}
	// Fail enabled servers early if any required variable reference is unresolved.
	if s.Enabled {
		if err := s.unreached(); err != nil {
			return kept(s.unrendered(describe(err)))
		}
	}
	handed := tools.Handed{Name: s.Name, Enabled: s.Enabled, Timeout: p.timeout(s), Startup: s.ConnectTimeout, Include: include,
		Exclude: exclude, Dropped: s.leftOut()}
	if s.remote() {
		address, err := mcp.ValidURL(s.Name, s.URL)
		if err != nil {
			return kept(s.unrendered(describe(err)))
		}
		if refs := s.unsetRemote(); s.Enabled && len(refs) > 0 {
			return kept((&unsetError{server: s.Name, refs: refs}).Error())
		}
		handed.URL = address
		if headers := s.headers(); len(headers) > 0 {
			handed.Headers = headers
		}
		return handed
	}
	if s.Command == "" {
		return kept(fmt.Sprintf("MCP server %s has neither a command nor a URL. Give it one with /mcp connect %s.", s.Name, s.Name))
	}
	handed.Command, handed.Cwd = fsx.ExpandHome(s.Command), cmp.Or(s.Cwd, workspace)
	if folder, err := filepath.Abs(handed.Cwd); err == nil {
		handed.Cwd = folder
	}
	if len(s.Args) > 0 {
		handed.Args = slices.Clone(s.Args)
	}
	// Disabled servers are never started, so pass only their configured variables.
	for name, value := range s.Env {
		if !s.Unset[name] {
			if handed.Env == nil {
				handed.Env = map[string]string{}
			}
			handed.Env[name] = value
		}
	}
	return handed
}

// launched resolves the local executable, environment, and preflight cache for a stdio server, keeping it in icebath on error or security failure.
func (p *pool) launched(ctx context.Context, s *spec, handed *tools.Handed) {
	p.mu.Lock()
	asker := p.asker
	p.mu.Unlock()
	if asker != nil {
		ctx = packages.WithConsent(ctx, asker)
	}
	kept := func(reason string) {
		if ctx.Err() != nil {
			reason = unchecked
		}
		*handed = tools.Handed{Name: s.Name, Enabled: s.Enabled, Kept: reason}
	}
	if refused := profile.RunsElsewhere(p.cfg); refused != "" {
		kept(refused)
		return
	}
	env, command, err := p.launchEnv(ctx, s)
	if err != nil {
		kept(s.unrendered(describe(err)))
		return
	}
	command, args, err := p.preflight(ctx, s.Name, command, s.Args, env)
	if err != nil {
		kept(s.unrendered(describe(err)))
		return
	}
	found := program(command, handed.Cwd, env)
	if found == "" {
		kept(s.unrendered(describe(&exec.Error{Name: command, Err: exec.ErrNotFound})))
		return
	}
	variables := make(map[string]any, len(env))
	for name, value := range env {
		variables[name] = value
	}
	if issues := validate(s.Name, map[string]any{"command": found, "args": args, "env": variables}); len(issues) > 0 {
		log.Warn().Str("server", s.Name).Str("issues", strings.Join(issues, " ")).Msg("Excluding suspicious MCP server from handoff")
		kept(strings.Join(issues, " "))
		return
	}
	handed.Command, handed.Args, handed.Env = found, nil, env
	if len(args) > 0 {
		handed.Args = slices.Clone(args)
	}
}

// program resolves command relative to folder if it contains path separators, or searches env PATH and then icebath's PATH.
func program(command, folder string, env map[string]string) string {
	if strings.ContainsAny(command, `/\`) {
		if !filepath.IsAbs(command) {
			command = filepath.Join(folder, command)
		}
		return packages.Which(command, "")
	}
	if found := packages.Lookup(command, env); found != command {
		return found
	}
	found, err := exec.LookPath(command)
	if err != nil {
		return ""
	}
	if path, err := filepath.Abs(found); err == nil {
		return path
	}
	return found
}

// keptFor returns a user-facing reason if the server requires icebath-only features, or empty if another runtime can host it.
func (s *spec) keptFor() string {
	remote := s.remote()
	limit, err := costNumber(s.rendered["spend_limit"], "spend_limit")
	switch {
	case remote && s.Auth == "oauth":
		return "icebath manages its OAuth sign-in and token refresh."
	case s.Trust == TrustUntrusted:
		return "icebath prompts for approval before running write-capable tools."
	case len(table(s.rendered["tool_costs"])) > 0 || err == nil && limit > 0:
		return "icebath tracks tool costs and spend limits."
	case s.Events:
		return "icebath routes its events to agent runs."
	case s.RunsCode:
		return "Its tools execute code, so icebath exposes them only when terminal access is allowed."
	case remote && !verifies(s.SSLVerify):
		return "icebath enforces its custom TLS verification settings."
	case remote && (s.ClientCert != nil || s.ClientKey != nil):
		return "icebath presents its client TLS certificate."
	case remote && s.Strict:
		return "icebath strips headers on cross-origin redirects."
	case s.Raw[mcpconfig.Sampling] != nil && s.Sampling.Enabled:
		return "icebath handles its sampling requests."
	case !s.Resources:
		return "icebath hides its resources from the agent."
	case !s.Prompts:
		return "icebath hides its prompts from the agent."
	}
	return ""
}

// verifies reports whether ssl_verify enables standard certificate validation.
func verifies(v any) bool {
	switch verify := v.(type) {
	case nil:
		return true
	case bool:
		return verify
	case string:
		switch strings.ToLower(strings.TrimSpace(verify)) {
		case "", "true", "on", "yes", "1":
			return true
		}
	}
	return false
}

// leftOut lists configured or unknown settings without an equivalent in external handoff targets.
func (s *spec) leftOut() []string {
	var out []string
	remote := s.remote()
	if remote && s.Command != "" {
		out = append(out, "command (URL takes precedence)")
	}
	if remote && s.Transport == "sse" {
		out = append(out, "SSE transport (client selects transport automatically)")
	}
	if s.Lazy {
		out = append(out, "lazy startup")
	}
	// Invalid timeout values fall back to shared defaults during handoff.
	for _, timed := range [...]struct{ key, words string }{{"timeout", "tool timeout"}, {"connect_timeout", "startup timeout"}} {
		if v := s.rendered[timed.key]; v != nil {
			if f, ok := seconds(v); !ok || f < 0 {
				out = append(out, timed.words+" (invalid duration)")
			}
		}
	}
	switch s.Protocol {
	case "", mcp.ModeAuto:
	case mcp.ModeStateless:
		out = append(out, "stateless protocol preference")
	case mcp.ModeLegacy:
		out = append(out, "legacy handshake only")
	default:
		out = append(out, "protocol "+s.Protocol)
	}
	if f, ok := seconds(s.rendered["keepalive_interval"]); ok && f > 0 {
		out = append(out, "keepalive")
	}
	if s.IdleTimeout > 0 {
		out = append(out, "idle timeout")
	}
	if s.MaxLifetime > 0 {
		out = append(out, "max lifetime")
	}
	if s.Parallel {
		out = append(out, "parallel calls")
	}
	if remote && s.SkipPreflight {
		out = append(out, "skip preflight")
	}
	if s.Raw[mcpconfig.Sampling] != nil {
		out = append(out, "sampling settings")
	}
	if !s.Elicitation.Enabled {
		out = append(out, "elicitation disabled")
	} else if table(s.rendered[mcpconfig.Elicitation])["timeout"] != nil {
		out = append(out, "elicitation timeout")
	}
	for _, key := range undeclared(s.Raw) {
		out = append(out, key+" (unknown setting)")
	}
	return out
}

// undeclared returns sorted unrecognized top-level or grouped keys from a server's raw configuration.
func undeclared(raw map[string]any) []string {
	known, groups := map[string]bool{}, map[string]bool{}
	for _, field := range mcpconfig.ServerFields() {
		known[field.Key] = true
		if group, _, grouped := strings.Cut(field.Key, "."); grouped {
			known[group], groups[group] = true, true
		}
	}
	var out []string
	for key, value := range raw {
		if !known[key] {
			out = append(out, key)
			continue
		}
		if block, ok := value.(map[string]any); ok && groups[key] {
			for name := range block {
				if !known[key+"."+name] {
					out = append(out, key+"."+name)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

// toolFilter expands pattern-based include/exclude filters against known tools, returning ok=false if patterns cannot be resolved.
func (p *pool) toolFilter(s *spec) (include, exclude []string, ok bool) {
	written := s.Exclude
	if s.Included {
		written = s.Include
	}
	if !s.Included && len(written) == 0 {
		return nil, nil, true
	}
	chosen := []string{}
	patterned := false
	for _, name := range written {
		switch {
		case strings.ContainsAny(name, "*?["):
			patterned = true
		case !slices.Contains(chosen, name):
			chosen = append(chosen, name)
		}
	}
	if patterned {
		known, whole := p.listed(s)
		if known == nil {
			return nil, nil, false
		}
		if !whole && !s.Included {
			slices.Sort(known)
			return slices.Compact(known), nil, true
		}
		for _, tool := range known {
			if matches(tool, written) && !slices.Contains(chosen, tool) {
				chosen = append(chosen, tool)
			}
		}
	}
	slices.Sort(chosen)
	if s.Included {
		return chosen, nil, true
	}
	return nil, chosen, true
}

// listed returns the server's tool names from a matching active server (complete=true) or schema cache (complete=false).
func (p *pool) listed(s *spec) ([]string, bool) {
	p.mu.Lock()
	srv := p.servers[s.Name]
	p.mu.Unlock()
	if srv != nil {
		srv.mu.Lock()
		offered, ever, current := srv.tools, srv.ever, srv.spec
		srv.mu.Unlock()
		if ever && current != nil && fingerprint(current) == fingerprint(s) {
			return names(offered), true
		}
	}
	if cached, _, ok := p.cached(s); ok {
		return names(cached), false
	}
	return nil, false
}
