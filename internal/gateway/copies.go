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

// Profiles implements profile copy and deletion hooks for gateway-managed chat apps.
type Profiles struct {
	Gateway *Gateway
}

// Delete is a no-op because chat app state is stored with the profile settings and folder.
func (Profiles) Delete(string) error {
	return nil
}

// Refuses returns an error if the source profile has connected chat apps, preventing duplicate bots.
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
	return fmt.Sprintf("Chat apps %s in profile %s are currently connected; copying them would create duplicate bots that steal "+
		"messages. Disable them in %s first, or copy without chat apps.", strs.And(connected), making.Source, making.Source)
}

// Leaves lists each profile chat app's settings and environment variables omitted when creating a non-channel copy.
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
		app := profile.Left{Title: "chat app " + cmp.Or(platform.Title, platform.Name), Keys: []string{key}}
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
