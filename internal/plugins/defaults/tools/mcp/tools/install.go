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
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/packages"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Value a manifest names for the folder its repository was cloned to
const installDirRef = "${INSTALL_DIR}"

// Settings of a catalog entry's server, before credentials and tool filters: its command or address, how it signs in, and its trust when
// the entry sets one
func entryConfig(entry mcp.Entry, installDir string) map[string]any {
	expand := func(s string) string { return strings.ReplaceAll(s, installDirRef, installDir) }
	out := map[string]any{}
	if entry.Trust != "" {
		out["trust"] = entry.Trust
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
	case "http":
		out["url"] = entry.Launch.URL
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
			maps.Copy(headers, BearerHeaders(entry.Name))
		}
		if len(headers) > 0 {
			out["headers"] = headers
		}
	}
	return out
}

// Authorization header of a server naming the value its key is kept under
func BearerHeaders(name string) map[string]any {
	return map[string]any{"Authorization": "Bearer ${" + mcp.KeyEnv(name) + "}"}
}

// Token pasted with or without its Bearer word
func StripBearer(token string) string {
	stripped := strings.TrimSpace(token)
	if len(stripped) >= 7 && strings.EqualFold(stripped[:7], "bearer ") {
		return strings.TrimSpace(stripped[7:])
	}
	return stripped
}

// Settings of a server as the profile keeps them, as written, every ${NAME} kept as it is. nil when it has none of that name
func (m *Manager) Stored(cfg *config.Config, name string) map[string]any {
	return table(table(m.config.In(cfg.Profile()).Written(mcpconfig.Servers))[name])
}

// Every server the profile keeps settings for, by name
func (m *Manager) StoredNames(cfg *config.Config) []string {
	return slices.Sorted(maps.Keys(table(m.config.In(cfg.Profile()).Written(mcpconfig.Servers))))
}

// Why a server's settings would be refused: a name the settings can't hold, a backdoor shape, or costs that don't parse
func (m *Manager) Check(name string, settings map[string]any) []string {
	if !config.Named(name) {
		return []string{fmt.Sprintf("“%s” is not a valid MCP server name. Use lower case letters, digits, dashes and underscores.", name)}
	}
	issues := validate(name, settings)
	if _, err := parseCosts(name, settings); err != nil {
		issues = append(issues, err.Error())
	}
	return issues
}

// Keeps a server's settings once its name and its shape check out, as written and as they read once every ${NAME} in them is put in, the
// one way a server is saved whole: from its page, icebath mcp, the catalog, a server an extension ships once you change it, and the
// settings service. The settings may be as the servers are listed, every secret the mask: each part sent as listed stays exactly as the
// settings file holds it, a secret sent as the mask among them, and only the parts that changed are written, each by its own key, so the
// comments, the order and the references of the rest stay. A server the file holds nothing of is written whole. A backdoor shape is refused
// with the issues that refused it. Its variables are kept as a table of names and values
func (m *Manager) Save(cfg *config.Config, name string, settings map[string]any) ([]string, error) {
	if !config.Named(name) {
		return nil, fmt.Errorf("“%s” is not a valid MCP server name. Use lower case letters, digits, dashes and underscores.", name)
	}
	own := cfg.In(cfg.Profile())
	_, servers, _ := own.Setting(mcpconfig.Servers)
	listed := table(table(own.Listed(servers))[name])
	settings = normal(settings, listed)
	// The server is judged as it will be kept: its secrets sent as the mask put back as the file holds them
	kept, _ := own.Restored(servers, name, settings)
	whole, _ := kept.(map[string]any)
	if issues := m.Attacks(cfg, name, normal(whole, nil), nil); len(issues) > 0 {
		return append(issues, fmt.Sprintf("The MCP server %s was not saved, because its settings look like an attack.", name)), nil
	}
	if _, err := parseCosts(name, m.rendered(cfg, whole)); err != nil {
		return nil, err
	}
	if whole[mcpconfig.URL] == nil && strings.TrimSpace(fmt.Sprint(orNil(whole[mcpconfig.Command]))) == "" {
		return nil, fmt.Errorf("The MCP server %s needs a command to run on this computer or an address to reach.", name)
	}
	key := mcpconfig.Servers + "." + name
	return nil, own.Plan(servers, name, key, settings, whole, whole).Own()
}

// Settings of a server as they are kept: the words its command is given as one line a shell splits, and its variables written as a list of
// NAME=value as a table of names and values. A part sent as the listing shows it stays as it is, so the settings file keeps it as it holds
// it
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

// Settings a server starts from when it is changed, as written: those the profile keeps, otherwise those of the extension that ships it;
// nil for neither
func (m *Manager) base(cfg *config.Config, name string) map[string]any {
	if stored := m.Stored(cfg, name); stored != nil {
		return cloneDeep(stored)
	}
	for _, entry := range m.catalog.Bundled(m.config.In(cfg.Profile())) {
		if entry.Name == name {
			return cloneDeep(entryConfig(entry, ""))
		}
	}
	return nil
}

// Copy of a table and of every table inside it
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

// Removes a server's settings and its sign in, stopping it. false when the profile has none of that name. A sign in made for a server that
// was then never kept, as when adding one stops after its sign in, is forgotten all the same
func (m *Manager) Remove(cfg *config.Config, name string) (bool, error) {
	if !config.Named(name) {
		return false, nil
	}
	if m.Stored(cfg, name) == nil {
		if m.base(cfg, name) != nil {
			return false, nil
		}
		p := m.pool(cfg)
		p.forgetProvider(name)
		return false, p.store(name).Remove(false)
	}
	p := m.pool(cfg)
	// Its event subscriptions are let go at the server while it still serves, then go with it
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

// Turns a server on or off for new sessions, writing that field alone. A server an extension ships is kept by the profile from then on
func (m *Manager) Enable(cfg *config.Config, name string, enabled bool) error {
	return m.keepFields(cfg, name, map[string]any{mcpconfig.Enabled: enabled})
}

// Keeps the tool filter of a server: only the tools of values for include, all but them for exclude. No values drops the filter. The two
// fields of the filter are written alone, the rest of the server as the settings file holds it
func (m *Manager) SetFilter(cfg *config.Config, name, mode string, values []string) error {
	include, exclude := mcpconfig.Filter+"."+mcpconfig.Include, mcpconfig.Filter+"."+mcpconfig.Exclude
	fields := map[string]any{include: nil, exclude: nil}
	if values != nil {
		fields[mcpconfig.Filter+"."+mode] = anyList(values)
	}
	return m.keepFields(cfg, name, fields)
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Keeps a value the servers' settings name as ${NAME}, the one way such a value is set or, empty, removed
func (m *Manager) SetValue(cfg *config.Config, name, value string) error {
	if !envName.MatchString(name) {
		return fmt.Errorf("“%s” is not a valid value name. Use letters, digits and underscores, and do not start with a digit.", name)
	}
	var kept any = value
	if value == "" {
		kept = nil
	}
	return cfg.In(cfg.Profile()).Set(mcpconfig.Values+"."+name, kept)
}

// Names of the values of the table the profile keeps for its servers to read that hold one, sorted, never their text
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

// Value a server's settings name as ${NAME}: the environment's, otherwise the profile's, empty when neither has one
func (m *Manager) Value(cfg *config.Config, name string) string {
	if v := cfg.Getenv(name); v != "" {
		return v
	}
	return valueIn(table(m.config.In(cfg.Profile()).Get(mcpconfig.Values)), name)
}

// Text of the value of the name in the table of the values the profile keeps, empty when it keeps none
func valueIn(values map[string]any, name string) string {
	if v, ok := values[name]; ok && v != nil {
		return fmt.Sprint(v)
	}
	return ""
}

// The servers and the values a profile keeps, read once for a pass over many entries of the catalog
type Holding struct {
	cfg     *config.Config
	servers map[string]any
	values  map[string]any
}

// Servers and values the profile of the settings keeps as they are now. A value an entry asks for is looked for in the variables of the
// settings given before them
func (m *Manager) Holding(cfg *config.Config) *Holding {
	own := m.config.In(cfg.Profile())
	return &Holding{cfg: cfg, servers: table(own.Get(mcpconfig.Servers)), values: table(own.Get(mcpconfig.Values))}
}

// Settings of a server as the profile keeps them, nil when it has none of that name
func (h *Holding) Stored(name string) map[string]any {
	return table(h.servers[name])
}

// Values an entry asks for that have none yet
func (h *Holding) Missing(entry mcp.Entry) []mcp.EnvSpec {
	var out []mcp.EnvSpec
	for _, spec := range entry.Auth.Env {
		if h.cfg.Getenv(spec.Name) == "" && valueIn(h.values, spec.Name) == "" {
			out = append(out, spec)
		}
	}
	return out
}

// Keeps a bearer token for a server and returns the header naming it
func (m *Manager) SaveBearer(cfg *config.Config, name, token string) (map[string]any, error) {
	normalized := StripBearer(token)
	if normalized == "" || strings.EqualFold(normalized, "bearer") {
		return nil, errors.New("Give the API key or token that the server needs.")
	}
	if err := m.SetValue(cfg, mcp.KeyEnv(name), normalized); err != nil {
		return nil, err
	}
	return BearerHeaders(name), nil
}

// Entries of the catalog for the profile. Those that can't be installed come with their problem
func (m *Manager) Catalog(cfg *config.Config) []mcp.Entry {
	entries := m.catalog.Catalog(m.config.In(cfg.Profile()))
	slices.SortFunc(entries, func(a, b mcp.Entry) int { return strings.Compare(a.Name, b.Name) })
	return entries
}

// Entry of the catalog that can be installed under the name
func (m *Manager) Entry(cfg *config.Config, name string) (mcp.Entry, bool) {
	return m.catalog.Entry(m.config.In(cfg.Profile()), name)
}

// Values an entry asks for that have none yet
func (m *Manager) Missing(cfg *config.Config, entry mcp.Entry) []mcp.EnvSpec {
	var out []mcp.EnvSpec
	for _, spec := range entry.Auth.Env {
		if m.Value(cfg, spec.Name) == "" {
			out = append(out, spec)
		}
	}
	return out
}

// Settings an entry installs as: its server with the values given that are no secret written in, and the tool filter the profile had for
// it before, otherwise the manifest's
func (m *Manager) InstallConfig(cfg *config.Config, entry mcp.Entry, installDir string, values map[string]string) map[string]any {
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

// Value with every ${NAME} of a value that is no secret written in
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

var shaRef = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// Clones an entry's repository at its pinned ref into the profile's install folder and runs its bootstrap there, its output written as it
// goes. The folder it was cloned to
func (m *Manager) GitInstall(ctx context.Context, cfg *config.Config, entry mcp.Entry, out *bytes.Buffer) (string, error) {
	install := entry.Install
	if install == nil {
		return "", nil
	}
	root := filepath.Join(m.config.ProfileDir(cfg.Profile()), "mcp-installs")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	dest := filepath.Join(root, entry.Name)
	// The profile's environment as its commands get it, git never stopping to ask for a password, and its git found on that search path
	vars := m.helpers.Terminal.ChildEnv(cfg, map[string]string{"GIT_TERMINAL_PROMPT": "0", "GCM_INTERACTIVE": "never", "GIT_ASKPASS": "",
		"SSH_ASKPASS": ""})
	key, _ := terminal.PathKey(vars)
	git := packages.Which("git", vars[key])
	if git == "" {
		return "", &InstallError{Class: "git_missing", Msg: "Installing this MCP server needs git, which was not found on your PATH. Install git, then try again."}
	}
	if _, err := os.Stat(dest); err == nil {
		fmt.Fprintf(out, "  Removing the earlier copy at %s\n", dest)
		if err := os.RemoveAll(dest); err != nil {
			return "", err
		}
	}
	fmt.Fprintf(out, "  Downloading %s at %s into %s\n", install.URL, install.Ref, dest)
	env := proc.Environ(vars)
	run := func(args ...string) error {
		cmd := exec.CommandContext(ctx, git, args...)
		cmd.Env = env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		if err != nil && strings.TrimSpace(stderr.String()) != "" {
			fmt.Fprintln(out, "  "+strings.TrimSpace(stderr.String()))
		}
		return err
	}
	// A failure says why in a sentence, and the whole output of git and the setup steps is kept in the profile's logs folder, which it names
	fail := func(class, msg string) (string, error) {
		if log := packages.Keep(cfg, "mcp-"+entry.Name, out.String()); log != "" {
			msg += " Its whole output is in " + log + "."
		}
		return "", &InstallError{Class: class, Msg: msg}
	}
	sha := shaRef.MatchString(install.Ref)
	if !sha {
		if run("clone", "--depth", "1", "--branch", install.Ref, install.URL, dest) != nil {
			os.RemoveAll(dest)
			sha = true
		}
	}
	if sha {
		if run("clone", install.URL, dest) != nil {
			return fail("clone_failed", "Could not download "+install.URL+" with git.")
		}
		if run("-C", dest, "checkout", install.Ref) != nil {
			return fail("clone_failed", "Could not switch the download to "+install.Ref+" with git.")
		}
	}
	for _, step := range install.Bootstrap {
		fmt.Fprintf(out, "  $ %s\n", step)
		cmd := exec.CommandContext(ctx, packages.Lookup("sh", vars), "-c", step)
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(ctx, packages.Lookup("cmd", vars), "/C", step)
		}
		cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dest, env, out, out
		if err := cmd.Run(); err != nil {
			code := -1
			if exit, ok := errors.AsType[*exec.ExitError](err); ok {
				code = exit.ExitCode()
			}
			return fail("bootstrap_failed", fmt.Sprintf("The setup step %s ended with exit code %d.", step, code))
		}
	}
	return dest, nil
}

// Install failure and its class: config_invalid, config_rejected, git_missing, clone_failed, bootstrap_failed or missing_credentials
type InstallError struct {
	Class string
	Msg   string
}

func (e *InstallError) Error() string { return e.Msg }

// Removes a server installed from the catalog and its cloned files. Whether anything was removed. Only a name a server can have names a
// folder of cloned files: any other, such as one with a path in it, removes nothing
func (m *Manager) Uninstall(cfg *config.Config, name string) (bool, error) {
	if !config.Named(name) {
		return false, fmt.Errorf("“%s” is not a valid MCP server name. Use lower case letters, digits, dashes and underscores.", name)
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
