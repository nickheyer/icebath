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

// Seconds a server being added gets to answer before it is stored unchecked
const probeWait = 15

// The values and the sign-in that adding a server stored before the server itself. When the server is not stored in the end, adding takes
// both back, so a server that was not added leaves nothing behind
type made struct {
	values []string
	signed bool
}

// Adds a server in steps, picked from the catalog or set up by hand. A custom server asks for a name and a connection method, then for the
// command that runs it or for its address, and for a token only when the server refuses to answer without a token. A catalog server asks
// only for the values it can't run without. Nothing is stored until the last step succeeds, and a server that signs in is stored once the
// sign-in succeeds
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
			// A catalog entry's name and description are another party's words, so each is made safe to draw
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

// Steps for a custom server: a name, a connection method, then the fields that method needs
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

// Checks a name typed for a new server and returns the problem with it, or an empty string when the name is usable
func (s *servers) free(typed string) string {
	typed = strings.TrimSpace(typed)
	switch {
	case typed == "":
		return "Give the server a name."
	case !config.Named(typed):
		return "Use only lowercase letters, digits, - and _."
	case s.find(typed) != nil:
		return "There is a server called " + typed + " already. Give this one another name."
	}
	return ""
}

// Tries a server reached at an address before storing it. A server that answers is stored, a server that refuses without a token asks for
// the token as the last step, and a server that can't be reached yet is stored unchanged with a note giving the reason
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
		return s.added(f, name, settings, "It couldn't be reached yet: "+strs.Full(r.GetError()), "", made{})
	})
}

// Keeps a server's token among the values and the server with the header that sends it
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

// Signs in to a server not stored yet. Once the sign-in succeeds, it sets the given values and stores the server. The catalog notice goes
// at the top of the sign-in page
func (s *servers) signFirst(f *tui.Flow, name string, settings map[string]any, values map[string]string, notice string) tea.Cmd {
	data, _ := json.Marshal(settings)
	request := &mcpv1.LoginRequest{Profile: s.profile, Name: name, Settings: string(data)}
	// Removes everything a failed sign-in stored, including the client it registered, then shows the failure. The server is not added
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
		// The page closed before the sign-in ended: the server is not added, and everything the sign-in started is undone
		return tui.Async(func() func() tea.Cmd {
			s.undo(name, made{signed: true})
			return func() tea.Cmd { return nil }
		})
	})
}

// Steps for a catalog server: a form for the required values it lacks, if any, shown below the catalog notice for the installing user,
// which explains how to get them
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
		// The catalog entry words the prompt, the label and the default, so each is made safe to draw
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

// Installs a catalog server. It clones the repository when the server runs from source, then stores the settings with the given values,
// after a sign-in for a server that signs in. A catalog notice not shown yet goes on the sign-in page, otherwise in a toast beside the
// note that the server was added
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

// Sets the values a new server reads, then stores the server. A value that can't be set ends the adding and takes back everything stored
// for the server so far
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

// Takes back what adding a server kept on the way, once the server is not kept: the values set for it, and its sign-in
func (s *servers) undo(name string, kept made) {
	ctx := s.kit.Env.Ctx
	for _, key := range kept.values {
		s.service.SetValue(ctx, &mcpv1.SetValueRequest{Profile: s.profile, Name: key})
	}
	if kept.signed {
		s.service.Remove(ctx, &mcpv1.RemoveRequest{Profile: s.profile, Name: name})
	}
}

// Stores a new server through the one call that checks the name and the settings, then ends the flow with the list reloaded on the server
// and a note saying it was added, plus any extra text the caller passed. A catalog notice for the installing user shows in a separate toast.
// When the server is refused, everything stored for it so far is taken back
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
