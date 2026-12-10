package app

import (
	"cmp"
	"strconv"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	browserv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// typeOwn is the choice ID for entering a custom path not in the list.
const typeOwn = "\x00"

// held decodes the YAML value for key in ask and returns its text, or an empty string when the value is missing or is not text.
func held(ask tui.Ask, key string) string {
	var text string
	yaml.Unmarshal([]byte(ask.Values[key]), &text)
	return text
}

// done answers the ask with the picked value for key, encoded as YAML.
func done(ask tui.Ask, key, value string) tea.Cmd {
	return ask.Done(map[string]string{key: strconv.Quote(value)})
}

// pickProgram lets the user choose an installed Chromium browser or enter a custom executable path.
func pickProgram(kit *tui.Kit, hub *cards.Hub, service browserv1connect.BrowserServiceClient, ask tui.Ask) tea.Cmd {
	key := cmp.Or(ask.Key, browserconfig.ExecutablePath)
	hub.Busy("Searching for installed browsers...")
	return tui.Call(hub, func() (*browserv1.InstalledResponse, error) {
		return service.Installed(kit.Env.Ctx, &browserv1.InstalledRequest{})
	}, func(response *browserv1.InstalledResponse) tea.Cmd {
		hub.Quiet()
		var choices []tui.Choice
		for _, program := range response.GetPrograms() {
			choices = append(choices, tui.Choice{ID: program.GetPath(), Title: program.GetTitle(), Detail: program.GetPath()})
		}
		choices = append(choices, tui.Choice{ID: typeOwn, Title: "Enter custom path", Detail: "Specify a browser executable not in the list"})
		return kit.PickAsked(hub, ask, cmp.Or(ask.Title, "Program"), ask.Intro, "choose", choices, held(ask, key), func(choice tui.Choice) tea.Cmd {
			if choice.ID != typeOwn {
				return done(ask, key, choice.ID)
			}
			field := cards.Field{Label: "Program", Value: held(ask, key), Path: cards.PathProgram,
				Help: "Full path to a Chromium-based browser executable."}
			return kit.Ask(hub, "Program", field, "Save", func(text string) tea.Cmd { return done(ask, key, text) })
		})
	})
}

// pickProfile lets the user select which browser profile to copy, defaulting to the most recently used profile when unset.
func pickProfile(kit *tui.Kit, hub *cards.Hub, service browserv1connect.BrowserServiceClient, ask tui.Ask) tea.Cmd {
	key := cmp.Or(ask.Key, browserconfig.RealProfilePin)
	hub.Busy("Reading your browser's profiles...")
	return tui.Call(hub, func() (*browserv1.InstalledResponse, error) {
		return service.Installed(kit.Env.Ctx, &browserv1.InstalledRequest{})
	}, func(response *browserv1.InstalledResponse) tea.Cmd {
		hub.Quiet()
		var choices []tui.Choice
		for _, p := range response.GetProfiles() {
			detail := p.GetFolder()
			if p.GetLast() {
				detail += " · used last"
			}
			choices = append(choices, tui.Choice{ID: p.GetFolder(), Title: p.GetName(), Detail: detail})
		}
		intro := ask.Intro
		switch browser := response.GetBrowser(); {
		case browser == "":
			intro = append(intro, "icebath cannot copy profiles from your default browser.")
		case len(response.GetProfiles()) == 0:
			intro = append(intro, browser+" has no profiles on this computer yet.")
		default:
			intro = append(intro, "Profiles in "+browser+" (default browser).")
		}
		return kit.PickAsked(hub, ask, cmp.Or(ask.Title, "Source"), intro, "choose", choices, held(ask, key), func(choice tui.Choice) tea.Cmd {
			return done(ask, key, choice.ID)
		})
	})
}
