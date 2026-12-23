package tools

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// AddressWait is how long Add waits for an address to answer when the caller names no limit.
const AddressWait = 15 * time.Second

// Adding says what Add adds.
type Adding struct {
	// Name of the new server. Empty takes the catalog entry's name.
	Name string
	// Catalog entry to install, empty for a server given by Command or URL.
	Entry string
	// Program that starts a local server on the server's computer, its arguments, and the variables it gets.
	Command string
	Args    []string
	Env     map[string]string
	// Address of a remote server.
	URL string
	// How a remote server signs in: "" probes it and reports a refusal with Class "auth_required", "oauth" signs in before the server
	// is saved, and "header" sends Token as a bearer header.
	Auth string
	// Bearer token for an address that asks for one. Empty reuses one saved for a server of this name before.
	Token string
	// Values a catalog entry asks for, by variable name.
	Values map[string]string
	// How long the probe may take: AddressWait for an address and the server's start limit for a command when zero.
	ConnectTimeout time.Duration
	// Replace a server of the same name instead of refusing.
	Replace bool
	// Save a server whose probe failed, turned off, instead of refusing it.
	KeepWhenUnreachable bool
	// Tools to turn on, every other one off. Empty keeps the catalog entry's choice, or every tool.
	Include []string
	// Sign-in flow, "browser" or "device", and the loopback address a client receives the browser's callback on.
	Flow, ClientRedirect string
}

// Added is how an Add ended.
type Added struct {
	Added bool
	Name  string
	// Why the server was not added, in a sentence that says what to do.
	Error string
	// What the settings check refused.
	Issues []string
	// "auth_required" when the address asks for a token, "values_required" when the catalog entry needs Missing, otherwise the failure
	// class of the probe or the install.
	Class   string
	Missing []mcp.EnvSpec
	// What the person should know: the catalog entry's note after installing, or why the server was saved turned off.
	Notice string
	// Tools the server offered when it was probed or signed in.
	Tools int
	// Whether it was saved turned on.
	Enabled bool
	// The sign-in Add started and did not wait for, when it was given no signing: the server is saved once it succeeds.
	Pending *Signin
}

// adding is what one Add did so far, which a failure undoes.
type adding struct {
	m    *Servers
	cfg  *config.Config
	name string
	// Values Add saved, with the value each one had before, empty for one that had none.
	values map[string]string
	// A sign-in Add finished, and whether the profile had a server of that name before.
	signed, existed bool
	// The folder a source install cloned, when Add made it.
	cloned string
}

// keep saves value as the variable name, remembering what it had before so undo restores it.
func (a *adding) keep(name, value string) error {
	if _, kept := a.values[name]; !kept {
		a.values[name] = valueIn(table(a.m.config.In(a.cfg.Profile()).Get(mcpconfig.Values)), name)
	}
	return a.m.SetValue(a.cfg, name, value)
}

// undo takes back everything the Add did: the values it saved get what they held before, a sign-in it finished is cleared (with the
// server of a name that was new), and a folder it cloned is removed.
func (a *adding) undo() {
	for _, name := range slices.Sorted(maps.Keys(a.values)) {
		a.m.SetValue(a.cfg, name, a.values[name])
	}
	if a.signed {
		if a.existed {
			a.m.Logout(a.cfg, a.name, false)
		} else {
			a.m.Remove(a.cfg, a.name)
		}
	}
	if a.cloned != "" {
		os.RemoveAll(a.cloned)
	}
}

// failed undoes what the Add did and returns how it ended, with why.
func (a *adding) failed(out Added, why string) Added {
	a.undo()
	out.Added, out.Error = false, why
	return out
}

// Add adds a server to cfg's profile in one step, the way the person asked for it: a command, an address, or a catalog entry. It checks
// the name and what the server runs or contacts, probes it and reuses or saves a bearer token for an address that asks for one, installs
// a catalog entry with its values, signs in to a server that signs in with OAuth before anything is saved, turns on the tools asked for,
// and saves. Any failure, and the end of ctx, undoes everything Add did. signing hears the sign-in Add starts as soon as it has its link,
// and Add waits for it to end. With signing nil, Add returns once the sign-in started, with Pending set, and saves the server when it
// succeeds, or undoes what it did when it fails or expires.
func (m *Servers) Add(ctx context.Context, cfg *config.Config, a Adding, signing func(*Signin)) Added {
	var entry mcp.Entry
	if a.Entry != "" {
		found, ok := m.Entry(cfg, a.Entry)
		if !ok {
			return Added{Name: cmp.Or(a.Name, a.Entry), Error: fmt.Sprintf("No catalog entry named %q can be installed. Send /mcp catalog for "+
				"the entries.", a.Entry)}
		}
		entry = found
	}
	name := strings.TrimSpace(cmp.Or(a.Name, entry.Name))
	out := Added{Name: name}
	switch {
	case !config.Named(name):
		out.Error = fmt.Sprintf("“%s” is not a valid MCP server name. Use lowercase letters, digits, dashes, and underscores.", name)
		return out
	case a.Entry == "" && a.URL == "" && strings.TrimSpace(a.Command) == "":
		out.Error = "Give the server a command that starts it on the server's computer, or its address."
		return out
	case a.Entry == "" && a.URL != "" && strings.TrimSpace(a.Command) != "":
		out.Error = "Give the server a command or an address, not both."
		return out
	case a.URL != "" && len(a.Env) > 0:
		out.Error = "Variables go to a server that runs as a command on the server's computer, not to one reached at an address."
		return out
	}
	existed := slices.Contains(m.StoredNames(cfg), name)
	if _, bundled := m.bundled(cfg, name); bundled {
		out.Error = fmt.Sprintf("An extension brings an MCP server named %s. Give the new server another name.", name)
		return out
	}
	if existed && !a.Replace {
		out.Error = fmt.Sprintf("An MCP server named %s exists. Give the new server another name, or replace it.", name)
		return out
	}
	if a.Entry != "" {
		return m.install(ctx, cfg, a, entry, name, existed, signing)
	}
	settings, err := given(a)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	if a.ConnectTimeout > 0 {
		settings["connect_timeout"] = a.ConnectTimeout.Seconds()
	}
	if issues := m.Check(name, settings); len(issues) > 0 {
		out.Issues, out.Error = issues, fmt.Sprintf("MCP server %s was not added, because its settings failed the check.", name)
		return out
	}
	job := &adding{m: m, cfg: cfg, name: name, values: map[string]string{}, existed: existed}
	if a.URL != "" && a.Auth == "oauth" {
		settings[mcpconfig.Auth] = "oauth"
		return m.signFirst(ctx, job, a, settings, out, "", signing)
	}
	if a.URL != "" && (a.Auth == "header" || a.Token != "") {
		if err := job.bearer(a.Token); err != nil {
			return job.failed(out, err.Error())
		}
		settings[mcpconfig.Headers] = BearerHeaders(name)
	}
	wait := a.ConnectTimeout
	if wait == 0 && a.URL != "" {
		wait = AddressWait
	}
	probe, err := m.Probe(ctx, cfg, name, settings, wait, nil)
	if failed, ok := errors.AsType[*ProbeError](err); ok && failed.Class == "auth_required" && a.URL != "" && settings[mcpconfig.Headers] == nil &&
		m.Value(cfg, mcp.KeyEnv(name)) != "" {
		// A token saved for a server of this name before is what the address asks for.
		settings[mcpconfig.Headers] = BearerHeaders(name)
		probe, err = m.Probe(ctx, cfg, name, settings, wait, nil)
	}
	if ctx.Err() != nil {
		return job.failed(out, fmt.Sprintf("Adding %s was canceled, so it was not added.", name))
	}
	if err != nil {
		failure, _ := errors.AsType[*ProbeError](err)
		if failure != nil {
			out.Class = failure.Class
		}
		switch {
		case out.Class == "auth_required" && settings[mcpconfig.Headers] == nil:
			return job.failed(out, fmt.Sprintf("The server at %s asks for a sign-in. Add it again with its API key or token, or have it "+
				"sign in with OAuth.", mcp.Redact(a.URL)))
		case !a.KeepWhenUnreachable:
			return job.failed(out, fmt.Sprintf("Could not connect to %s, so it was not added. %s %s", name, strs.Full(err.Error()),
				NextStep(name, err)))
		}
		settings[mcpconfig.Enabled] = false
		out.Notice = fmt.Sprintf("Could not connect to %s, so it was saved turned off. %s Turn it on with /mcp on %s once it answers.",
			name, strs.Full(err.Error()), name)
		return m.finish(job, settings, a.Include, nil, out)
	}
	settings[mcpconfig.Enabled] = true
	return m.finish(job, settings, a.Include, probe.Tools, out)
}

// given returns the settings of a server of the caller's own: the command, its arguments and variables, or the address.
func given(a Adding) (map[string]any, error) {
	if a.URL != "" {
		link := strings.TrimSpace(a.URL)
		if lower := strings.ToLower(link); !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://") {
			return nil, fmt.Errorf("The address %s does not start with http:// or https://.", mcp.Redact(link))
		}
		return map[string]any{mcpconfig.URL: link}, nil
	}
	settings := map[string]any{mcpconfig.Command: strings.TrimSpace(a.Command)}
	if len(a.Args) > 0 {
		settings[mcpconfig.Args] = anyList(a.Args)
	}
	if len(a.Env) > 0 {
		env := map[string]any{}
		for _, key := range slices.Sorted(maps.Keys(a.Env)) {
			if !envName().MatchString(key) {
				return nil, fmt.Errorf("“%s” is not a valid variable name. Use letters, digits, and underscores, and do not start with a digit.", key)
			}
			env[key] = a.Env[key]
		}
		settings[mcpconfig.Env] = env
	}
	return settings, nil
}

// bearer saves token as the bearer token of the server, or keeps the one saved before when token is empty.
func (a *adding) bearer(token string) error {
	key := mcp.KeyEnv(a.name)
	if strings.TrimSpace(token) == "" {
		if a.m.Value(a.cfg, key) == "" {
			return fmt.Errorf("MCP server %s needs its API key or token. Give it, and it is saved as %s.", a.name, key)
		}
		return nil
	}
	normalized := StripBearer(token)
	if normalized == "" || strings.EqualFold(normalized, "bearer") {
		return errors.New("Enter the API key or token required by the server.")
	}
	return a.keep(key, normalized)
}

// install adds the catalog entry as the server name: its required values, a clone for an entry built from source, its settings, the
// sign-in of an entry that signs in with its own OAuth, and the tools asked for.
func (m *Servers) install(ctx context.Context, cfg *config.Config, a Adding, entry mcp.Entry, name string, existed bool,
	signing func(*Signin)) Added {
	out := Added{Name: name, Notice: strings.TrimSpace(entry.PostInstall)}
	values := map[string]string{}
	for _, spec := range entry.Auth.Env {
		value := strings.TrimSpace(a.Values[spec.Name])
		switch {
		case value != "":
			values[spec.Name] = value
		case m.Value(cfg, spec.Name) != "":
		case spec.Default != "":
			values[spec.Name] = spec.Default
		case spec.Required:
			out.Missing = append(out.Missing, spec)
		}
	}
	if len(out.Missing) > 0 {
		names := make([]string, len(out.Missing))
		for i, spec := range out.Missing {
			names[i] = spec.Name
		}
		out.Class = "values_required"
		out.Error = fmt.Sprintf("%s needs %s. Give them, as /mcp install %s NAME=value does.", entry.Name, strs.And(names), entry.Name)
		return out
	}
	job := &adding{m: m, cfg: cfg, name: name, values: map[string]string{}, existed: existed}
	dir := ""
	if entry.Install != nil {
		clone := filepath.Join(m.config.ProfileDir(cfg.Profile()), "mcp-installs", entry.Name)
		_, before := os.Stat(clone)
		var log bytes.Buffer
		cloned, err := m.GitInstall(ctx, cfg, entry, &log)
		if before != nil {
			job.cloned = clone
		}
		if err != nil {
			if failure, ok := errors.AsType[*InstallError](err); ok {
				out.Class = failure.Class
			}
			return job.failed(out, fmt.Sprintf("Could not download %s, so it was not added. %s", entry.Name, strs.Full(err.Error())))
		}
		dir = cloned
	}
	secret := map[string]bool{}
	for _, spec := range entry.Auth.Env {
		secret[spec.Name] = spec.Secret
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if !secret[key] {
			continue
		}
		if err := job.keep(key, values[key]); err != nil {
			return job.failed(out, fmt.Sprintf("%s was not added, because saving %s failed: %s", name, key, strs.Full(err.Error())))
		}
	}
	settings := m.InstallConfig(cfg, entry, dir, values)
	if issues := m.Check(name, settings); len(issues) > 0 {
		out.Issues = issues
		return job.failed(out, fmt.Sprintf("The settings of the catalog entry %s failed the check, so it was not added.", entry.Name))
	}
	if entry.Auth.Type == "oauth" && entry.Auth.Provider == "" {
		return m.signFirst(ctx, job, a, settings, out, out.Notice, signing)
	}
	return m.finish(job, settings, a.Include, nil, out)
}

// signFirst signs in to the server with its unsaved settings and saves it once the sign-in succeeded. With signing, it tells signing
// about the sign-in and waits for it; without, it returns at once with Pending set and finishes when the sign-in ends.
func (m *Servers) signFirst(ctx context.Context, job *adding, a Adding, settings map[string]any, out Added, notice string,
	signing func(*Signin)) Added {
	settings[mcpconfig.Enabled] = true
	signin, err := m.LoginWith(job.cfg, job.name, settings, a.Flow, a.ClientRedirect)
	if err != nil {
		return job.failed(out, fmt.Sprintf("Could not start the sign-in to %s, so it was not added. %s", job.name, strs.Full(err.Error())))
	}
	if signing == nil {
		out.Pending = signin
		// The sign-in goes on after Add returns, and so does the rest of the add, which ends when the sign-in does.
		go func() {
			<-signin.Done
			m.signed(job, signin, settings, a.Include, Added{Name: job.name, Notice: notice})
		}()
		return out
	}
	signing(signin)
	select {
	case <-signin.Done:
	case <-ctx.Done():
		signin.Cancel(errors.New("Adding the server was canceled."))
		<-signin.Done
	}
	return m.signed(job, signin, settings, a.Include, out)
}

// signed finishes an add after its sign-in ended: it saves the server when the sign-in succeeded, and undoes the add otherwise.
func (m *Servers) signed(job *adding, signin *Signin, settings map[string]any, include []string, out Added) Added {
	switch {
	case signin.NoToken:
		return job.failed(out, fmt.Sprintf("The sign-in to %s did not finish, so it was not added. Try again.", job.name))
	case signin.Err != nil:
		return job.failed(out, fmt.Sprintf("Could not sign in to %s, so it was not added. %s", job.name, strs.Full(signin.Reason())))
	}
	job.signed = true
	return m.finish(job, settings, include, signin.Listed, out)
}

// finish turns on the tools include names, the others off, and saves the server, undoing the add when the save is refused. listed is
// what the server offered when it was probed or signed in, nil when it was not reached.
func (m *Servers) finish(job *adding, settings map[string]any, include []string, listed []Summary, out Added) Added {
	out.Tools = len(listed)
	if len(include) > 0 {
		if listed != nil {
			for _, want := range include {
				if !strings.ContainsAny(want, "*?[") && !slices.ContainsFunc(listed, func(tool Summary) bool { return tool.Name == want }) {
					return job.failed(out, fmt.Sprintf("%s offers no tool named %s, so it was not added. Name tools it offers.", job.name, want))
				}
			}
		}
		filter := table(settings[mcpconfig.Filter])
		if filter == nil {
			filter = map[string]any{}
		}
		delete(filter, mcpconfig.Exclude)
		filter[mcpconfig.Include] = anyList(include)
		settings[mcpconfig.Filter] = filter
	}
	issues, err := m.Save(job.cfg, job.name, settings)
	switch {
	case err != nil:
		return job.failed(out, fmt.Sprintf("%s was not added. %s", job.name, strs.Full(err.Error())))
	case len(issues) > 0:
		out.Issues = issues
		return job.failed(out, fmt.Sprintf("%s was not added, because its settings failed the check.", job.name))
	}
	out.Added = true
	out.Enabled = settings[mcpconfig.Enabled] != false
	return out
}
