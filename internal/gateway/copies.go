package gateway

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Profiles implements profile copy and deletion hooks for gateway-managed chat apps.
type Profiles struct {
	Gateway *Gateway
}

// Holds returns why profile cannot be moved, deleted or have its process ended right now: a chat app still holds inbound messages
// that have not reached their sessions. It is empty once that input is taken.
func (p Profiles) Holds(profile string) string {
	return p.Gateway.holding(profile)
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

// Shares lists, by title, the chat apps whose connecting credential in profile is identical to the one other holds: two profiles holding
// one bot fight over it, and a server serving both parks one of them. It compares the secret settings of each chat app, read from both
// profiles' settings and environment files without connecting anything, whether or not either profile turns the chat app on, and skips
// chat apps whose credential several profiles may hold at once. Secret managers are never asked (Plain), so listing profiles neither
// waits on one nor asks to unlock it.
func (p Profiles) Shares(profile, other string) []string {
	cfg := p.Gateway.config
	mine, theirs := cfg.In(profile).Plain(), cfg.In(other).Plain()
	sections := cfg.Sections()
	var shared []string
	for _, platform := range p.Gateway.Platforms(mine) {
		if platform.Shareable {
			continue
		}
		key := strings.ToLower(gatewayconfig.Platform(platform.Name))
		same := false
		for _, section := range sections {
			for _, setting := range section.Settings {
				lower := strings.ToLower(setting.Key)
				if !setting.Secret || lower != key && !strings.HasPrefix(lower, key+".") {
					continue
				}
				// Only digests of the two credentials are compared, and only the chat app's title leaves this function.
				held, other := strings.TrimSpace(mine.GetString(setting.Key)), strings.TrimSpace(theirs.GetString(setting.Key))
				if held != "" && sha256.Sum256([]byte(held)) == sha256.Sum256([]byte(other)) {
					same = true
				}
			}
		}
		if same {
			shared = append(shared, cmp.Or(platform.Title, platform.Name))
		}
	}
	slices.Sort(shared)
	return shared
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
