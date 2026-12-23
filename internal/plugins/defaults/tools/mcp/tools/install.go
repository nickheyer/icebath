package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// installDirRef is the placeholder substituted with the cloned catalog install directory.
const installDirRef = "${INSTALL_DIR}"

// entryConfig builds a server configuration map from a catalog entry before user credentials or tool filters.
func entryConfig(entry mcp.Entry, installDir string) map[string]any {
	expand := func(s string) string { return strings.ReplaceAll(s, installDirRef, installDir) }
	out := map[string]any{}
	if entry.Trust != "" {
		out["trust"] = entry.Trust
	}
	// A package's call policy becomes the server's defaults, which a profile entry for the same server replaces.
	if entry.Timeout > 0 {
		out["timeout"] = entry.Timeout.Seconds()
	}
	if len(entry.Costs) > 0 {
		costs := make(map[string]any, len(entry.Costs))
		for tool, amount := range entry.Costs {
			costs[tool] = amount
		}
		out["tool_costs"] = costs
	}
	if entry.SpendLimit > 0 {
		out["spend_limit"] = entry.SpendLimit
	}
	if entry.CostUnit != "" {
		out["cost_unit"] = entry.CostUnit
	}
	switch entry.Launch.Type {
	case "stdio":
		out["command"] = expand(entry.Launch.Command)
		if len(entry.Launch.Args) > 0 {
			args := make([]any, len(entry.Launch.Args))
			for i, a := range entry.Launch.Args {
				args[i] = expand(a)
			}
			out["args"] = args
		}
		if len(entry.Launch.Env) > 0 {
			var env []any
			for _, k := range slices.Sorted(maps.Keys(entry.Launch.Env)) {
				env = append(env, k+"="+expand(entry.Launch.Env[k]))
			}
			out["env"] = env
		}
		if entry.Cwd != "" {
			out["cwd"] = expand(entry.Cwd)
		}
	case "http":
		out["url"] = entry.Launch.URL
		if entry.Strict {
			out["strict_redirect_headers"] = true
		}
		headers := map[string]any{}
		for name, value := range entry.Launch.Headers {
			headers[name] = expand(value)
		}
		switch entry.Auth.Type {
		case "oauth":
			out["auth"] = "oauth"
			if len(entry.Auth.OAuth) > 0 {
				out["oauth"] = maps.Clone(entry.Auth.OAuth)
			}
		case "api_key":
			maps.Copy(headers, bearer(mcp.ExtensionKeyEnv(entry.Name, entry.Extension)))
		}
		if len(headers) > 0 {
			out["headers"] = headers
		}
	}
	return out
}

// BearerHeaders returns an Authorization header map referencing the server's key variable.
func BearerHeaders(name string) map[string]any {
	return bearer(mcp.KeyEnv(name))
}

// bearer returns an Authorization header map sending the value of variable as a bearer token.
func bearer(variable string) map[string]any {
	return map[string]any{"Authorization": "Bearer ${" + variable + "}"}
}

// StripBearer trims whitespace and any leading "Bearer " prefix from token.
func StripBearer(token string) string {
	stripped := strings.TrimSpace(token)
	if len(stripped) >= 7 && strings.EqualFold(stripped[:7], "bearer ") {
		return strings.TrimSpace(stripped[7:])
	}
	return stripped
}

// Stored returns the raw stored configuration map for a server, preserving unexpanded ${NAME} references, or nil if absent.
func (m *Servers) Stored(cfg *config.Config, name string) map[string]any {
	return table(table(m.config.In(cfg.Profile()).Written(mcpconfig.Servers))[name])
}

// StoredNames returns the sorted names of all profile-configured MCP servers.
func (m *Servers) StoredNames(cfg *config.Config) []string {
	return slices.Sorted(maps.Keys(table(m.config.In(cfg.Profile()).Written(mcpconfig.Servers))))
}

// Check validates a server name, security constraints, and cost configuration, returning any issues found.
func (m *Servers) Check(name string, settings map[string]any) []string {
	if !config.Named(name) {
		return []string{fmt.Sprintf("“%s” is not a valid MCP server name. Use lowercase letters, digits, dashes, and underscores.", name)}
	}
	issues := validate(name, settings)
	if _, err := parseCosts(name, settings); err != nil {
		issues = append(issues, err.Error())
	}
	return issues
}

// Save validates and persists a server configuration while preserving untouched fields, comments, and masked secrets.
func (m *Servers) Save(cfg *config.Config, name string, settings map[string]any) ([]string, error) {
	if !config.Named(name) {
		return nil, fmt.Errorf("“%s” is not a valid MCP server name. Use lowercase letters, digits, dashes, and underscores.", name)
	}
	// A profile marked as running elsewhere takes no new server, since it could not start it here.
	if refused := profile.RunsElsewhere(cfg); refused != "" && m.base(cfg, name) == nil {
		return nil, errors.New(refused)
	}
	own := cfg.In(cfg.Profile())
	_, servers, _ := own.Setting(mcpconfig.Servers)
	listed := table(table(own.Listed(servers))[name])
	settings = normal(settings, listed)
	// Restore masked secrets from the config file before running security validation.
	kept, _ := own.Restored(servers, name, settings)
	whole, _ := kept.(map[string]any)
	if issues := m.Attacks(cfg, name, normal(whole, nil), nil); len(issues) > 0 {
		return append(issues, fmt.Sprintf("MCP server %s was not saved because its configuration failed security validation.", name)), nil
	}
	if _, err := parseCosts(name, m.rendered(cfg, whole)); err != nil {
		return nil, err
	}
	if whole[mcpconfig.URL] == nil && strings.TrimSpace(fmt.Sprint(orNil(whole[mcpconfig.Command]))) == "" {
		return nil, fmt.Errorf("MCP server %s requires a command or URL.", name)
	}
	key := mcpconfig.Servers + "." + name
	return nil, own.Plan(servers, name, key, settings, whole, whole).Own()
}

// normal normalizes args and env fields for storage while preserving unchanged masked entries from listed.
func normal(settings, listed map[string]any) map[string]any {
	out := maps.Clone(settings)
	if out == nil {
		out = map[string]any{}
	}
	unchanged := func(key string) bool {
		shown, ok := listed[key]
		return ok && config.Equal(settings[key], shown)
	}
	switch args := settings[mcpconfig.Args].(type) {
	case []any, []string:
		switch words := stringList(args); {
		case unchanged(mcpconfig.Args):
		case len(words) > 0:
			out[mcpconfig.Args] = strs.Quote(words...)
		default:
			delete(out, mcpconfig.Args)
		}
	}
	if list, ok := settings[mcpconfig.Env].([]any); ok && !unchanged(mcpconfig.Env) {
		env := map[string]any{}
		for name, value := range envOf(list) {
			env[name] = value
		}
		out[mcpconfig.Env] = env
	}
	return out
}

// base returns a deep copy of the server's stored config or bundled extension defaults, or nil if neither exists.
func (m *Servers) base(cfg *config.Config, name string) map[string]any {
	if stored := m.Stored(cfg, name); stored != nil {
		return cloneDeep(stored)
	}
	// A server an extension brings is the package's settings with the person's own changes laid over them.
	if entry, ok := m.bundled(cfg, name); ok {
		return overlaid(entryConfig(entry, ""), overlay(cfg, entry.Extension, name))
	}
	return nil
}

// cloneDeep recursively clones nested map[string]any structures.
func cloneDeep(table map[string]any) map[string]any {
	out := make(map[string]any, len(table))
	for k, v := range table {
		if inner, ok := v.(map[string]any); ok {
			v = cloneDeep(inner)
		}
		out[k] = v
	}
	return out
}

// Remove stops a server, clears its credentials and event subscriptions, and deletes its configuration.
func (m *Servers) Remove(cfg *config.Config, name string) (bool, error) {
	if !config.Named(name) {
		return false, nil
	}
	if m.Stored(cfg, name) == nil {
		// A server an extension brings goes only with the extension; removing it drops the person's changes to its settings.
		if bundle, ok := m.bundled(cfg, name); ok {
			return false, m.writeOverlay(cfg, bundle.Extension, name, nil)
		}
		p := m.pool(cfg)
		p.forgetProvider(name)
		return false, p.store(name).Remove(false)
	}
	p := m.pool(cfg)
	// Release active event subscriptions while the server is still connected before tearing it down.
	for _, sub := range m.Subscriptions(cfg).Of(name) {
		m.release(context.Background(), cfg, sub)
	}
	p.drop(name)
	p.forgetProvider(name)
	m.vanished(cfg, name)
	if err := cfg.In(cfg.Profile()).Set(mcpconfig.Servers+"."+name, nil); err != nil {
		return true, err
	}
	return true, p.store(name).Remove(false)
}

// Enable updates a server's enabled state, kept with the person's other changes for a server an extension brings.
func (m *Servers) Enable(cfg *config.Config, name string, enabled bool) error {
	return m.keepFields(cfg, name, map[string]any{mcpconfig.Enabled: enabled})
}

// SetFilter updates the server's include or exclude tool filter, or clears both when values is nil.
func (m *Servers) SetFilter(cfg *config.Config, name, mode string, values []string) error {
	include, exclude := mcpconfig.Filter+"."+mcpconfig.Include, mcpconfig.Filter+"."+mcpconfig.Exclude
	fields := map[string]any{include: nil, exclude: nil}
	if values != nil {
		fields[mcpconfig.Filter+"."+mode] = anyList(values)
	}
	return m.keepFields(cfg, name, fields)
}

// envName matches a profile variable name: letters, digits, and underscores, not starting with a digit.
var envName = lazyRegexp(`^[A-Za-z_][A-Za-z0-9_]*$`)

// SetValue stores or removes (when empty) a profile variable referenced as ${NAME} in server configurations.
func (m *Servers) SetValue(cfg *config.Config, name, value string) error {
	if !envName().MatchString(name) {
		return fmt.Errorf("“%s” is not a valid variable name. Use letters, digits, and underscores, and do not start with a digit.", name)
	}
	var kept any = value
	if value == "" {
		kept = nil
	}
	return cfg.In(cfg.Profile()).Set(mcpconfig.Values+"."+name, kept)
}

// keptNames returns sorted variable names that have non-nil values in values.
func keptNames(values map[string]any) []string {
	var names []string
	for name, value := range values {
		if value != nil {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// Value returns the value for ${NAME} from the environment or profile MCP values, or empty if unset.
func (m *Servers) Value(cfg *config.Config, name string) string {
	if v := cfg.Getenv(name); v != "" {
		return v
	}
	return valueIn(table(m.config.In(cfg.Profile()).Get(mcpconfig.Values)), name)
}

// valueIn returns the string value for name in values, or empty if missing or nil.
func valueIn(values map[string]any, name string) string {
	if v, ok := values[name]; ok && v != nil {
		return fmt.Sprint(v)
	}
	return ""
}

// Holding caches a profile's server map and variable map for batch catalog inspections.
type Holding struct {
	cfg     *config.Config
	servers map[string]any
	values  map[string]any
}

// Holding snapshots the current servers and variable values for cfg's profile.
func (m *Servers) Holding(cfg *config.Config) *Holding {
	own := m.config.In(cfg.Profile())
	return &Holding{cfg: cfg, servers: table(own.Get(mcpconfig.Servers)), values: table(own.Get(mcpconfig.Values))}
}

// Stored returns the configuration map for a server, or nil if not configured.
func (h *Holding) Stored(name string) map[string]any {
	return table(h.servers[name])
}

// Missing returns required environment variable specs for entry that are unset in the environment and profile values.
func (h *Holding) Missing(entry mcp.Entry) []mcp.EnvSpec {
	var out []mcp.EnvSpec
	for _, spec := range entry.Auth.Env {
		if h.cfg.Getenv(spec.Name) == "" && valueIn(h.values, spec.Name) == "" {
			out = append(out, spec)
		}
	}
	return out
}

// SaveBearer stores an API bearer token for a server and returns the corresponding Authorization header map.
func (m *Servers) SaveBearer(cfg *config.Config, name, token string) (map[string]any, error) {
	normalized := StripBearer(token)
	if normalized == "" || strings.EqualFold(normalized, "bearer") {
		return nil, errors.New("Enter the API key or token required by the server.")
	}
	if err := m.SetValue(cfg, mcp.KeyEnv(name), normalized); err != nil {
		return nil, err
	}
	return BearerHeaders(name), nil
}

// Catalog returns sorted catalog entries for cfg's profile.
func (m *Servers) Catalog(cfg *config.Config) []mcp.Entry {
	entries := m.catalog.Catalog(m.config.In(cfg.Profile()))
	slices.SortFunc(entries, func(a, b mcp.Entry) int { return strings.Compare(a.Name, b.Name) })
	return entries
}

// Entry returns an installable catalog entry by name.
func (m *Servers) Entry(cfg *config.Config, name string) (mcp.Entry, bool) {
	return m.catalog.Entry(m.config.In(cfg.Profile()), name)
}

// Missing returns environment variable specs for entry that currently have no value.
func (m *Servers) Missing(cfg *config.Config, entry mcp.Entry) []mcp.EnvSpec {
	var out []mcp.EnvSpec
	for _, spec := range entry.Auth.Env {
		if m.Value(cfg, spec.Name) == "" {
			out = append(out, spec)
		}
	}
	return out
}

// InstallConfig builds the server config for a catalog entry, inlining non-secret values and preserving any prior tool filter.
func (m *Servers) InstallConfig(cfg *config.Config, entry mcp.Entry, installDir string, values map[string]string) map[string]any {
	out := entryConfig(entry, installDir)
	for _, spec := range entry.Auth.Env {
		if v, ok := values[spec.Name]; ok && !spec.Secret && v != "" {
			out = replaceRef(out, spec.Name, v).(map[string]any)
		}
	}
	out["enabled"] = true
	prior := table(m.Stored(cfg, entry.Name)["tools"])
	switch {
	case prior["include"] != nil:
		out["tools"] = map[string]any{"include": prior["include"]}
	case prior["exclude"] != nil:
		out["tools"] = map[string]any{"exclude": prior["exclude"]}
	case len(entry.Tools.Excluded) > 0:
		out["tools"] = map[string]any{"exclude": anyList(entry.Tools.Excluded)}
	case len(entry.Tools.Enabled) > 0:
		out["tools"] = map[string]any{"include": anyList(entry.Tools.Enabled)}
	}
	return out
}

func anyList(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

// replaceRef recursively substitutes non-secret ${NAME} references in v with value.
func replaceRef(v any, name, value string) any {
	switch x := v.(type) {
	case string:
		return strings.ReplaceAll(x, "${"+name+"}", value)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = replaceRef(item, name, value)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = replaceRef(item, name, value)
		}
		return out
	}
	return v
}

// shaRef matches a git ref written as an abbreviated or full commit hash.
var shaRef = lazyRegexp(`^[0-9a-f]{7,40}$`)

// GitInstall clones a catalog entry's repository at its pinned ref and runs bootstrap steps, streaming output to out.
func (m *Servers) GitInstall(ctx context.Context, cfg *config.Config, entry mcp.Entry, out *bytes.Buffer) (string, error) {
	install := entry.Install
	if install == nil {
		return "", nil
	}
	root := filepath.Join(m.config.ProfileDir(cfg.Profile()), "mcp-installs")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	dest := filepath.Join(root, entry.Name)
	// Use the profile's command environment with interactive git prompts disabled.
	vars := m.helpers.Terminal.ChildEnv(cfg, map[string]string{"GIT_TERMINAL_PROMPT": "0", "GCM_INTERACTIVE": "never", "GIT_ASKPASS": "",
		"SSH_ASKPASS": ""})
	key, _ := terminal.PathKey(vars)
	git := packages.Which("git", vars[key])
	if git == "" {
		return "", &InstallError{Class: "git_missing", Msg: "Installing this MCP server requires git, which was not found on PATH. Install git and try again."}
	}
	if _, err := os.Stat(dest); err == nil {
		fmt.Fprintf(out, "  Removing existing directory at %s\n", dest)
		if err := os.RemoveAll(dest); err != nil {
			return "", err
		}
	}
	fmt.Fprintf(out, "  Downloading %s at %s into %s\n", install.URL, install.Ref, dest)
	// fail saves the full install log on failure and includes its path in the returned error.
	fail := func(class, msg string) (string, error) {
		if log := packages.Keep(cfg, "mcp-"+entry.Name, out.String()); log != "" {
			msg += " Full log saved to " + log + "."
		}
		return "", &InstallError{Class: class, Msg: msg}
	}
	if strings.HasPrefix(install.URL, "-") || strings.HasPrefix(install.Ref, "-") {
		return fail("clone_failed", "Invalid git repository URL or ref.")
	}
	env := proc.Environ(vars)
	execStep := func(cmd *exec.Cmd) (int, error) {
		if err := ctx.Err(); err != nil {
			return -1, err
		}
		terminal.NewSession(cmd)
		proc.HideWindow(cmd)
		if err := cmd.Start(); err != nil {
			return -1, err
		}
		watched := terminal.Watch(cmd)
		if sup, ok := m.owner.(*terminal.Supervisor); ok && sup != nil {
			watched.Own(sup)
			defer watched.Release()
		} else if m.owner != nil {
			pid := watched.Pid()
			m.owner.Own(pid)
			defer m.owner.Release(pid)
		}
		stop := context.AfterFunc(ctx, watched.KillTree)
		code, _ := watched.Wait(0)
		stop()
		watched.KillTree()
		if err := ctx.Err(); err != nil {
			return code, err
		}
		if code != 0 {
			return code, fmt.Errorf("process exited with code %d", code)
		}
		return 0, nil
	}
	run := func(args ...string) error {
		cmd := exec.Command(git, args...)
		cmd.Env = env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		_, err := execStep(cmd)
		if err != nil && strings.TrimSpace(stderr.String()) != "" {
			fmt.Fprintln(out, "  "+strings.TrimSpace(stderr.String()))
		}
		return err
	}
	sha := shaRef().MatchString(install.Ref)
	if !sha {
		if run("clone", "--depth", "1", "--branch", install.Ref, "--", install.URL, dest) != nil {
			os.RemoveAll(dest)
			sha = true
		}
	}
	if sha {
		if run("clone", "--", install.URL, dest) != nil {
			return fail("clone_failed", "Could not clone "+install.URL+" with git.")
		}
		if run("-C", dest, "checkout", install.Ref, "--") != nil {
			return fail("clone_failed", "Could not check out ref "+install.Ref+" with git.")
		}
	}
	for _, step := range install.Bootstrap {
		fmt.Fprintf(out, "  $ %s\n", step)
		cmd := exec.Command(packages.Lookup("sh", vars), "-c", step)
		if runtime.GOOS == "windows" {
			cmd = exec.Command(packages.Lookup("cmd", vars), "/C", step)
		}
		cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dest, env, out, out
		if code, err := execStep(cmd); err != nil {
			return fail("bootstrap_failed", fmt.Sprintf("Setup step %s exited with code %d.", step, code))
		}
	}
	return dest, nil
}

// InstallError classifies a catalog installation failure.
type InstallError struct {
	Class string
	Msg   string
}

func (e *InstallError) Error() string { return e.Msg }

// Uninstall removes a catalog-installed server configuration and its cloned directory.
func (m *Servers) Uninstall(cfg *config.Config, name string) (bool, error) {
	if !config.Named(name) {
		return false, fmt.Errorf("“%s” is not a valid MCP server name. Use lowercase letters, digits, dashes, and underscores.", name)
	}
	removed, err := m.Remove(cfg, name)
	if err != nil {
		return removed, err
	}
	clone := filepath.Join(m.config.ProfileDir(cfg.Profile()), "mcp-installs", name)
	if _, err := os.Stat(clone); err == nil {
		if err := os.RemoveAll(clone); err != nil {
			return removed, err
		}
		removed = true
	}
	return removed, nil
}
