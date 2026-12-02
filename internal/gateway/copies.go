package gateway

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The chat apps as a profile is made from another: the bot of an app answers one profile at a time, so a new profile takes the chat apps of
// the one it is made from only as a copy made to take them, and such a copy is refused while those apps are connected
type Profiles struct {
	Gateway *Gateway
}

// The chat apps keep what they have of a profile in its settings and its folder, which go with it
func (Profiles) Delete(string) error {
	return nil
}

// A copy made to take the chat apps of a profile whose apps are connected now would hold the same bots, and both would take the messages
// of each: why it is refused, empty when it is not
func (p Profiles) Refuses(making profile.Making) string {
	if making.Source == "" || !making.Channels {
		return ""
	}
	g := p.Gateway
	var connected []string
	g.mu.Lock()
	for key, link := range g.links {
		if key.profile == making.Source && link.parent == nil {
			connected = append(connected, cmp.Or(link.Platform.Title, link.Platform.Name))
		}
	}
	g.mu.Unlock()
	if len(connected) == 0 {
		return ""
	}
	slices.Sort(connected)
	return fmt.Sprintf("The chat apps %s of the profile %s are connected now, and a copy that holds the same bots would take their "+
		"messages. Turn them off in %s first, or make the copy without its chat apps.", strs.And(connected), making.Source, making.Source)
}

// What a new profile leaves behind of the chat apps of the profile it takes settings or keys from: every app's settings and the variables
// of the .env that set them, unless it is a copy made to take them
func (p Profiles) Leaves(making profile.Making) []profile.Left {
	from := cmp.Or(making.Source, making.Launch)
	if making.Channels || from == "" {
		return nil
	}
	cfg := p.Gateway.config
	sections := cfg.Sections()
	var left []profile.Left
	for _, platform := range p.Gateway.Platforms(cfg.In(from)) {
		key := gatewayconfig.Platform(platform.Name)
		app := profile.Left{Title: "the chat app " + cmp.Or(platform.Title, platform.Name), Keys: []string{key}}
		for _, section := range sections {
			for _, setting := range section.Settings {
				if strings.EqualFold(setting.Key, key) || strings.HasPrefix(strings.ToLower(setting.Key), strings.ToLower(key)+".") {
					app.Variables = append(app.Variables, setting.Env...)
				}
			}
		}
		left = append(left, app)
	}
	return left
}
