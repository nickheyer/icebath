package setup

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	packagesconfig "github.com/lotekrelay/icebath/v2/internal/packages/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Setup statuses of a chat app.
const (
	Configured = "configured"
	Incomplete = "incomplete"
	Off        = "off"
)

// shelf is the catalog category of chat app extensions.
const shelf = "platform"

// offeredTiers are the catalog tiers setup offers. Community extensions stay in the extension catalog, where their status is shown
// first, so chat app setup never installs one in passing.
var offeredTiers = []string{"official", "verified"}

// lazyOff is why setup does not install catalog chat apps when on-demand installs are turned off.
const lazyOff = "Download when needed (" + packagesconfig.LazyInstalls + ") is off, so icebath does not install extensions from setup."

// App is a chat app this profile can connect, with its setup status.
type App struct {
	Name, Title, About string
	Status             string
	Enabled, Ready     bool
	// Home is the default destination chat, or empty when none is set.
	Home string
	// Settings is the settings section that configures the app.
	Settings string
	// Connection and Problem are the connection state in this process and its most recent failure.
	Connection, Problem string
}

// Offer is a catalog chat app that nothing turned on in the profile provides yet: not installed, or installed and turned off.
type Offer struct {
	Name, Title, Badge  string
	Summary, Disclosure string
	// Blocked says why setup cannot install it here, empty when it can.
	Blocked string
	// Install is the slash command that installs it either way, or turns it on when it is installed.
	Install string
	// Installed is true when its extension is installed but turned off, so installing it only turns it on.
	Installed bool
	Needs     []string
	Docs      string
}

// Installed is the result of installing a catalog chat app.
type Installed struct {
	Extension string
	// Apps are the chat apps the extension added.
	Apps     []string
	Warnings []string
	Already  bool
}

// Apps serves chat app setup: each app's status, the catalog chat apps an install would add, installing one, and notices about setup
// that needs attention.
type Apps struct {
	gateway    *gateway.Gateway
	access     *access.Access
	extensions *extensions.Extensions
	packages   *packages.Packages
	// mu guards noticed, the settings fingerprint each profile's startup notices were last logged for.
	mu      sync.Mutex
	noticed map[string]string
}

// NewApps returns chat app setup over the gateway, its access engine, the extension host, and the package host.
func NewApps(gw *gateway.Gateway, engine *access.Access, ex *extensions.Extensions, pk *packages.Packages) *Apps {
	return &Apps{gateway: gw, access: engine, extensions: ex, packages: pk, noticed: map[string]string{}}
}

// List returns every chat app registered for cfg with its setup status and connection state.
func (a *Apps) List(cfg *config.Config) []App {
	connections := map[string]gateway.Status{}
	for _, status := range a.gateway.Statuses(cfg.Profile()) {
		connections[status.Platform.Name] = status
	}
	var out []App
	for _, platform := range a.gateway.Platforms(cfg) {
		app := App{Name: platform.Name, Title: platform.Title, About: platform.About, Enabled: cfg.GetBool(gatewayconfig.Enabled(platform.Name)),
			Ready: platform.Ready == nil || platform.Ready(cfg), Home: cfg.GetString(gatewayconfig.Home(platform.Name)),
			Settings: gatewayconfig.Platform(platform.Name), Status: Off}
		switch {
		case gateway.Wanted(cfg, platform):
			app.Status = Configured
		case gateway.Chosen(cfg, platform):
			app.Status = Incomplete
		}
		if status, ok := connections[platform.Name]; ok && status.Here {
			app.Connection, app.Problem = status.State, status.Problem
		}
		out = append(out, app)
	}
	return out
}

// Offered returns the catalog chat apps nothing installed in cfg's profile provides, sorted by title. Entries for another system or a
// newer icebath, removed entries, and entries outside the offered tiers are left out, since an install of them would be refused. An
// unreadable catalog offers nothing.
func (a *Apps) Offered(ctx context.Context, cfg *config.Config) []Offer {
	if extensions.Safe(cfg) {
		return nil
	}
	entries, removed, err := a.extensions.Offered(ctx, cfg, false)
	if err != nil && len(entries) == 0 {
		log.Debug().Err(err).Msg("Chat app catalog is unreadable")
		return nil
	}
	have, off := a.provided(cfg)
	blocked := ""
	if !a.packages.LazyAllowed(cfg) {
		blocked = lazyOff
	}
	var out []Offer
	for _, entry := range entries {
		if entry.Category != shelf || !slices.Contains(offeredTiers, entry.Tier) || have[entry.Name] || !entry.Runs() ||
			gone(removed, entry) {
			continue
		}
		summary, disclosure := split(entry.Description)
		offer := Offer{Name: entry.Name, Title: cmp.Or(entry.Title, entry.Name), Badge: entry.Tier, Summary: summary,
			Disclosure: disclosure, Blocked: blocked, Install: "/extensions install " + entry.Name, Needs: entry.Needs, Docs: entry.Docs}
		// Turning on an installed extension downloads nothing, so on-demand installs being off does not block it.
		if off[entry.Name] {
			offer.Blocked, offer.Install, offer.Installed = "", "/extensions on "+entry.Name, true
		}
		out = append(out, offer)
	}
	slices.SortFunc(out, func(x, y Offer) int { return strings.Compare(strings.ToLower(x.Title), strings.ToLower(y.Title)) })
	return out
}

// provided names the chat apps registered for cfg and the extensions installed and turned on in it, and apart from them the installed
// extensions that are turned off: those stay offered, so picking one turns it on again.
func (a *Apps) provided(cfg *config.Config) (have, off map[string]bool) {
	have, off = map[string]bool{}, map[string]bool{}
	for _, platform := range a.gateway.Platforms(cfg) {
		have[platform.Name] = true
	}
	for _, e := range a.extensions.Installed(cfg) {
		if e.On {
			have[e.Name] = true
		} else {
			off[e.Name] = true
		}
	}
	return have, off
}

// gone reports whether entry was removed from the catalog, by name or repository.
func gone(removed []extensions.Removed, entry extensions.Entry) bool {
	repo := strings.TrimSuffix(strings.ToLower(entry.Repo), ".git")
	return slices.ContainsFunc(removed, func(r extensions.Removed) bool {
		return r.Name == entry.Name || r.Repo != "" && strings.TrimSuffix(strings.ToLower(r.Repo), ".git") == repo
	})
}

// split separates a description's first sentence from the rest.
func split(description string) (string, string) {
	description = strings.TrimSpace(description)
	for i := 0; i < len(description); i++ {
		if strings.ContainsRune(".!?", rune(description[i])) && (i+1 == len(description) || description[i+1] == ' ') {
			return description[:i+1], strings.TrimSpace(description[i+1:])
		}
	}
	return description, ""
}

// Install installs and turns on the catalog chat app name in cfg's profile and starts it, then names the chat apps it added. Only an
// app Offered lists installs, so a community or unknown name is refused here, and an app already installed is turned on and reported.
func (a *Apps) Install(ctx context.Context, cfg *config.Config, name string) (Installed, error) {
	name = strings.TrimSpace(name)
	before := a.names(cfg)
	if e, ok := a.extensions.Extension(cfg, name); ok {
		if !e.On {
			if err := a.extensions.Turn(cfg, name, true); err != nil {
				return Installed{}, fmt.Errorf("%s is installed but could not be turned on: %w", name, err)
			}
		}
		return a.started(cfg, name, before, true), nil
	}
	offers := a.Offered(ctx, cfg)
	at := slices.IndexFunc(offers, func(o Offer) bool { return o.Name == name })
	if at < 0 {
		return Installed{}, fmt.Errorf("%s is not a catalog chat app this profile can add. /chatapps lists the ones it can.", strs.Typed(name))
	}
	offer := offers[at]
	if offer.Blocked != "" {
		return Installed{}, fmt.Errorf("%s is not installed. %s Install it with %s.", offer.Title, offer.Blocked, offer.Install)
	}
	review, err := a.extensions.Inspect(ctx, cfg, name, "")
	if err != nil {
		return Installed{}, fmt.Errorf("Could not install %s: %w Install it with %s to see the details.", offer.Title, err, offer.Install)
	}
	if review.Dangerous || review.Builds {
		a.extensions.Cancel(cfg, review.Token)
		why := "Its security scan flagged content to review"
		if !review.Dangerous {
			why = "It has to be built from source first"
		}
		return Installed{}, fmt.Errorf("%s was not installed. %s, so install it with %s, where you can review it.", offer.Title, why,
			offer.Install)
	}
	installed, err := a.extensions.Install(ctx, cfg, review.Token, nil, false)
	if err != nil {
		// Another installer, such as the background default install, may have placed it meanwhile.
		if e, ok := a.extensions.Extension(cfg, name); ok && e.On {
			return a.started(cfg, name, before, true), nil
		}
		return Installed{}, fmt.Errorf("Could not install %s: %w Install it with %s instead.", offer.Title, err, offer.Install)
	}
	if !installed.On {
		if err := a.extensions.Turn(cfg, installed.Name, true); err != nil {
			return Installed{}, fmt.Errorf("%s is installed but could not be turned on: %w", installed.Name, err)
		}
	}
	result := a.started(cfg, installed.Name, before, false)
	for _, spec := range review.Missing {
		result.Warnings = append(result.Warnings, fmt.Sprintf("%s needs %s before it can connect. %s", offer.Title, spec.Name,
			strs.Sentence(spec.About)))
	}
	return result, nil
}

// started brings the extension up and reports the chat apps that appeared since before.
func (a *Apps) started(cfg *config.Config, name string, before map[string]bool, already bool) Installed {
	result := Installed{Extension: name, Already: already}
	if _, err := a.extensions.Up(cfg, name); err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("%s is installed, but it did not start: %s", name, strs.Sentence(err.Error())))
	}
	for app := range a.names(cfg) {
		if !before[app] {
			result.Apps = append(result.Apps, app)
		}
	}
	slices.Sort(result.Apps)
	if len(result.Apps) == 0 && !already {
		result.Warnings = append(result.Warnings, name+" added no chat app yet. Its chat apps appear once the extension starts.")
	}
	return result
}

// names returns the names of the chat apps registered for cfg.
func (a *Apps) names(cfg *config.Config) map[string]bool {
	out := map[string]bool{}
	for _, platform := range a.gateway.Platforms(cfg) {
		out[platform.Name] = true
	}
	return out
}

// Notices returns plain sentences about chat app setup that needs attention: instructions a connecting app is waiting on (such as a
// linking code to enter on a phone), configured apps without a home chat with who can message them, places where anyone can message
// the agent without an allowlist, approval, or pairing code, and catalog chat apps whose credentials the profile sets but which are not
// installed.
func (a *Apps) Notices(ctx context.Context, cfg *config.Config) []string {
	var out []string
	for _, status := range a.gateway.Statuses(cfg.Profile()) {
		if status.Here && status.Note != "" {
			out = append(out, status.Platform.Title+": "+strs.Sentence(status.Note))
		}
	}
	for _, platform := range a.gateway.Platforms(cfg) {
		home := gatewayconfig.Home(platform.Name)
		if _, _, known := cfg.Setting(home); !known || !gateway.Wanted(cfg, platform) || strings.TrimSpace(cfg.GetString(home)) != "" {
			continue
		}
		out = append(out, fmt.Sprintf("%s has no home chat, so scheduled results and messages from other apps cannot be delivered "+
			"there. %s Send /sethome in a %s chat, or set it with /settings %s.", platform.Title, a.access.Summary(cfg, platform.Name),
			platform.Title, home))
	}
	for _, opening := range a.access.Open(cfg) {
		if opening.Unconfirmed {
			allow := accessconfig.AllowAll
			if opening.App != "" {
				allow = accessconfig.Of(gatewayconfig.Platform(opening.App), accessconfig.AllowEveryone)
			}
			out = append(out, strs.Capital(opening.Where)+", access is set to Anyone without Allow everyone turned on, so "+
				opening.Title+" will not connect. Turn on /settings "+allow+" to confirm open access, or restrict access to allowed "+
				"users with /settings "+opening.Key+".")
			continue
		}
		who := "anyone"
		if opening.Bots {
			who = "any bot"
		}
		said := strs.Capital(opening.Where) + ", " + who + " can message the agent without an allowlist, approval, or pairing code"
		if opening.Commands && !opening.Bots {
			said += " and run every command"
		}
		out = append(out, said+". Limit who can message it with /settings "+opening.Key+", and let people in one by one with /pairing.")
	}
	return append(out, a.pending(ctx, cfg)...)
}

// pending names the catalog chat apps the profile has every credential for but has not installed, and why each was not installed.
// Credentials an installed extension already reads are served, so they never point at a second extension. A default entry is left
// out while on-demand installs are on, since the extension host installs it by itself.
func (a *Apps) pending(ctx context.Context, cfg *config.Config) []string {
	if extensions.Safe(cfg) {
		return nil
	}
	entries, removed, _ := a.extensions.Offered(ctx, cfg, false)
	lazy := a.packages.LazyAllowed(cfg)
	var served map[string]bool
	var out []string
	for _, entry := range entries {
		if entry.Category != shelf || len(entry.Needs) == 0 || a.extensions.Has(cfg, entry.Name) || !entry.Runs() || gone(removed, entry) ||
			extensions.Unset(cfg, entry.Needs) != "" {
			continue
		}
		defaulted := entry.Default && slices.Contains(offeredTiers, entry.Tier)
		if defaulted && lazy {
			continue
		}
		if served == nil {
			served = a.served(cfg)
		}
		if !slices.ContainsFunc(entry.Needs, func(need string) bool { return !served[need] }) {
			continue
		}
		why := "icebath installs " + entry.Tier + " extensions only when you ask"
		if defaulted {
			why = "Download when needed (" + packagesconfig.LazyInstalls + ") is off, so icebath did not fetch it"
		}
		out = append(out, fmt.Sprintf("This profile sets %s, but the %s chat app extension is not installed, so no chat app uses "+
			"them (%s). Install it with /extensions install %s.", strs.And(entry.Needs), cmp.Or(entry.Title, entry.Name), why, entry.Name))
	}
	return out
}

// served names the environment variables the installed extensions read.
func (a *Apps) served(cfg *config.Config) map[string]bool {
	out := map[string]bool{}
	for _, e := range a.extensions.Installed(cfg) {
		if e.Manifest == nil {
			continue
		}
		for _, spec := range slices.Concat(e.Manifest.Needs, e.Manifest.Optional) {
			out[spec.Name] = true
		}
	}
	return out
}

// Signature digests what the chat apps listing of ChatAppsService says for cfg: each app's status, home chat and connection, the
// installed extensions, and the catalog apps offered. It changes whenever any of them moves.
func (a *Apps) Signature(cfg *config.Config, apps []App, offers []Offer, notices []string) string {
	sum := sha256.New()
	for _, app := range apps {
		fmt.Fprintf(sum, "app\x00%s\x00%s\x00%t\x00%t\x00%s\x00%s\x00%s\n", app.Name, app.Status, app.Enabled, app.Ready, app.Home,
			app.Connection, app.Problem)
	}
	for _, e := range a.extensions.Installed(cfg) {
		fmt.Fprintf(sum, "extension\x00%s\x00%t\x00%s\n", e.Name, e.On, e.Problem)
	}
	for _, offer := range offers {
		fmt.Fprintf(sum, "offer\x00%s\x00%s\n", offer.Name, offer.Blocked)
	}
	for _, notice := range notices {
		fmt.Fprintf(sum, "notice\x00%s\n", notice)
	}
	return hex.EncodeToString(sum.Sum(nil))[:16]
}

// Attend logs each unconfirmed open-access startup refusal and pending catalog chat app notice for cfg's profile at startup, once per
// settings fingerprint, so changes are noticed by the next pass without repeating the same lines.
func (a *Apps) Attend(ctx context.Context, cfg *config.Config) {
	var notices []string
	for _, platform := range a.gateway.Platforms(cfg) {
		if gateway.Wanted(cfg, platform) {
			if refusal := a.access.RefusesStart(cfg, platform.Name, platform.Title, platform.Access); refusal != nil {
				notices = append(notices, refusal.Error())
			}
		}
	}
	notices = append(notices, a.pending(ctx, cfg)...)
	text := strings.Join(notices, "\n")
	a.mu.Lock()
	seen := a.noticed[cfg.Profile()] == text
	a.noticed[cfg.Profile()] = text
	a.mu.Unlock()
	if seen {
		return
	}
	for _, notice := range notices {
		log.Warn().Str("profile", cfg.Profile()).Msg(notice)
	}
}
