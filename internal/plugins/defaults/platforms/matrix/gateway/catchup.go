package gateway

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	matrixconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
)

// Catch-up timing: clock skew allowed around the saved checkpoint, and how many times a failing catch-up sync is retried on its cursor
// before falling back to a fresh sync (a rate limit always keeps the cursor).
const (
	skew       = 5 * time.Second
	catchTries = 3
)

// stamped persists the time each new sync token is saved next to the token itself, so a restart knows how old its checkpoint is.
type stamped struct {
	mautrix.SyncStore
	db *sql.DB
}

// stampSchema creates the checkpoint time table.
const stampSchema = `CREATE TABLE IF NOT EXISTS icebath_sync_saved (user_id TEXT PRIMARY KEY, token TEXT NOT NULL, saved_at INTEGER NOT NULL)`

// newStamped wraps store, creating the checkpoint time table.
func newStamped(ctx context.Context, store mautrix.SyncStore, db *sql.DB) (*stamped, error) {
	if _, err := db.ExecContext(ctx, stampSchema); err != nil {
		return nil, err
	}
	return &stamped{SyncStore: store, db: db}, nil
}

// SaveNextBatch saves the token and, when it changed, the time it was saved.
func (s *stamped) SaveNextBatch(ctx context.Context, user id.UserID, token string) error {
	if err := s.SyncStore.SaveNextBatch(ctx, user, token); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO icebath_sync_saved (user_id, token, saved_at) VALUES (?, ?, ?)
		ON CONFLICT (user_id) DO UPDATE SET token = excluded.token, saved_at = excluded.saved_at WHERE token <> excluded.token`,
		string(user), token, time.Now().UnixMilli())
	return err
}

// savedAt returns when token was saved for user, or false when no time is recorded for that token.
func (s *stamped) savedAt(ctx context.Context, user id.UserID, token string) (time.Time, bool) {
	var kept string
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT token, saved_at FROM icebath_sync_saved WHERE user_id = ?`, string(user)).Scan(&kept, &at)
	if err != nil || kept != token || at <= 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(at), true
}

// catchUp holds the startup replay state of one connection: the events selected for replay from the first sync after a restart, and
// the startup drops not yet reported.
type catchUp struct {
	mu sync.Mutex
	// Events of the first sync batch answered despite predating startup.
	exempt map[id.EventID]bool
	// Startup drops since the last report: count and the oldest and newest age.
	skipped        int
	oldest, newest time.Duration
	// Reports made so far: the first covers the initial sync, later ones the decrypted backlog.
	reports int
	// Failed catch-up syncs on the saved cursor, and whether the first batch has been processed.
	failed int
	caught bool
}

// take reports once whether the event was selected for replay.
func (c *catchUp) take(event id.EventID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.exempt[event] {
		return false
	}
	delete(c.exempt, event)
	return true
}

// skip counts a startup drop of an event age old.
func (c *catchUp) skip(age time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.skipped == 0 {
		c.oldest, c.newest = age, age
	}
	c.skipped++
	c.oldest, c.newest = max(c.oldest, age), min(c.newest, age)
}

// window returns the configured catch-up window, clamped to the supported range, or 0 when replay is off.
func (a *account) window() time.Duration {
	cfg := a.link.Config
	if cfg.GetBool(matrixconfig.SkipMissed) {
		return 0
	}
	return min(max(cfg.GetDuration(matrixconfig.CatchUpWindow), 0), matrixconfig.MostCatchUp)
}

// report logs one warning for the startup drops counted since the last report, naming the setting that recovers them.
func (a *account) report() {
	c := &a.catch
	c.mu.Lock()
	skipped, oldest, newest := c.skipped, c.oldest, c.newest
	phase := "initial sync"
	if c.reports > 0 {
		phase = "decrypted backlog"
	}
	if skipped > 0 {
		c.reports++
	}
	c.skipped = 0
	c.mu.Unlock()
	if skipped == 0 {
		return
	}
	remedy := "Messages sent while offline were not answered. Set Catch-up window in /settings matrix to answer them after a restart."
	if a.link.Config.GetBool(matrixconfig.SkipMissed) {
		remedy = "Discard backlog is on in /settings matrix, so messages sent while offline were not answered."
	} else if window := a.window(); window > 0 {
		remedy = "Messages outside the catch-up window of " + window.String() + ", before the saved sync checkpoint, or over the replay " +
			"limit were not answered."
	}
	a.link.Log().Warn().Str("phase", phase).Int("skipped", skipped).Str("oldest", oldest.Round(time.Second).String()).
		Str("newest", newest.Round(time.Second).String()).Msg("Matrix skipped messages older than startup. " + remedy)
}

// ownJoin reports whether evt is this account joining after the checkpoint was saved, whose room history must not be replayed.
func (a *account) ownJoin(evt *event.Event, saved time.Time) bool {
	if evt == nil || evt.Type.Type != event.StateMember.Type || !strings.EqualFold(strings.TrimSpace(evt.GetStateKey()), string(a.client.UserID)) {
		return false
	}
	if now, _ := evt.Content.Raw["membership"].(string); now != string(event.MembershipJoin) {
		return false
	}
	if before := evt.Unsigned.PrevContent; before != nil {
		if was, _ := before.Raw["membership"].(string); was == string(event.MembershipJoin) {
			return false
		}
	}
	return !time.UnixMilli(evt.Timestamp).Before(saved.Add(-skew))
}

// replayable selects the events of the first sync after a restart that are answered: messages from others sent inside the catch-up
// window, after the saved checkpoint and before startup, in rooms not joined since the checkpoint, keeping the newest CatchUpRoom per
// room and CatchUpTotal overall.
func (a *account) replayable(told *mautrix.RespSync, window time.Duration, saved time.Time) map[id.EventID]bool {
	type candidate struct {
		at    int64
		event id.EventID
	}
	oldest := a.since.Add(-window)
	if floor := saved.Add(-skew); floor.After(oldest) {
		oldest = floor
	}
	var all []candidate
	var limited []string
	overflow := false
	self := strings.ToLower(strings.TrimSpace(string(a.client.UserID)))
	for room, data := range told.Rooms.Join {
		if data == nil {
			continue
		}
		if data.Timeline.Limited {
			limited = append(limited, string(room))
		}
		if slices.ContainsFunc(data.Timeline.Events, func(evt *event.Event) bool { return a.ownJoin(evt, saved) }) ||
			slices.ContainsFunc(data.State.Events, func(evt *event.Event) bool { return a.ownJoin(evt, saved) }) {
			continue
		}
		var own []candidate
		for _, evt := range data.Timeline.Events {
			if evt == nil || evt.ID == "" || strings.ToLower(strings.TrimSpace(string(evt.Sender))) == self {
				continue
			}
			switch evt.Type.Type {
			case event.EventMessage.Type, event.EventEncrypted.Type, event.EventSticker.Type:
			default:
				continue
			}
			at := time.UnixMilli(evt.Timestamp)
			if !at.Before(oldest) && at.Before(a.since) {
				own = append(own, candidate{at: evt.Timestamp, event: evt.ID})
			}
		}
		slices.SortFunc(own, func(x, y candidate) int { return cmp.Compare(y.at, x.at) })
		overflow = overflow || len(own) > matrixconfig.CatchUpRoom
		all = append(all, own[:min(len(own), matrixconfig.CatchUpRoom)]...)
	}
	if len(limited) > 0 {
		slices.Sort(limited)
		a.link.Log().Info().Strs("rooms", limited).Msg("Matrix catch-up timelines were cut short by the homeserver; older gaps are not recovered")
	}
	if overflow || len(all) > matrixconfig.CatchUpTotal {
		a.link.Log().Info().Int("per_room", matrixconfig.CatchUpRoom).Int("total", matrixconfig.CatchUpTotal).
			Msg("Matrix catch-up found more offline messages than it answers; keeping the newest")
	}
	slices.SortFunc(all, func(x, y candidate) int { return cmp.Compare(y.at, x.at) })
	out := make(map[id.EventID]bool, min(len(all), matrixconfig.CatchUpTotal))
	for _, each := range all[:min(len(all), matrixconfig.CatchUpTotal)] {
		out[each.event] = true
	}
	return out
}

// caughtUp selects the replay of the first sync batch after a restart from a saved cursor. It runs before the batch's events are
// dispatched.
func (a *account) caughtUp(ctx context.Context, told *mautrix.RespSync, since string) {
	c := &a.catch
	c.mu.Lock()
	first := !c.caught && since == a.first
	if first {
		c.caught = true
	}
	c.mu.Unlock()
	if !first || since == "" {
		return
	}
	window := a.window()
	if window <= 0 {
		return
	}
	saved, known := time.Time{}, false
	if a.stamps != nil {
		saved, known = a.stamps.savedAt(ctx, a.client.UserID, since)
	}
	if !known {
		// Without a recorded checkpoint time the window alone bounds the replay.
		saved = a.since.Add(-window)
	}
	selected := a.replayable(told, window, saved)
	c.mu.Lock()
	c.exempt = selected
	c.mu.Unlock()
}

// catchFailed decides what a failed sync does while the first batch after a restart is still pending: a rejected cursor, or one that
// keeps failing for another reason, is dropped so a fresh sync brings the account up, while a rate limit always keeps the cursor so
// the offline messages are not skipped. It returns true when the sync must restart without the cursor.
func (a *account) catchFailed(ctx context.Context, err error) bool {
	c := &a.catch
	c.mu.Lock()
	pending := !c.caught && a.first != ""
	if pending {
		c.failed++
	}
	tries := c.failed
	c.mu.Unlock()
	if !pending || errors.Is(err, mautrix.MLimitExceeded) {
		return false
	}
	var refused mautrix.HTTPError
	rejected := errors.As(err, &refused) && refused.Response != nil && refused.Response.StatusCode >= http.StatusBadRequest &&
		refused.Response.StatusCode < http.StatusInternalServerError && refused.Response.StatusCode != http.StatusTooManyRequests
	if !rejected && tries < catchTries {
		return false
	}
	if rejected {
		a.link.Log().Warn().Err(err).Msg("Matrix rejected the saved sync cursor; starting a fresh sync without catch-up")
	} else {
		a.link.Log().Warn().Err(err).Int("tries", tries).
			Msg("Matrix catch-up sync kept failing; starting a fresh sync, so messages sent while offline are not answered")
	}
	if err := a.client.Store.SaveNextBatch(ctx, a.client.UserID, ""); err != nil {
		a.link.Log().Warn().Err(err).Msg("Failed to clear the saved Matrix sync cursor")
	}
	c.mu.Lock()
	a.first = ""
	c.exempt, c.failed = nil, 0
	c.mu.Unlock()
	return true
}
