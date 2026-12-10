package app

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	mcpv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Probe timeout in seconds when adding an HTTP MCP server.
const probeWait = 15

// made tracks secrets and sign-ins created during an add flow for rollback on cancel or failure.
type made struct {
	values []string
	signed bool
}

// add starts the interactive flow to add a custom or catalog MCP server.
func (s *servers) add() tea.Cmd {
	s.hub.Busy("Reading the catalog...")
	return tui.Call(s.hub, func() (*mcpv1.CatalogResponse, error) {
		return s.service.Catalog(s.kit.Env.Ctx, &mcpv1.CatalogRequest{Profile: s.profile})
	}, func(response *mcpv1.CatalogResponse) tea.Cmd {
		s.hub.Quiet()
		entries := map[string]*mcpv1.Entry{}
		choices := []tui.Choice{{ID: "", Title: "Custom", Detail: "A command on this computer, or an address"}}
		for _, entry := range response.GetEntries() {
			if entry.GetInstalled() || entry.GetProblem() != "" {
				continue
			}
			entries[entry.GetName()] = entry
			// Sanitize untrusted catalog entry names and descriptions before display.
			choices = append(choices, tui.Choice{ID: entry.GetName(), Title: plain(entry.GetName()), Detail: plain(entry.GetDescription())})
		}
		f := s.kit.Flow(s.hub, "Add")
		return f.Pick("Choose a server.", choices, "", func(choice tui.Choice) tea.Cmd {
			if choice.ID == "" {
				return s.own(f)
			}
			return s.fromCatalog(f, entries[choice.ID])
		})
	})
}

// own prompts for a custom server name, connection type, and required fields.
func (s *servers) own(f *tui.Flow) tea.Cmd {
	name := cards.Field{ID: "name", Label: "Name", Help: "Lowercase letters, digits, - and _.",
		Check: s.free}
	return f.Ask("", []cards.Field{name}, "", func(named map[string]string) tea.Cmd {
		server := strings.TrimSpace(named["name"])
		return f.Pick("Choose a connection method.", ways, "", func(choice tui.Choice) tea.Cmd {
			switch choice.ID {
			case byCommand:
				return f.Ask("Enter the command that starts the server.", commandFields(), "Add", func(values map[string]string) tea.Cmd {
					settings := map[string]any{"enabled": true, "command": strings.TrimSpace(values["command"])}
					if args := strings.TrimSpace(values["args"]); args != "" {
						settings["args"] = args
					}
					return s.added(f, server, settings, "", "", made{})
				})
			case byAddress:
				return f.Ask("", []cards.Field{addressField()}, "Add", func(values map[string]string) tea.Cmd {
					return s.reach(f, server, strings.TrimSpace(values["url"]))
				})
			}
			return f.Ask("", []cards.Field{addressField()}, "Sign in", func(values map[string]string) tea.Cmd {
				settings := map[string]any{"enabled": true, "url": strings.TrimSpace(values["url"]), "auth": "oauth"}
				return s.signFirst(f, server, settings, nil, "")
			})
		})
	})
}

// free validates a new server name and returns an error message if invalid or taken.
func (s *servers) free(typed string) string {
	typed = strings.TrimSpace(typed)
	switch {
	case typed == "":
		return "Give the server a name."
	case !config.Named(typed):
		return "Use only lowercase letters, digits, - and _."
	case s.find(typed) != nil:
		return "A server named " + typed + " already exists. Choose another name."
	}
	return ""
}

// reach probes an HTTP server URL before saving, prompting for a bearer token if auth is required.
func (s *servers) reach(f *tui.Flow, name, url string) tea.Cmd {
	settings := map[string]any{"enabled": true, "url": url}
	data, _ := json.Marshal(settings)
	s.hub.Busy("Trying " + plain(url) + "...")
	return tui.Call(s.hub, func() (*mcpv1.ProbeResponse, error) {
		return s.service.Probe(s.kit.Env.Ctx, &mcpv1.ProbeRequest{Profile: s.profile, Name: name, Settings: string(data), ConnectTimeout: probeWait})
	}, func(r *mcpv1.ProbeResponse) tea.Cmd {
		s.hub.Quiet()
		switch {
		case r.GetOk():
			return s.added(f, name, settings, "", "", made{})
		case r.GetClass() == "auth_required":
			token := cards.Field{ID: "token", Label: "Token", Kind: cards.FieldSecret,
				Help: "Server API key or token. Saved with your MCP values."}
			return f.Ask("This server requires a token.", []cards.Field{token}, "Add", func(values map[string]string) tea.Cmd {
				return s.bearer(f, name, settings, strings.TrimSpace(values["token"]))
			})
		}
		return s.added(f, name, settings, "Could not connect yet: "+strs.Full(r.GetError()), "", made{})
	})
}

// bearer saves an API token and attaches its Authorization header to settings.
func (s *servers) bearer(f *tui.Flow, name string, settings map[string]any, token string) tea.Cmd {
	s.hub.Busy("Saving the token...")
	return tui.Call(s.hub, func() (*mcpv1.SaveBearerResponse, error) {
		return s.service.SaveBearer(s.kit.Env.Ctx, &mcpv1.SaveBearerRequest{Profile: s.profile, Name: name, Token: token})
	}, func(r *mcpv1.SaveBearerResponse) tea.Cmd {
		var headers map[string]any
		json.Unmarshal([]byte(r.GetHeaders()), &headers)
		settings["headers"] = headers
		return s.added(f, name, settings, "", "", made{values: []string{r.GetKey()}})
	})
}

// signFirst runs OAuth sign-in before saving a new server, rolling back on failure or cancellation.
func (s *servers) signFirst(f *tui.Flow, name string, settings map[string]any, values map[string]string, notice string) tea.Cmd {
	data, _ := json.Marshal(settings)
	request := &mcpv1.LoginRequest{Profile: s.profile, Name: name, Settings: string(data)}
	// Roll back any stored sign-in or client registration before showing the error.
	forget := func(said string) tea.Cmd {
		s.hub.Busy("Undoing the sign-in...")
		return tui.Async(func() func() tea.Cmd {
			s.undo(name, made{signed: true})
			return func() tea.Cmd { return s.hub.Fail(said) }
		})
	}
	return signin(s.kit, s.hub, s.service, request, notice, true, func(event *mcpv1.LoginEvent) tea.Cmd {
		switch {
		case event.GetError() != "":
			return forget("Couldn't sign in to " + name + ", so it was not added. " + strs.Full(event.GetError()))
		case event.GetNoToken():
			return forget("The sign-in to " + name + " did not complete. The server was not added. Try again.")
		}
		return s.keepValues(f, name, settings, values, "", made{signed: true})
	}, func() tea.Cmd {
		// Roll back partial sign-in state if the user closes the page early.
		return tui.Async(func() func() tea.Cmd {
			s.undo(name, made{signed: true})
			return func() tea.Cmd { return nil }
		})
	})
}

// fromCatalog prompts for required catalog values before installing the server.
func (s *servers) fromCatalog(f *tui.Flow, entry *mcpv1.Entry) tea.Cmd {
	notice := strings.TrimSpace(entry.GetPostInstall())
	var fields []cards.Field
	for _, spec := range entry.GetMissing() {
		if !spec.GetRequired() {
			continue
		}
		kind := cards.FieldText
		if spec.GetSecret() {
			kind = cards.FieldSecret
		}
		// Sanitize untrusted catalog field prompts, names, and defaults before display.
		help := cmp.Or(strs.Full(plain(spec.GetPrompt())), "The value "+plain(entry.GetName())+" asks for.")
		fields = append(fields, cards.Field{ID: spec.GetName(), Label: plain(spec.GetName()), Kind: kind, Value: plain(spec.GetDefault()), Help: help,
			Check: func(typed string) string {
				if strings.TrimSpace(typed) == "" {
					return "This value is required."
				}
				return ""
			}})
	}
	if len(fields) == 0 {
		return s.install(f, entry, nil, notice)
	}
	intro := strings.TrimSpace(notice + "\n" + entry.GetName() + " can't run without these values.")
	return f.Ask(intro, fields, "Add", func(values map[string]string) tea.Cmd {
		return s.install(f, entry, values, "")
	})
}

// install clones source-based servers, builds initial config, and completes sign-in or saving.
func (s *servers) install(f *tui.Flow, entry *mcpv1.Entry, values map[string]string, notice string) tea.Cmd {
	name := entry.GetName()
	s.hub.Busy("Adding " + plain(name) + "...")
	return tui.Call(s.hub, func() (map[string]any, error) {
		ctx := s.kit.Env.Ctx
		dir := ""
		if entry.GetFromSource() {
			cloned, err := s.service.GitInstall(ctx, &mcpv1.GitInstallRequest{Profile: s.profile, Entry: name})
			if err != nil {
				return nil, err
			}
			if cloned.GetError() != "" {
				return nil, fmt.Errorf("Couldn't download %s. %s", name, strs.Full(cloned.GetError()))
			}
			dir = cloned.GetDir()
		}
		installed, err := s.service.InstallConfig(ctx, &mcpv1.InstallConfigRequest{Profile: s.profile, Entry: name, InstallDir: dir, Values: values})
		if err != nil {
			return nil, err
		}
		settings := map[string]any{}
		return settings, json.Unmarshal([]byte(installed.GetSettings()), &settings)
	}, func(settings map[string]any) tea.Cmd {
		s.hub.Quiet()
		secret := map[string]bool{}
		for _, spec := range entry.GetRequires() {
			secret[spec.GetName()] = spec.GetSecret()
		}
		kept := map[string]string{}
		for key, value := range values {
			if value = strings.TrimSpace(value); value != "" && secret[key] {
				kept[key] = value
			}
		}
		if entry.GetAuth() == "oauth" && entry.GetProvider() == "" {
			return s.signFirst(f, name, settings, kept, notice)
		}
		return s.keepValues(f, name, settings, kept, notice, made{})
	})
}

// keepValues saves required secret values before storing the server config, rolling back on error.
func (s *servers) keepValues(f *tui.Flow, name string, settings map[string]any, values map[string]string, notice string, kept made) tea.Cmd {
	if len(values) == 0 {
		return s.added(f, name, settings, "", notice, kept)
	}
	ctx := s.kit.Env.Ctx
	s.hub.Busy("Adding " + plain(name) + "...")
	return tui.Async(func() func() tea.Cmd {
		var failed error
		for _, key := range slices.Sorted(maps.Keys(values)) {
			if _, failed = s.service.SetValue(ctx, &mcpv1.SetValueRequest{Profile: s.profile, Name: key, Value: values[key]}); failed != nil {
				break
			}
			kept.values = append(kept.values, key)
		}
		if failed != nil {
			s.undo(name, kept)
		}
		return func() tea.Cmd {
			if failed != nil {
				return s.hub.Fail(name + " was not added. " + strs.Full(lang.Reason(failed)))
			}
			return s.added(f, name, settings, "", notice, kept)
		}
	})
}

// undo rolls back secrets and sign-ins created during an aborted add flow.
func (s *servers) undo(name string, kept made) {
	ctx := s.kit.Env.Ctx
	for _, key := range kept.values {
		s.service.SetValue(ctx, &mcpv1.SetValueRequest{Profile: s.profile, Name: key})
	}
	if kept.signed {
		s.service.Remove(ctx, &mcpv1.RemoveRequest{Profile: s.profile, Name: name})
	}
}

// added validates and saves the new server config, rolling back created values on rejection.
func (s *servers) added(f *tui.Flow, name string, settings map[string]any, after, notice string, kept made) tea.Cmd {
	data, err := json.Marshal(settings)
	if err != nil {
		return s.hub.Fail(err.Error())
	}
	s.hub.Busy("Adding " + plain(name) + "...")
	ctx := s.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		saved, err := s.service.Save(ctx, &mcpv1.SaveRequest{Profile: s.profile, Name: name, Settings: string(data)})
		refused := ""
		switch issues := saved.GetIssues(); {
		case err != nil:
			refused = name + " was not added. " + strs.Full(lang.Reason(err))
		case len(issues) > 0:
			refused = name + " was not added. " + sentences(issues)
		}
		if refused != "" {
			s.undo(name, kept)
		}
		return func() tea.Cmd {
			if refused != "" {
				return s.hub.Fail(refused)
			}
			cmds := []tea.Cmd{f.End(), s.hub.Done(strings.TrimSpace("Added " + name + ". " + after)), s.load(name), s.options.Load(nil)}
			if notice != "" {
				cmds = append(cmds, s.kit.WM.Toast(notice, wm.Info, 2*wm.DefaultToastTTL))
			}
			return tea.Batch(cmds...)
		}
	})
}
