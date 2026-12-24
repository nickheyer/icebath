package seats

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/files"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lostGrace is how long an untracked guest run stays open before being marked cut off after an unexpected shutdown.
const lostGrace = time.Minute

// Cancellation reasons applied by this instance when halting remote guest runs.
const (
	supersededWhy = "The room was claimed by another icebath, cancelling runs from the prior host."
	revokedWhy    = "The member seat grant was revoked, cancelling the run."
	cutWhy        = "The reply was interrupted because this icebath stopped before completion."
)

// Seats manages guest room memberships hosted on remote icebaths for local profiles, handling seat grants, dispatches, approvals, and file transfers.
type Seats struct {
	config *config.Config
	store  *room.Store
	host   *runner.Runner
	shells *terminal.Terminal
	gate   *approvals.Approvals

	mu sync.Mutex
	// running maps active guest run IDs to their in-flight execution state.
	running map[string]*guest
}

// flushRetry and flushRetryMax bound backoff retries when persisting intermediate guest run state fails transiently.
const (
	flushRetry    = 200 * time.Millisecond
	flushRetryMax = 2 * time.Second
)

// guest tracks an active local run executing for a remote room.
type guest struct {
	run room.GuestRun
	// Target profile configuration
	settings *config.Config
	// Wakes the background state writer, while done closes once ended claims final persistence
	changed chan struct{}
	done    chan struct{}

	// Serializes intermediate TellGuest writes against Stop and finalization in ended
	saving sync.Mutex

	mu sync.Mutex
	// Backing runner session and pending approval prompts
	session string
	asks    []room.GuestAsk
	// Tracks Stop cancellation and ended finalization claims
	stopping, closed bool
	// Increments on each state transition, while written records the latest seq persisted to SQLite
	seq, written uint64
	// Tool calls collected during the run and the active tool
	tally room.Tally
}

func New(cfg *config.Config, store *room.Store, host *runner.Runner, shells *terminal.Terminal, gate *approvals.Approvals) *Seats {
	return &Seats{config: cfg, store: store, host: host, shells: shells, gate: gate, running: map[string]*guest{}}
}

// Holds reports whether any active guest room runs are currently executing on profile name.
func (s *Seats) Holds(name string) string {
	if name == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.running {
		if g.run.Profile == name {
			return "A shared room reply is still running on profile " + name + ". Wait for it to finish."
		}
	}
	return ""
}

// Catalog returns the current guest capabilities and reachability advertised for the active profile.
func (s *Seats) Catalog(ctx context.Context, cfg *config.Config) (link.Catalog, error) {
	installation, err := s.store.Authority(ctx)
	if err != nil {
		return link.Catalog{}, err
	}
	return link.CatalogOf(s.host.Settings(cfg.Profile()), installation), nil
}

// Refused represents a seat request rejection paired with a machine-readable wire code.
type Refused struct {
	Code string
	Err  error
}

func (r *Refused) Error() string { return r.Err.Error() }
func (r *Refused) Unwrap() error { return r.Err }

// Sentinel refusal errors returned for stale policies or catalogs.
var (
	errPolicy  = &Refused{Code: link.CodePolicy, Err: errors.New("Profile permissions changed since seating; the room must re-invite this member.")}
	errCatalog = &Refused{Code: link.CodeCatalog, Err: errors.New("Profile capabilities changed since seating; refresh the grant before retrying.")}
)

// invalid refuses a seat request this profile cannot serve as sent, in its own words. errors.Is matches it as room.ErrInvalid, so the
// member routes answer it with HTTP 400 invalid_room_request. The room host retries an answer from 500 up and counts its request as
// possibly run, which a refusal must not make it do.
type invalid string

func (e invalid) Error() string { return string(e) }

// Is reports whether target matches room.ErrInvalid.
func (e invalid) Is(target error) bool { return errors.Is(room.ErrInvalid, target) }

// authorize validates the seat grant token, checks permission and installation binding, and verifies the seat has not been revoked.
func (s *Seats) authorize(ctx context.Context, cfg *config.Config, token, permission string) (link.Claims, error) {
	secret, err := s.store.Secret(ctx)
	if err != nil {
		return link.Claims{}, err
	}
	claims, err := link.Verify(secret, token, permission, time.Now())
	if err != nil {
		return link.Claims{}, &Refused{Code: link.CodeGrant, Err: err}
	}
	installation, err := s.store.Authority(ctx)
	if err != nil {
		return link.Claims{}, err
	}
	if claims.Profile != cfg.Profile() || claims.Installation != installation {
		return link.Claims{}, &Refused{Code: link.CodeGrant, Err: errors.New("Grant does not match the target profile or icebath instance.")}
	}
	revoked, err := s.store.Revoked(ctx, claims.Scope(), time.UnixMilli(claims.Issued))
	if err != nil {
		return link.Claims{}, err
	}
	held, err := s.store.Holds(ctx, claims.Guest())
	if err != nil {
		return link.Claims{}, err
	}
	if revoked || !held {
		return link.Claims{}, &Refused{Code: link.CodeReauthorize, Err: room.ErrReauthorize}
	}
	return claims, nil
}

// Invitation carries the parameters sent by a remote room host when seating a local profile.
type Invitation struct {
	Room, Home, Authority string
	Epoch                 int64
	Member                string
}

// Invite seats the local profile into a remote room at the given epoch, superseding older-epoch runs and issuing a signed grant token.
func (s *Seats) Invite(ctx context.Context, cfg *config.Config, invitation Invitation) (link.Invited, error) {
	catalog, err := s.Catalog(ctx, cfg)
	if err != nil {
		return link.Invited{}, err
	}
	if catalog.URL == "" {
		// The room host files this same refusal as room.ErrInvalid when it reads an unreachable catalog itself.
		return link.Invited{}, invalid(catalog.Unreachable())
	}
	secret, err := s.store.Secret(ctx)
	if err != nil {
		return link.Invited{}, err
	}
	now := time.Now()
	claims := link.Claims{ID: "grant-" + strs.Random(16), Room: invitation.Room, Home: invitation.Home, Authority: invitation.Authority,
		Epoch: invitation.Epoch, Member: invitation.Member, Installation: catalog.Installation, Profile: cfg.Profile(),
		Policy: catalog.Policy.Digest, Issued: now.UnixMilli(), Expires: now.Add(link.DispatchTTL).UnixMilli(),
		Horizon: now.Add(link.StatusTTL).UnixMilli()}
	token, err := link.Issue(secret, claims)
	if err != nil {
		return link.Invited{}, err
	}
	if err := s.store.Reserve(ctx, claims.Guest()); err != nil {
		if errors.Is(err, room.ErrReauthorize) {
			return link.Invited{}, &Refused{Code: link.CodeReauthorize, Err: errors.New("Seat is already held by a newer room host epoch.")}
		}
		return link.Invited{}, err
	}
	s.supersede(ctx, claims)
	log.Info().Str("room", claims.Room).Str("member", claims.Member).Str("profile", claims.Profile).Str("authority", claims.Authority).
		Int64("epoch", claims.Epoch).Msg("Seated local profile in remote room")
	return link.Invited{Grant: token, Profile: claims.Profile, Catalog: catalog, Expires: time.UnixMilli(claims.Expires),
		Horizon: time.UnixMilli(claims.Horizon)}, nil
}

// supersede cancels any active local guest runs belonging to earlier host epochs of the same room.
func (s *Seats) supersede(ctx context.Context, claims link.Claims) {
	runs, err := s.store.GuestRuns(ctx, claims.Room, claims.Profile)
	if err != nil {
		log.Warn().Err(err).Str("room", claims.Room).Msg("Failed to list prior-epoch guest runs for cancellation")
		return
	}
	for _, run := range runs {
		if run.Epoch < claims.Epoch {
			s.host.CancelOf(run.Profile, room.Source, run.Origin, supersededWhy)
		}
	}
}

// Capabilities validates token and returns the verified claims alongside the current profile catalog.
func (s *Seats) Capabilities(ctx context.Context, cfg *config.Config, token string) (link.Claims, link.Catalog, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayStatus)
	if err != nil {
		return link.Claims{}, link.Catalog{}, err
	}
	catalog, err := s.Catalog(ctx, cfg)
	return claims, catalog, err
}

// Refresh renews a dispatch grant token within the seat's horizon if the profile policy has not changed.
func (s *Seats) Refresh(ctx context.Context, cfg *config.Config, token string) (link.Invited, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayDispatch)
	if err != nil {
		return link.Invited{}, err
	}
	catalog, err := s.Catalog(ctx, cfg)
	if err != nil {
		return link.Invited{}, err
	}
	if catalog.Policy.Digest != claims.Policy {
		return link.Invited{}, errPolicy
	}
	secret, err := s.store.Secret(ctx)
	if err != nil {
		return link.Invited{}, err
	}
	now := time.Now()
	renewed := claims
	renewed.ID, renewed.Issued = "grant-"+strs.Random(16), now.UnixMilli()
	renewed.Expires = min(now.Add(link.DispatchTTL).UnixMilli(), claims.Horizon)
	if renewed.Expires <= renewed.Issued {
		return link.Invited{}, &Refused{Code: link.CodeReauthorize, Err: errors.New("Seat grant horizon has expired; re-invite required.")}
	}
	fresh, err := link.Issue(secret, renewed)
	if err != nil {
		return link.Invited{}, err
	}
	return link.Invited{Grant: fresh, Profile: claims.Profile, Catalog: catalog, Expires: time.UnixMilli(renewed.Expires),
		Horizon: time.UnixMilli(renewed.Horizon)}, nil
}

// Revoke invalidates all prior grants for the seat and cancels any active runs in that scope.
func (s *Seats) Revoke(ctx context.Context, cfg *config.Config, token string) error {
	secret, err := s.store.Secret(ctx)
	if err != nil {
		return err
	}
	claims, err := link.Verify(secret, token, link.MayStatus, time.Now())
	if err != nil {
		return &Refused{Code: link.CodeGrant, Err: err}
	}
	if claims.Profile != cfg.Profile() {
		return &Refused{Code: link.CodeGrant, Err: errors.New("Grant does not belong to the target profile.")}
	}
	if err := s.store.Revoke(ctx, claims.Scope(), claims.Guest(), time.UnixMilli(claims.Horizon)); err != nil {
		return err
	}
	runs, err := s.store.GuestRuns(ctx, claims.Room, claims.Profile)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if run.Scope == claims.Scope() {
			s.host.CancelOf(run.Profile, room.Source, run.Origin, revokedWhy)
		}
	}
	return nil
}

// Offer starts or resumes a staged file upload for a guest run.
func (s *Seats) Offer(ctx context.Context, cfg *config.Config, token string, file link.Handed) (room.GuestFile, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayDispatch)
	if err != nil {
		return room.GuestFile{}, err
	}
	if s.host != nil && s.host.Held(claims.Profile) != "" {
		return room.GuestFile{}, room.ErrPaused
	}
	return s.store.BeginGuest(ctx, claims.Scope(), room.GuestFile{Name: file.Name, Kind: file.Kind, Mime: file.Mime, Size: file.Size,
		SHA256: file.SHA256})
}

// Chunk appends a byte chunk to a staged guest upload at offset.
func (s *Seats) Chunk(ctx context.Context, cfg *config.Config, token, id string, offset int64, data []byte) (room.GuestFile, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayDispatch)
	if err != nil {
		return room.GuestFile{}, err
	}
	if s.host != nil && s.host.Held(claims.Profile) != "" {
		return room.GuestFile{}, room.ErrPaused
	}
	return s.store.ChunkGuest(ctx, claims.Scope(), id, offset, data)
}

// Read returns a byte slice from a guest run's output file starting at offset.
func (s *Seats) Read(ctx context.Context, cfg *config.Config, token, id string, offset int64) ([]byte, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayStatus)
	if err != nil {
		return nil, err
	}
	_, data, err := s.store.ReadGuest(ctx, claims.Scope(), id, offset)
	return data, err
}

// origin returns the runner origin identifier used to correlate a guest run with its host session.
func origin(scope, task string, generation int64) string {
	return "guest/" + scope[:24] + "/" + task + "/" + strconv.FormatInt(generation, 10)
}

// Dispatch launches a local runner execution for a remote room task attempt, enforcing idempotency, policy/catalog checks, and uploaded file completeness.
func (s *Seats) Dispatch(ctx context.Context, cfg *config.Config, token, key string, dispatch link.Dispatch) (room.GuestRun, bool, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayDispatch)
	if err != nil {
		return room.GuestRun{}, false, err
	}
	if err := dispatch.Check(claims); err != nil {
		return room.GuestRun{}, false, err
	}
	if key != dispatch.Key() {
		return room.GuestRun{}, false, invalid("Idempotency-Key does not match expected task attempt key " + dispatch.Key() + ".")
	}
	scope := claims.Scope()
	digest := dispatch.Digest()
	if kept, ok, err := s.store.GuestTry(ctx, scope, dispatch.Task, dispatch.Generation); err != nil {
		return room.GuestRun{}, false, err
	} else if ok {
		if kept.Digest != digest {
			return room.GuestRun{}, false, room.ErrTaskTaken
		}
		return kept, true, nil
	}
	if s.host != nil && s.host.Held(claims.Profile) != "" {
		return room.GuestRun{}, false, room.ErrPaused
	}
	catalog, err := s.Catalog(ctx, cfg)
	if err != nil {
		return room.GuestRun{}, false, err
	}
	switch {
	case catalog.Policy.Digest != claims.Policy || dispatch.Policy != claims.Policy:
		return room.GuestRun{}, false, errPolicy
	case catalog.Digest != dispatch.Catalog:
		return room.GuestRun{}, false, errCatalog
	}
	settings := s.host.Settings(claims.Profile)
	var given []files.Given
	for _, file := range dispatch.Files {
		_, data, err := s.store.HeldGuest(ctx, scope, file.SHA256, file.Size)
		if err != nil {
			return room.GuestRun{}, false, err
		}
		given = append(given, files.Given{Name: file.Name, Kind: file.Kind, Mime: file.Mime, Data: data})
	}
	session, err := s.store.GuestSession(ctx, claims.Room, claims.Member, claims.Profile)
	if err != nil {
		return room.GuestRun{}, false, err
	}
	title := sessions.FitTitle("Room: " + strs.Filled(dispatch.Name, dispatch.Room))
	session = s.sessionOf(ctx, claims, session, title)
	kept, replayed, err := s.store.AdmitGuest(ctx, room.GuestRun{Scope: scope, Task: dispatch.Task, Generation: dispatch.Generation,
		Run: "gr_" + strs.Random(16), Origin: origin(scope, dispatch.Task, dispatch.Generation), Profile: claims.Profile,
		Room: claims.Room, Member: claims.Member, Epoch: claims.Epoch, Digest: digest, Session: session})
	if err != nil || replayed {
		return kept, replayed, err
	}
	media, lines, err := files.Give(s.shells, settings, scope, kept.Run, given)
	if err != nil {
		s.drop(ctx, kept)
		return room.GuestRun{}, false, err
	}
	kept.Status = room.GuestRunning
	g := &guest{run: kept, settings: settings, session: session, changed: make(chan struct{}, 1), done: make(chan struct{}), seq: 1}
	// Attributes the run to the remote room host as a bot author so no chat app fronts it and it cannot relax session protections.
	hosting := tools.Author{ID: tools.BotID(claims.Room, claims.Authority), Name: strs.Head(title, tools.MaxAuthorField), Bot: true}
	request := runner.Request{Profile: claims.Profile, Source: room.Source, Origin: kept.Origin, Title: title, Session: session,
		Text: dispatch.Prompt + lines, Media: media, Instructions: dispatch.Instructions, Author: hosting, Hidden: true,
		Settings: policy.Overrides(settings),
		Watch: func(step runner.Step) {
			s.watched(g, step)
		}}
	s.mu.Lock()
	s.running[kept.Run] = g
	s.mu.Unlock()
	if _, err := s.host.Dispatch(context.WithoutCancel(ctx), request, func(run *runner.Run) { s.ended(g, run.Reply, run.Current()) }); err != nil {
		s.mu.Lock()
		delete(s.running, kept.Run)
		s.mu.Unlock()
		files.Forget(settings, scope, kept.Run)
		s.drop(ctx, kept)
		return room.GuestRun{}, false, err
	}
	if !s.flush(ctx, g, "Failed to mark guest run as running") {
		g.signal()
	}
	s.host.Go(claims.Profile, func(ctx context.Context) { s.follow(ctx, g) })
	log.Info().Str("room", kept.Room).Str("member", kept.Member).Str("profile", kept.Profile).Str("run", kept.Run).
		Msg("Dispatched local profile run for remote room")
	return kept, false, nil
}

// drop deletes a guest run record that failed to dispatch so the same attempt can be retried.
func (s *Seats) drop(ctx context.Context, run room.GuestRun) {
	if err := s.store.DropGuest(ctx, run.Run); err != nil {
		log.Warn().Err(err).Str("run", run.Run).Msg("Failed to roll back guest run after dispatch error")
	}
}

// sessionOf validates and updates the hidden runner session for a guest profile, returning "" if a fresh session is needed.
func (s *Seats) sessionOf(ctx context.Context, claims link.Claims, session, title string) string {
	if session == "" {
		return ""
	}
	kept, err := s.host.Store(s.host.Settings(claims.Profile))
	if err != nil {
		return session
	}
	held, err := kept.Get(ctx, session)
	switch {
	case err != nil || held.GetProfile() != claims.Profile:
		return ""
	case held.GetSource() != room.Source:
		log.Warn().Str("room", claims.Room).Str("member", claims.Member).Str("session", session).Str("source", held.GetSource()).
			Msg("Existing session does not belong to rooms source; starting a fresh session")
		return ""
	}
	if _, err := sessions.Label(ctx, kept, held, title, room.Source); err != nil {
		log.Warn().Str("room", claims.Room).Str("member", claims.Member).Str("session", session).Err(err).
			Msg("Failed to update guest room session title")
	}
	return session
}

// watched records session continuity and pending approval prompts in memory and wakes the background writer without blocking Watch.
func (s *Seats) watched(g *guest, step runner.Step) {
	g.tally.Note(step)
	if !step.Prompted && step.Continued == "" {
		return
	}
	var next []room.GuestAsk
	if step.Prompted {
		next = asks(step.Approvals)
	}
	g.mu.Lock()
	changed := false
	if step.Prompted && !sameAsks(g.asks, next) {
		g.asks = next
		changed = true
	}
	if step.Continued != "" && step.Continued != g.session {
		g.session = step.Continued
		changed = true
	}
	if changed {
		g.seq++
	}
	wake := changed && !g.closed
	g.mu.Unlock()
	if wake {
		g.signal()
	}
}

// signal wakes the guest's background writer if a notification is not already queued.
func (g *guest) signal() {
	select {
	case g.changed <- struct{}{}:
	default:
	}
}

// snapshotLocked builds the GuestRun state to persist while g.mu is held.
func (g *guest) snapshotLocked() room.GuestRun {
	run := g.run
	run.Session = g.session
	switch {
	case g.stopping:
		run.Status = room.GuestStopping
	case len(g.asks) > 0:
		run.Status = room.GuestWaiting
		run.Approvals = slices.Clone(g.asks)
	default:
		run.Status = room.GuestRunning
		run.Approvals = nil
	}
	return run
}

// overlay applies in-memory session, approval, stop, and tool progress state onto a GuestRun loaded from SQLite.
func (g *guest) overlay(run *room.GuestRun) {
	g.mu.Lock()
	if g.session != "" {
		run.Session = g.session
	}
	switch {
	case g.stopping || run.Status == room.GuestStopping:
		run.Status = room.GuestStopping
	case len(g.asks) > 0:
		run.Status = room.GuestWaiting
		run.Approvals = slices.Clone(g.asks)
	case g.seq > 0:
		run.Status = room.GuestRunning
		run.Approvals = nil
	}
	g.mu.Unlock()
	run.Tool, run.Progressed = g.tally.Now()
}

// follow persists queued Watch state changes off the runner callback path until the run concludes or icebath stops.
func (s *Seats) follow(ctx context.Context, g *guest) {
	var timer *time.Timer
	var retry <-chan time.Time
	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			retry = nil
		}
	}
	defer stopTimer()
	delay := flushRetry
	for {
		select {
		case <-g.changed:
		case <-retry:
		case <-g.done:
			return
		case <-ctx.Done():
			// Persist any final session continuation before a run left for startup recovery exits.
			s.flush(context.Background(), g, "Failed to persist guest run state during shutdown")
			return
		}
		stopTimer()
		if s.flush(ctx, g, "Failed to persist guest run wait state") {
			delay = flushRetry
			continue
		}
		if ctx.Err() != nil {
			s.flush(context.Background(), g, "Failed to persist guest run state during shutdown")
			return
		}
		if timer == nil {
			timer = time.NewTimer(delay)
		} else {
			timer.Reset(delay)
		}
		retry = timer.C
		delay = min(delay*2, flushRetryMax)
	}
}

// flush writes the latest unpersisted intermediate state for g to SQLite, returning true when nothing remains queued.
func (s *Seats) flush(ctx context.Context, g *guest, failure string) bool {
	g.saving.Lock()
	defer g.saving.Unlock()
	g.mu.Lock()
	if g.closed || g.written == g.seq {
		g.mu.Unlock()
		return true
	}
	seq := g.seq
	run := g.snapshotLocked()
	g.mu.Unlock()
	if err := s.store.TellGuest(ctx, run); err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, room.ErrClosed) {
			log.Warn().Err(err).Str("room", run.Room).Str("run", run.Run).Msg(failure)
		}
		g.mu.Lock()
		closed := g.closed
		g.mu.Unlock()
		return closed
	}
	g.mu.Lock()
	if g.written < seq {
		g.written = seq
	}
	caughtUp := g.closed || g.written == g.seq
	g.mu.Unlock()
	if !caughtUp {
		g.signal()
	}
	return true
}

// sameAsks reports whether two GuestAsk slices carry identical prompt state.
func sameAsks(a, b []room.GuestAsk) bool {
	return slices.EqualFunc(a, b, func(x, y room.GuestAsk) bool {
		return x.ID == y.ID && x.Command == y.Command && x.Reason == y.Reason && x.Title == y.Title &&
			slices.Equal(x.Choices, y.Choices) && x.Deadline.Equal(y.Deadline)
	})
}

// asks converts runner approval prompts into the GuestAsk format expected by remote rooms.
func asks(prompts []runner.Approval) []room.GuestAsk {
	out := make([]room.GuestAsk, 0, len(prompts))
	for _, prompt := range prompts {
		var choices []string
		for _, choice := range prompt.Choices {
			if choice.Value == approvals.Once || choice.Value == approvals.Deny {
				choices = append(choices, choice.Value)
			}
		}
		if len(choices) == 0 {
			choices = []string{approvals.Once, approvals.Deny}
		}
		deadline := prompt.Deadline
		if deadline.Unix() <= 0 {
			deadline = time.Time{}
		}
		out = append(out, room.GuestAsk{ID: prompt.ID, Command: prompt.Command, Reason: prompt.Reason, Title: prompt.Title, Choices: choices,
			Deadline: deadline})
	}
	return out
}

// ended finalizes an active guest run when the runner completes.
func (s *Seats) ended(g *guest, reply runner.Reply, current string) {
	g.mu.Lock()
	g.closed = true
	session := g.session
	g.mu.Unlock()
	close(g.done)

	g.saving.Lock()
	defer g.saving.Unlock()

	s.mu.Lock()
	delete(s.running, g.run.Run)
	s.mu.Unlock()
	run := g.run
	run.Tools, run.Omitted = g.tally.Uses()
	s.conclude(context.Background(), run, g.settings, reply, cmp.Or(reply.Session, current, session))
}

// conclude records the terminal status, error, output text, and shared files of a finished guest run, then deletes staged inputs.
func (s *Seats) conclude(ctx context.Context, run room.GuestRun, settings *config.Config, reply runner.Reply, session string) {
	run.Session, run.Approvals, run.Cause, run.Halt = session, nil, reply.Cause, reply.Halt
	switch {
	case reply.Stopped || reply.Halt != "":
		run.Status, run.Error = room.GuestCancelled, strs.Filled(reply.Failure, "The reply was stopped before completion.")
	case strings.TrimSpace(reply.Failure) != "":
		run.Status, run.Error = room.GuestFailed, reply.Failure
	default:
		run.Status = room.GuestCompleted
		clean, shared, err := files.Gather(ctx, s.host, s.shells, settings, session, reply.Text)
		if err != nil {
			run.Status, run.Error = room.GuestFailed, "Failed to read shared output files: "+strs.Sentence(err.Error())
			break
		}
		staged, err := s.store.StageGuest(ctx, run.Scope, run.Run, shared)
		if err != nil {
			run.Status, run.Error = room.GuestFailed, "Failed to store shared output files: "+strs.Sentence(err.Error())
			break
		}
		run.Output, run.Files = clean, staged
	}
	if err := files.Forget(settings, run.Scope, run.Run); err != nil {
		log.Warn().Err(err).Str("run", run.Run).Msg("Failed to clean up guest run input files")
	}
	if err := s.store.TellGuest(ctx, run); err != nil {
		log.Warn().Err(err).Str("run", run.Run).Msg("Failed to record guest run outcome")
		return
	}
	log.Info().Str("room", run.Room).Str("member", run.Member).Str("run", run.Run).Str("came", run.Status).
		Msg("Guest run for remote room finished")
}

// Status returns the current state of a guest run, reconciling interrupted runs from runner history or lostGrace timeout.
func (s *Seats) Status(ctx context.Context, cfg *config.Config, token, id string) (room.GuestRun, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayStatus)
	if err != nil {
		return room.GuestRun{}, err
	}
	run, err := s.store.GuestRun(ctx, claims.Scope(), id)
	if err != nil || room.GuestOver(run.Status) {
		return run, err
	}
	s.mu.Lock()
	g, followed := s.running[run.Run]
	s.mu.Unlock()
	if followed {
		g.overlay(&run)
		return run, nil
	}
	for _, record := range s.host.Live(run.Profile) {
		if record.Source == room.Source && record.Origin == run.Origin {
			return run, nil
		}
	}
	for _, record := range s.host.Recent(run.Profile) {
		if record.Source == room.Source && record.Origin == run.Origin {
			// Finalize runs from prior runner processes using recent retained state.
			reply := record.Reply
			s.conclude(ctx, run, s.host.Settings(run.Profile), reply, cmp.Or(reply.Session, record.Session))
			return s.store.GuestRun(ctx, claims.Scope(), id)
		}
	}
	if time.Since(run.Updated) > lostGrace {
		s.conclude(ctx, run, s.host.Settings(run.Profile), runner.Reply{Stopped: true, Halt: runner.HaltCut, Failure: cutWhy}, run.Session)
		return s.store.GuestRun(ctx, claims.Scope(), id)
	}
	return run, nil
}

// Try returns the status of a previously dispatched task attempt, or ErrNoTask if unknown.
func (s *Seats) Try(ctx context.Context, cfg *config.Config, token, task string, generation int64) (room.GuestRun, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayStatus)
	if err != nil {
		return room.GuestRun{}, err
	}
	run, ok, err := s.store.GuestTry(ctx, claims.Scope(), task, generation)
	if err != nil {
		return room.GuestRun{}, err
	}
	if !ok {
		return room.GuestRun{}, room.ErrNoTask
	}
	return s.Status(ctx, cfg, token, run.Run)
}

// Stop cancels an active guest run and marks it stopping.
func (s *Seats) Stop(ctx context.Context, cfg *config.Config, token, id, why string) (room.GuestRun, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayStop)
	if err != nil {
		return room.GuestRun{}, err
	}
	run, err := s.store.GuestRun(ctx, claims.Scope(), id)
	if err != nil || room.GuestOver(run.Status) {
		return run, err
	}
	s.host.CancelOf(run.Profile, room.Source, run.Origin, strs.Filled(strs.Full(why), "The room cancelled the reply."))
	s.mu.Lock()
	g := s.running[run.Run]
	s.mu.Unlock()
	if g != nil {
		g.saving.Lock()
		defer g.saving.Unlock()
		g.mu.Lock()
		if g.closed {
			g.mu.Unlock()
			return s.store.GuestRun(ctx, claims.Scope(), id)
		}
		g.stopping = true
		run.Session = cmp.Or(g.session, run.Session)
		g.mu.Unlock()
	}
	run.Status = room.GuestStopping
	if err := s.store.TellGuest(ctx, run); err != nil {
		return room.GuestRun{}, err
	}
	return s.store.GuestRun(ctx, claims.Scope(), id)
}

// Approve resolves a pending tool approval prompt for an active guest run.
func (s *Seats) Approve(ctx context.Context, cfg *config.Config, token, id, request, choice string) error {
	claims, err := s.authorize(ctx, cfg, token, link.MayApprove)
	if err != nil {
		return err
	}
	if choice != approvals.Once && choice != approvals.Deny {
		return invalid("Approval choice must be once or deny.")
	}
	run, err := s.store.GuestRun(ctx, claims.Scope(), id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	g := s.running[run.Run]
	s.mu.Unlock()
	if g != nil {
		g.overlay(&run)
	}
	if !slices.ContainsFunc(run.Approvals, func(ask room.GuestAsk) bool { return ask.ID == request }) {
		return room.ErrNoAsk
	}
	if run.Session == "" || s.gate.Resolve(run.Session, approvals.Answer{ID: request, Choice: choice}) == 0 {
		return room.ErrNoAsk
	}
	return nil
}
