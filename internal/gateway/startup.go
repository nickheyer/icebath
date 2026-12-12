package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Home chats hear from the chat app service twice without being asked: that icebath is back online after a planned restart, and that
// a profile's session store is broken. Both go out when a chat app connects, so a chat app that was down when the service started
// still gets them once it is back.

// backOnlineNotice is posted to home chats once icebath is back after a planned restart.
const backOnlineNotice = "♻️ icebath is back online."

// Warnings posted to home chats while a profile's session store does not work.
const (
	storeBroken = "⚠️ The session database of this profile is damaged, so messages may not be saved, and /resume and session search " +
		"may not work. Run Repair in /storage, which makes a backup first, or restore a backup of the database."
	storeIndexBroken = "⚠️ The session search index of this profile is damaged, so session search may miss messages. The messages " +
		"are intact: rebuild the index with Repair in /storage, and do not restore a backup for this."
	storeUnavailable = "⚠️ icebath cannot use the session database of this profile, so messages may not be saved, and /resume and " +
		"session search may not work. "
	storeThenRestart = " Then restart icebath's server."
)

// storeRecheck is how long a failing session store is given before it is looked at again and its home chats are warned: a lock held
// while icebath starts usually clears while the chat apps connect.
const storeRecheck = 5 * time.Second

// noticeLimit bounds one home chat notice, so a chat app that never answers cannot hold the others back.
const noticeLimit = 15 * time.Second

// startup is the state behind the notices home chats get when the chat app service comes back.
type startup struct {
	// replaying serializes replays of the back online notice, which the service start and every connecting chat app run.
	replaying sync.Mutex
	// mu guards warned.
	mu sync.Mutex
	// warned holds the home chats already told in this process that a profile's session store is broken.
	warned map[onlineTarget]bool
	// asked holds the chats (homeKey) that asked for the restart this process came up from.
	asked map[string]bool
}

// onlineTarget names one home chat a notice goes to.
type onlineTarget struct {
	Profile  string `json:"profile"`
	Platform string `json:"platform"`
	Chat     string `json:"chat"`
	Thread   string `json:"thread,omitempty"`
}

// restartPending is the per-profile record of a planned restart whose home chats are still owed the back online notice.
type restartPending struct {
	Since time.Time `json:"since"`
	// Delivered lists the home chats already told, so neither a later replay nor a process that restarts first tells one twice.
	Delivered []onlineTarget `json:"delivered"`
}

// pendingPath returns where profile's record of a planned restart is kept.
func (g *Gateway) pendingPath(profile string) string {
	return filepath.Join(g.config.ProfileDir(g.settings(profile).Profile()), "gateway", "restart_pending.json")
}

// owesOnline records that icebath is going down for a planned restart, so the home chats of profile are told once it is back. A
// record that cannot be written costs the notice, never the restart.
func (g *Gateway) owesOnline(profile string) {
	data, err := json.Marshal(restartPending{Since: time.Now(), Delivered: []onlineTarget{}})
	if err == nil {
		err = fsx.Write(g.pendingPath(profile), data, 0o600)
	}
	if err != nil {
		log.Debug().Str("profile", profile).Err(err).Msg("Could not record the planned restart, so home chats get no back online notice")
	}
}

// owesNoOnline drops profile's record of a planned restart, so its home chats are told nothing when icebath is back.
func (g *Gateway) owesNoOnline(profile string) {
	if err := os.Remove(g.pendingPath(profile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Debug().Str("profile", profile).Err(err).Msg("Could not drop the record of the planned restart")
	}
}

// restartsPlanned settles, when the process stops, what the next start owes the home chats of every profile served here. A planned
// restart owes them the back online notice, and so does any stop that told them icebath is stopping, a plain stop or a restart by a
// service manager included (homes.go). A stop whose home notice the restart loop guard quieted owes nothing, and drops a record left
// from before, so a loop stays quiet at both ends.
func (g *Gateway) restartsPlanned() {
	if g.runner == nil {
		return
	}
	muted := g.onlineMuted()
	for _, profile := range g.runner.Scheduled() {
		switch {
		case muted:
			g.owesNoOnline(profile)
		case g.runner.Restarts() || g.onlineOwed(profile):
			g.owesOnline(profile)
		}
	}
}

// askedRestart remembers the chats that asked for the restart this process came up from. Each of them is told that icebath restarted
// (restart.go), which is the more specific notice, so the back online notice counts as delivered there.
func (g *Gateway) askedRestart() {
	asked := map[string]bool{}
	for _, asker := range g.readRestarts().Askers {
		asked[homeKey(g.settings(asker.Profile).Profile(), asker.App, asker.Chat)] = true
	}
	g.startup.mu.Lock()
	g.startup.asked = asked
	g.startup.mu.Unlock()
}

// homes returns the home chats of cfg's profile that are owed a notice: one per chat app that connects here and has a home chat set,
// and, with only set, only those whose named per-app switch is on. They come from the settings and not from the live connections, so
// a home chat that was removed or switched off never keeps a debt alive.
func (g *Gateway) homes(cfg *config.Config, only func(name string) string) []onlineTarget {
	var out []onlineTarget
	for _, platform := range g.Platforms(cfg) {
		if !g.wanted(cfg, platform) || only != nil && !cfg.GetBool(only(platform.Name)) {
			continue
		}
		chat, err := g.address(cfg, platform, "")
		if err != nil || chat.ID == "" {
			continue
		}
		out = append(out, onlineTarget{Profile: cfg.Profile(), Platform: platform.Name, Chat: chat.ID, Thread: chat.Thread})
	}
	return out
}

// noticed posts text to one home chat through its profile's connected chat app, and reports whether it arrived.
func (g *Gateway) noticed(ctx context.Context, target onlineTarget, text string) bool {
	link, ok := g.linked(target.Profile, target.Platform)
	if !ok {
		return false
	}
	if _, err := link.connection(); err != nil {
		return false
	}
	chat := Chat{ID: target.Chat, Thread: target.Thread}
	if !g.borrows(link, chat) {
		return false
	}
	bounded, cancel := context.WithTimeout(ctx, noticeLimit)
	defer cancel()
	if _, _, err := g.posts(bounded, link, chat, text, sending{}); err != nil {
		link.Log().Warn().Str("chat", link.Hashed(chat.ID)).Err(err).Msg("Could not post a notice to the home chat")
		return false
	}
	return true
}

// backOnline tells every home chat still owed it that icebath is back after a planned restart, and clears a profile's record once all
// of its home chats were reached. It runs when the service starts and again whenever a chat app connects, so a home chat whose app was
// down gets the notice when the app is back. A chat several profiles served here share is told once: reaching it for one profile
// counts for the others.
func (g *Gateway) backOnline(ctx context.Context) {
	if g.runner == nil {
		return
	}
	g.startup.replaying.Lock()
	defer g.startup.replaying.Unlock()
	type owing struct {
		profile string
		pending restartPending
		owed    []onlineTarget
	}
	var debts []owing
	// A chat counts as told whichever profile it was reached for.
	told := map[onlineTarget]bool{}
	for _, profile := range g.runner.Scheduled() {
		data, err := os.ReadFile(g.pendingPath(profile))
		if err != nil {
			continue
		}
		var pending restartPending
		if json.Unmarshal(data, &pending) != nil {
			// A record nobody can read owes nothing anyone could settle.
			g.owesNoOnline(profile)
			continue
		}
		for _, target := range pending.Delivered {
			told[onlineTarget{Platform: target.Platform, Chat: target.Chat, Thread: target.Thread}] = true
		}
		debts = append(debts, owing{profile: profile, pending: pending, owed: g.homes(g.settings(profile), gatewayconfig.RestartNotice)})
	}
	for _, debt := range debts {
		if ctx.Err() != nil {
			return
		}
		changed := false
		for _, target := range debt.owed {
			if slices.Contains(debt.pending.Delivered, target) {
				continue
			}
			shared := onlineTarget{Platform: target.Platform, Chat: target.Chat, Thread: target.Thread}
			g.startup.mu.Lock()
			asked := g.startup.asked[homeKey(target.Profile, target.Platform, Chat{ID: target.Chat, Thread: target.Thread})]
			g.startup.mu.Unlock()
			// A chat that asked for the restart hears that icebath restarted, and is not told a second thing.
			if !told[shared] && !asked {
				if !g.noticed(ctx, target, backOnlineNotice) {
					continue
				}
				told[shared] = true
				log.Info().Str("profile", target.Profile).Str("app", target.Platform).Msg("Told the home chat that icebath is back online")
			}
			debt.pending.Delivered, changed = append(debt.pending.Delivered, target), true
		}
		settled := !slices.ContainsFunc(debt.owed, func(target onlineTarget) bool { return !slices.Contains(debt.pending.Delivered, target) })
		switch {
		case settled:
			g.owesNoOnline(debt.profile)
		case changed:
			data, err := json.Marshal(debt.pending)
			if err == nil {
				err = fsx.Write(g.pendingPath(debt.profile), data, 0o600)
			}
			if err != nil {
				log.Warn().Str("profile", debt.profile).Err(err).Msg("Could not save which home chats were told that icebath is back online")
			}
		}
	}
}

// storeFailure returns what is wrong with the session store of cfg's profile, or nil while it works: the open failed, the store
// refuses uses after a failed open, or it holds damage it found.
func (g *Gateway) storeFailure(ctx context.Context, cfg *config.Config) error {
	store, err := g.store(cfg)
	if err != nil {
		return err
	}
	probe := store.Health().Probe(ctx)
	// The store's own classification of a failure tells damage confined to the search index from damage to the messages, and a lock
	// another writer holds, which clears alone, from a failure that does not.
	if opener, ok := store.(sessions.Opener); ok {
		if opening := opener.Opening(); opening.Status != sessions.OpenOK {
			if errors.Is(opening.Err, fault.ErrPersistence) {
				return opening.Err
			}
			return fault.ErrUnavailable.With(strs.Full(strs.Filled(opening.Reason, fault.ErrUnavailable.Error())))
		}
	}
	if probe.Status == sessions.ProbeDegraded && errors.Is(probe.Err, fault.ErrPersistence) {
		return probe.Err
	}
	if store.Health().State() == sessions.StateCorrupt || probe.Status == sessions.ProbeDegraded && probe.Detail == sessions.DetailCorrupt {
		return fault.ErrCorrupt
	}
	if probe.Status == sessions.ProbeDegraded {
		return fault.ErrUnavailable.With("The session database could not be read (" + strs.Line(probe.Detail) + "). Check it with Repair in /storage.")
	}
	return nil
}

// storeWarning words the warning for a session store failure: what is wrong, what still works, and the remedy.
func storeWarning(failure error) string {
	switch {
	case errors.Is(failure, fault.ErrIndexCorrupt):
		return storeIndexBroken
	case errors.Is(failure, fault.ErrCorrupt):
		return storeBroken
	}
	said := storeUnavailable + strs.Full(strings.TrimSpace(failure.Error()))
	// A lock another writer holds and a full disk clear without a restart; a store that failed to open stays closed to this server.
	if !errors.Is(failure, fault.ErrContention) && !errors.Is(failure, fault.ErrDiskFull) {
		said += storeThenRestart
	}
	return said
}

// storeWarned warns the home chat of link's chat app, once per process, when the session store of its profile does not work: nothing
// is saved then and /resume and session search break without a sign. The store is looked at twice a few seconds apart, so a failure
// that clears while the chat apps connect is not reported. Chat apps that hide warnings stay quiet.
func (g *Gateway) storeWarned(link *Link) {
	ctx, cfg := link.ctx, link.Config
	if g.storeFailure(ctx, cfg) == nil {
		return
	}
	timer := time.NewTimer(storeRecheck)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
	}
	failure := g.storeFailure(ctx, cfg)
	if failure == nil {
		link.Log().Info().Msg("The session database recovered before its home chat was warned")
		return
	}
	if link.shows(gatewayconfig.LeafQuietWarnings, false) {
		return
	}
	for _, target := range g.homes(cfg, nil) {
		if target.Platform != link.Platform.Name {
			continue
		}
		g.startup.mu.Lock()
		if g.startup.warned == nil {
			g.startup.warned = map[onlineTarget]bool{}
		}
		done := g.startup.warned[target]
		g.startup.warned[target] = true
		g.startup.mu.Unlock()
		if done {
			continue
		}
		link.Log().Warn().Err(failure).Msg("Warning the home chat that the session database does not work")
		if !g.noticed(ctx, target, storeWarning(failure)) {
			g.startup.mu.Lock()
			delete(g.startup.warned, target)
			g.startup.mu.Unlock()
		}
	}
}

// WarnHomes posts text to every connected home chat for cfg when warning notices are enabled on that chat app (LeafQuietWarnings),
// using the same send path as session database warnings. It returns true when at least one connected home chat received text or hid
// warnings, and false when no configured home chat could be reached yet.
func (g *Gateway) WarnHomes(ctx context.Context, cfg *config.Config, text string) bool {
	if cfg == nil {
		cfg = g.config
	} else {
		cfg = g.settings(cfg.Profile())
	}
	handled := false
	for _, platform := range g.Platforms(cfg) {
		link, ok := g.linked(cfg.Profile(), platform.Name)
		if !ok || link.parent == nil && !g.wanted(cfg, platform) {
			continue
		}
		if _, err := link.connection(); err != nil {
			continue
		}
		chat, err := g.address(cfg, platform, "")
		if err != nil || chat.ID == "" || !g.borrows(link, chat) {
			continue
		}
		if gatewayconfig.ShownOn(cfg, platform.Name, gatewayconfig.LeafQuietWarnings, false) {
			handled = true
			continue
		}
		if g.noticed(ctx, onlineTarget{Profile: cfg.Profile(), Platform: platform.Name, Chat: chat.ID, Thread: chat.Thread}, text) {
			handled = true
		}
	}
	return handled
}
