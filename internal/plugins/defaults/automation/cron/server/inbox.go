package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	cronv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Inbox is the delivery address that files a finished run's own session into the profile inbox as an unread item.
const Inbox = "inbox"

// Inbox listing limits: the default page, the largest page and the number of items kept on disk.
const (
	inboxPage    = 50
	inboxMost    = 200
	inboxPreview = 280
)

// InboxItem is a finished job run filed into the profile inbox. The run's session is the item: nothing is copied out of it.
type InboxItem struct {
	Session   string    `json:"session"`
	Job       string    `json:"job,omitempty"`
	JobName   string    `json:"job_name,omitempty"`
	Delivered time.Time `json:"delivered"`
	Preview   string    `json:"preview,omitempty"`
	Failure   bool      `json:"failure,omitempty"`
	// Read is when the item was marked read, or zero while it is unread.
	Read time.Time `json:"read,omitzero"`
	// Running is filled when listing and reports that the run session is still replying.
	Running bool `json:"-"`
}

// Unread reports whether the item has not been marked read.
func (i InboxItem) Unread() bool { return i.Read.IsZero() }

// InboxPage is one listing of the inbox, newest first.
type InboxPage struct {
	Items []InboxItem
	// Unread counts unread items among the newest inboxMost.
	Unread int
}

type inboxFile struct {
	Items []InboxItem `json:"items"`
}

// ErrNoInboxItem reports that no inbox item is filed for a session.
var ErrNoInboxItem = errors.New("That inbox item no longer exists. List the inbox again to see the items it holds.")

func (s *Store) inboxPath() string { return filepath.Join(s.dir, "inbox.json") }

// inboxed reads, changes and saves the inbox under its lock. change returns false when nothing needs saving.
func (s *Store) inboxed(ctx context.Context, change func(items []InboxItem) ([]InboxItem, bool, error)) ([]InboxItem, error) {
	release, err := fsx.Lock(ctx, filepath.Join(s.dir, ".inbox.lock"), lockWait)
	if err != nil {
		return nil, err
	}
	defer release()
	var f inboxFile
	data, err := os.ReadFile(s.inboxPath())
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, &f); err != nil {
			return nil, fmt.Errorf("Failed to parse the inbox file %s: %w. Fix or remove it to file new results.", s.inboxPath(), err)
		}
	}
	items, save, err := change(f.Items)
	if err != nil || !save {
		return items, err
	}
	slices.SortStableFunc(items, func(a, b InboxItem) int { return b.Delivered.Compare(a.Delivered) })
	if len(items) > inboxMost {
		items = items[:inboxMost]
	}
	out, err := json.MarshalIndent(inboxFile{Items: items}, "", "  ")
	if err != nil {
		return nil, err
	}
	return items, fsx.Replace(s.inboxPath(), append(out, '\n'), 0o600)
}

// File files a delivered run into the profile inbox as unread. Filing the same session again refreshes its item and marks it unread.
func (s *Scheduler) File(ctx context.Context, cfg *config.Config, delivery runner.Delivery) error {
	if delivery.Session == "" {
		return runner.Permanent(errors.New("The inbox files a run's own session, and this result has no session. Deliver it to a chat or a notice instead."))
	}
	store, err := s.host.Store(cfg)
	if err != nil {
		return err
	}
	found, err := store.Get(ctx, delivery.Session)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return runner.Permanent(fmt.Errorf("Session %s no longer exists, so its result could not be filed into the inbox.", delivery.Session))
	case err != nil:
		return err
	case found.GetProfile() != cfg.Profile():
		return runner.Permanent(fmt.Errorf("Session %s belongs to another profile, so its result could not be filed into this inbox.", delivery.Session))
	}
	item := InboxItem{Session: delivery.Session, JobName: strs.Filled(delivery.Title, delivery.Origin), Delivered: time.Now(),
		Preview: strs.Fit(strs.Line(delivery.Text), inboxPreview, "..."), Failure: delivery.Failure}
	if delivery.Source == Source {
		item.Job = delivery.Origin
	}
	// Mark the session unread (last_read_at = 0) so newly filed and re-filed inbox items appear unread until read.
	if _, err := store.Mark(ctx, &sessionsv1.MarkRequest{Id: delivery.Session, Unread: true}); err != nil {
		if errors.Is(err, sessions.ErrNotFound) {
			return runner.Permanent(fmt.Errorf("Session %s no longer exists, so its result could not be filed into the inbox.", delivery.Session))
		}
		return err
	}
	_, err = storeOf(cfg).inboxed(ctx, func(items []InboxItem) ([]InboxItem, bool, error) {
		items = slices.DeleteFunc(items, func(old InboxItem) bool { return old.Session == item.Session })
		return append(items, item), true, nil
	})
	if err == nil {
		s.raise(cfg, item.Job)
	}
	return err
}

// Inbox lists up to limit inbox items for cfg, newest first, dropping items whose session was deleted.
func (s *Scheduler) Inbox(ctx context.Context, cfg *config.Config, limit int) (InboxPage, error) {
	if limit <= 0 {
		limit = inboxPage
	}
	limit = min(limit, inboxMost)
	sessionStore, err := s.host.Store(cfg)
	if err != nil {
		return InboxPage{}, err
	}
	// The read state is the run session's own read mark, so every client shows one unread state. A finished run a client continued as
	// its own chat is unread only after an explicit mark, because its own turns move its activity past the read time.
	found := map[string]*sessionsv1.Session{}
	items, err := storeOf(cfg).inboxed(ctx, func(items []InboxItem) ([]InboxItem, bool, error) {
		kept := items[:0]
		for _, item := range items {
			session, err := sessionStore.Get(ctx, item.Session)
			if errors.Is(err, sessions.ErrNotFound) {
				continue
			}
			if err == nil {
				found[item.Session] = session
			}
			kept = append(kept, item)
		}
		return kept, len(kept) != len(items), nil
	})
	if err != nil {
		return InboxPage{}, err
	}
	slices.SortStableFunc(items, func(a, b InboxItem) int { return b.Delivered.Compare(a.Delivered) })
	page := InboxPage{}
	_, driven := s.host.Driver()
	for i, item := range items {
		if i >= inboxMost {
			break
		}
		session, continued := found[item.Session], false
		if session != nil {
			continued = sessions.InboxContinued(session)
			if !continued {
				item.Read = readAt(session, item)
			}
		}
		if item.Unread() {
			page.Unread++
		}
		if i < limit {
			item.Running = driven && !continued && !s.host.Idle(item.Session)
			page.Items = append(page.Items, item)
		}
	}
	return page, nil
}

// readAt returns when an inbox item counts as read from its session's read mark: zero while the session is unread, else the time the
// item was marked read, or its delivery when the session was read elsewhere.
func readAt(session *sessionsv1.Session, item InboxItem) time.Time {
	if session.GetUnread() {
		return time.Time{}
	}
	if !item.Read.IsZero() {
		return item.Read
	}
	return item.Delivered
}

// Stores returns no session stores: the inbox target only answers which sessions are filed in the inbox.
func (InboxTarget) Stores() map[string]sessions.Store { return nil }

// Inboxed reports whether session is filed in cfg's inbox.
func (t InboxTarget) Inboxed(ctx context.Context, cfg *config.Config, session string) (bool, error) {
	items, err := storeOf(cfg).inboxed(ctx, func(items []InboxItem) ([]InboxItem, bool, error) { return items, false, nil })
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(items, func(item InboxItem) bool { return item.Session == session }), nil
}

// MarkInbox marks the inbox item for session read or unread and returns it.
func (s *Scheduler) MarkInbox(ctx context.Context, cfg *config.Config, session string, read bool) (InboxItem, error) {
	session = strings.TrimSpace(session)
	var item InboxItem
	_, err := storeOf(cfg).inboxed(ctx, func(items []InboxItem) ([]InboxItem, bool, error) {
		at := slices.IndexFunc(items, func(item InboxItem) bool { return item.Session == session })
		if at < 0 {
			return items, false, ErrNoInboxItem
		}
		switch {
		case read && items[at].Read.IsZero():
			items[at].Read = time.Now()
		case !read:
			items[at].Read = time.Time{}
		}
		item = items[at]
		return items, true, nil
	})
	if err != nil {
		return InboxItem{}, err
	}
	// The session's own read mark is the read state every client shows.
	if sessionStore, err := s.host.Store(cfg); err == nil {
		if _, err := sessionStore.Mark(ctx, &sessionsv1.MarkRequest{Id: session, Read: read, Unread: !read}); err != nil {
			log.Debug().Str("profile", cfg.Profile()).Str("session", session).Err(err).Msg("Failed to mark the inbox session")
		}
	}
	s.raise(cfg, item.Job)
	if _, driven := s.host.Driver(); driven {
		item.Running = !s.host.Idle(item.Session)
	}
	return item, nil
}

// InboxTarget is the runner registrant offering the inbox delivery target. It is kept apart from the scheduler service, so stopping the
// scheduler does not hold inbox deliveries.
type InboxTarget struct {
	Scheduler *Scheduler
}

// Sources returns nil because the inbox target starts no runs.
func (InboxTarget) Sources() []runner.Source { return nil }

// Targets returns the inbox delivery target.
func (t InboxTarget) Targets(*config.Config) []runner.Target {
	return []runner.Target{{Kind: Inbox, Title: "Inbox", About: "Files the run's own session into the profile inbox as an unread result",
		Keyed: true, Deliver: func(ctx context.Context, cfg *config.Config, _ string, delivery runner.Delivery) error {
			return t.Scheduler.File(ctx, cfg, delivery)
		}}}
}

// inboxes reports whether a comma-separated address list files into the inbox.
func inboxes(addresses ...string) bool {
	for _, list := range addresses {
		for _, address := range runner.Split(list) {
			if strings.EqualFold(address, Inbox) {
				return true
			}
		}
	}
	return false
}

// errInboxScript refuses the inbox target on a script-only job, whose fires write no run session to file.
var errInboxScript = errors.New("Inbox delivery needs an agent run: an agentless job writes no session for the inbox to file, so every " +
	"run would fail delivery. Deliver it to local, origin, a chat or a notice instead.")

// unfiled replaces the inbox in addresses with the job's creating session, or a notice, for a run that ended without a session to file.
func (s *Scheduler) unfiled(job *Job, addresses string) string {
	fallback := noticeTarget
	if job.Origin != nil {
		if address := s.host.Address(*job.Origin); address != "" {
			fallback = address
		}
	}
	var out []string
	for _, address := range runner.Split(addresses) {
		if strings.EqualFold(address, Inbox) {
			address = fallback
		}
		if !slices.Contains(out, address) {
			out = append(out, address)
		}
	}
	return strings.Join(out, ",")
}

// InboxDefault returns the inbox for a job created in session on surface without a delivery target or with origin, when the profile
// files jobs from that surface into the inbox. Agentless jobs keep their target because they write no session to file, and so do jobs
// created in the profile's bot session, whose turns belong in that chat rather than the inbox.
func (s *Scheduler) InboxDefault(ctx context.Context, cfg *config.Config, surface, session string, deliver *string, noAgent bool) *string {
	if noAgent || surface == "" || deliver != nil && strings.TrimSpace(*deliver) != "" && strings.TrimSpace(*deliver) != runner.FromOrigin {
		return deliver
	}
	if !slices.ContainsFunc(cfg.GetStringSlice(cronconfig.InboxSurfaces), func(name string) bool {
		return strings.EqualFold(strings.TrimSpace(name), surface)
	}) || s.botChat(ctx, cfg, session) {
		return deliver
	}
	inbox := Inbox
	return &inbox
}

// botChat reports whether session, or any session in its compression chain, is the profile's bot session. A title that cannot be read
// counts as the bot session, so a chat that cannot be proven otherwise keeps the requested target instead of moving its results away.
func (s *Scheduler) botChat(ctx context.Context, cfg *config.Config, session string) bool {
	if session == "" {
		return false
	}
	store, err := s.host.Store(cfg)
	if err != nil {
		return true
	}
	chain, err := store.Lineage(ctx, session)
	if err != nil {
		return true
	}
	if !slices.Contains(chain, session) {
		chain = append(chain, session)
	}
	for _, id := range chain {
		found, err := store.Get(ctx, id)
		switch {
		case errors.Is(err, sessions.ErrNotFound):
		case err != nil:
			return true
		case found.GetTitle() == sessions.BotChat:
			return true
		}
	}
	return false
}

func inboxRecord(item InboxItem) *cronv1.InboxItem {
	return &cronv1.InboxItem{Session: item.Session, Job: item.Job, JobName: item.JobName, Delivered: stamp(item.Delivered), Preview: item.Preview,
		Unread: item.Unread(), Running: item.Running, Failure: item.Failure}
}

func (s *service) Inbox(ctx context.Context, request *cronv1.InboxRequest) (*cronv1.InboxResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	page, err := s.scheduler.Inbox(ctx, cfg, int(request.GetLimit()))
	if err != nil {
		return nil, err
	}
	response := &cronv1.InboxResponse{Unread: int32(page.Unread)}
	for _, item := range page.Items {
		response.Items = append(response.Items, inboxRecord(item))
	}
	return response, nil
}

func (s *service) MarkInbox(ctx context.Context, request *cronv1.MarkInboxRequest) (*cronv1.MarkInboxResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	item, err := s.scheduler.MarkInbox(ctx, cfg, request.GetSession(), request.GetRead())
	if errors.Is(err, ErrNoInboxItem) {
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	if err != nil {
		return nil, err
	}
	return &cronv1.MarkInboxResponse{Item: inboxRecord(item)}, nil
}
