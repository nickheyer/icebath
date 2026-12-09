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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/packages"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Each server the session of the settings sets up, which works in the folder, as a program that runs MCP servers of its own would run it in
// icebath's place, sorted by name: the profile's servers and those extensions ship, rendered with the folder as the workspace, and the
// servers a program lent the session. Each server started on this computer is resolved and checked as icebath starts it, at most
// discovery_concurrency of them at once. A server whose settings turn on what only icebath does, or whose start fails, is kept with icebath
// and says why. Suspicious servers are never among them, and a session in safe mode has none
func (m *Manager) Hand(ctx context.Context, cfg *config.Config, cwd string) []tools.Handed {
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
	// With the servers kept to what was connected until /reload-mcp, a server whose settings changed since, or that left the table or was
	// turned off, is handed over as icebath runs it, and one added since waits with icebath's own
	if !own.cfg.GetBool(mcpconfig.AutoReload) {
		// A copy, since a server connected or tried again meanwhile keeps its settings as applied in the pool's own entries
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
	// A server a program lent the session under a name the profile also sets up is left to the profile, as its tools are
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

// Why a server started on this computer is kept with icebath when the request that asked for the hand-over ended before its start was
// resolved
const unchecked = "Its start was not checked, as the request it was for ended."

// What the server is handed over as by its settings alone: kept with icebath and why, when its settings turn on what only icebath does or
// it can't be reached as they say, otherwise how it is reached, its limits, its tool filter and the settings left out. A server started on
// this computer still has launched resolve how it starts, in the folder it starts in: the one its settings give, otherwise the workspace
func (p *pool) handing(s *spec, workspace string) tools.Handed {
	kept := func(reason string) tools.Handed { return tools.Handed{Name: s.Name, Enabled: s.Enabled, Kept: reason} }
	if reason := s.keptFor(); reason != "" {
		return kept(reason)
	}
	include, exclude, ok := p.toolFilter(s)
	if !ok {
		return kept("Its tool filter uses patterns, and icebath has no list of its tools to match them against.")
	}
	// As icebath's own start does, a reference that renders to nothing stops a server that is on before anything else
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
		return kept(fmt.Sprintf("The MCP server %s has no command and no address. Set one on its page in /mcp.", s.Name))
	}
	handed.Command, handed.Cwd = fsx.ExpandHome(s.Command), cmp.Or(s.Cwd, workspace)
	if folder, err := filepath.Abs(handed.Cwd); err == nil {
		handed.Cwd = folder
	}
	if len(s.Args) > 0 {
		handed.Args = slices.Clone(s.Args)
	}
	// A server that is off is never started, so it is handed its own variables alone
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

// Resolves how a server started on this computer starts, as icebath's own start does: its environment and program through launchEnv, the
// malware check and the copy of the package npx already keeps through preflight, both asking for an install through the consent of the
// session that last readied the servers, then the program found as a start finds it. A start that fails keeps the server with icebath,
// saying why, and so does a start that reads as a backdoor once resolved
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
		log.Warn().Str("server", s.Name).Str("issues", strings.Join(issues, " ")).Msg("Keeping a suspicious MCP server from the hand-over")
		kept(strings.Join(issues, " "))
		return
	}
	handed.Command, handed.Args, handed.Env = found, nil, env
	if len(args) > 0 {
		handed.Args = slices.Clone(args)
	}
}

// Program a start of the command finds, empty when there is none: a command with a folder in it from the folder the server starts in, Windows
// trying its program extensions, and a bare one on the search path of the environment the server is given, then on icebath's own, as
// icebath's start falls back to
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

// Why the server stays with icebath by its settings alone, in the user's words: it turns on something only icebath does. Empty when
// another program can run it as set up
func (s *spec) keptFor() string {
	remote := s.remote()
	limit, err := costNumber(s.rendered["spend_limit"], "spend_limit")
	switch {
	case remote && s.Auth == "oauth":
		return "icebath signs in to it and keeps the sign-in current."
	case s.Trust == TrustUntrusted:
		return "icebath asks you before each of its tools that can make changes."
	case len(table(s.rendered["tool_costs"])) > 0 || err == nil && limit > 0:
		return "icebath counts what its tools cost."
	case s.Events:
		return "Its events start agent runs through icebath."
	case s.RunsCode:
		return "Its tools run code, so icebath offers them only while the terminal is allowed."
	case remote && !verifies(s.SSLVerify):
		return "icebath checks its certificate as its settings say."
	case remote && (s.ClientCert != nil || s.ClientKey != nil):
		return "icebath presents its client certificate."
	case remote && s.Strict:
		return "icebath drops its headers on redirects to another host."
	case s.Raw[mcpconfig.Sampling] != nil && s.Sampling.Enabled:
		return "icebath answers its model requests."
	case !s.Resources:
		return "icebath keeps its resources from the agent."
	case !s.Prompts:
		return "icebath keeps its prompts from the agent."
	}
	return ""
}

// Whether an ssl_verify setting checks certificates as every connection does, as the TLS of a server reads it: on, or a word for on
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

// Settings of the server another program running it has no counterpart for, each in the user's words, in the order the server's page
// lists them, then the keys of its settings that are no server setting. Settings icebath keeps the server for are never among them
func (s *spec) leftOut() []string {
	var out []string
	remote := s.remote()
	if remote && s.Command != "" {
		out = append(out, "command, as the address is used")
	}
	if remote && s.Transport == "sse" {
		out = append(out, "SSE transport, as the program picks the transport itself")
	}
	if s.Lazy {
		out = append(out, "starts on demand")
	}
	// A length icebath can't read gives way to the shared tool timeout or the default startup timeout, which are what is handed over
	for _, timed := range [...]struct{ key, words string }{{"timeout", "tool timeout"}, {"connect_timeout", "startup timeout"}} {
		if v := s.rendered[timed.key]; v != nil {
			if f, ok := seconds(v); !ok || f < 0 {
				out = append(out, timed.words+", which is not a length of time")
			}
		}
	}
	switch s.Protocol {
	case "", mcp.ModeAuto:
	case mcp.ModeStateless:
		out = append(out, "stateless protocol first")
	case mcp.ModeLegacy:
		out = append(out, "legacy handshake only")
	default:
		out = append(out, "protocol "+s.Protocol)
	}
	if f, ok := seconds(s.rendered["keepalive_interval"]); ok && f > 0 {
		out = append(out, "keepalive")
	}
	if s.IdleTimeout > 0 {
		out = append(out, "stops when idle")
	}
	if s.MaxLifetime > 0 {
		out = append(out, "restarts after its lifetime")
	}
	if s.Parallel {
		out = append(out, "parallel calls")
	}
	if remote && s.SkipPreflight {
		out = append(out, "skips the first response check")
	}
	if s.Raw[mcpconfig.Sampling] != nil {
		out = append(out, "model requests")
	}
	if !s.Elicitation.Enabled {
		out = append(out, "questions turned off")
	} else if table(s.rendered[mcpconfig.Elicitation])["timeout"] != nil {
		out = append(out, "question timeout")
	}
	for _, key := range undeclared(s.Raw) {
		out = append(out, key+" (not a server setting)")
	}
	return out
}

// Keys of a server's settings that are no server setting, a key inside the table of a group of settings named under the group, sorted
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

// Tools of the server turned on or off by exact name, nil for no filter, as its filter turns them: the include names when it lists any,
// even none, otherwise the exclude names. Each pattern in them is matched against the tools icebath listed for the server, and where only
// the schema cache has them, which keeps the tools the filter lets through and none it keeps out, those tools are the ones turned on. False
// when the filter holds a pattern and icebath has no list of the server's tools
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

// Names of the server's tools as icebath last listed them, and whether they are every tool it offers: those its server listed while it runs
// as set up now, otherwise those of the schema cache, which keeps only the tools its filter lets through. nil when icebath has listed none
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
