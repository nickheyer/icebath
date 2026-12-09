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

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/files"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a run of a reply whose icebath went away before it ended is looked for among the runs of its profile before it is told as
// cut off
const lostGrace = time.Minute

// Why a reply run here for a room elsewhere was stopped by this icebath
const (
	supersededWhy = "The room was taken over by another icebath, so the reply asked by the one before was stopped."
	revokedWhy    = "The seat in the room was given back, so its reply was stopped."
	cutWhy        = "The reply was cut off as this icebath stopped before it ended."
)

// The seats profiles of this computer hold in rooms other icebaths host: the grants this icebath gives for them, the replies those rooms
// ask of them, run here as runs of each profile, and the files those replies are handed and share
type Seats struct {
	config *config.Config
	store  *room.Store
	host   *runner.Runner
	shells *terminal.Terminal
	gate   *approvals.Approvals

	mu sync.Mutex
	// Replies running in this icebath, by the id of their run here
	running map[string]*guest
}

// A reply running in this icebath for a room elsewhere
type guest struct {
	run room.GuestRun
	// Settings of the profile that answers
	settings *config.Config

	mu sync.Mutex
	// Session the run is in, and the approvals it waits on as they last changed
	session string
	prompts []runner.Approval
}

func New(cfg *config.Config, store *room.Store, host *runner.Runner, shells *terminal.Terminal, gate *approvals.Approvals) *Seats {
	return &Seats{config: cfg, store: store, host: host, shells: shells, gate: gate, running: map[string]*guest{}}
}

// What this icebath offers of the profile as a member of rooms of other icebaths now
func (s *Seats) Catalog(ctx context.Context, cfg *config.Config) (link.Catalog, error) {
	installation, err := s.store.Authority(ctx)
	if err != nil {
		return link.Catalog{}, err
	}
	return link.CatalogOf(s.host.Settings(cfg.Profile()), installation), nil
}

// A refusal of a seat, with the code the icebath that asked reads it by
type Refused struct {
	Code string
	Err  error
}

func (r *Refused) Error() string { return r.Err.Error() }
func (r *Refused) Unwrap() error { return r.Err }

// Refusals of a request of a seat
var (
	errPolicy = &Refused{Code: link.CodePolicy, Err: errors.New("The profile's permissions changed since it was seated, so the room has to seat " +
		"it again.")}
	errCatalog = &Refused{Code: link.CodeCatalog, Err: errors.New("This icebath's offer for the profile changed since it was seated. " +
		"Take the new offer, then ask again.")}
)

// The claims of the grant once it checks out for the profile of the request and allows the permission: signed by this icebath, in its
// time, of this profile, not revoked and the seat still reserved for it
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
		return link.Claims{}, &Refused{Code: link.CodeGrant, Err: errors.New("The grant is for another profile or another icebath.")}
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

// What an invitation of a room asks, as the icebath that hosts the room sends it
type Invitation struct {
	Room, Home, Authority string
	Epoch                 int64
	Member                string
}

// Seats the profile of the request in the room of the invitation: the seat reserved for the room as hosted at its epoch, which stops the
// replies run for it at an older epoch, and the grant of the seat with what this icebath offers of the profile. Refused while the profile
// can't be reached by other icebaths, and when a newer host of the room holds the seat
func (s *Seats) Invite(ctx context.Context, cfg *config.Config, invitation Invitation) (link.Invited, error) {
	catalog, err := s.Catalog(ctx, cfg)
	if err != nil {
		return link.Invited{}, err
	}
	if catalog.URL == "" {
		return link.Invited{}, errors.New(catalog.Unreachable())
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
			return link.Invited{}, &Refused{Code: link.CodeReauthorize, Err: errors.New("A newer host for that room has the " +
				"profile's seat, so the request from the older host was refused.")}
		}
		return link.Invited{}, err
	}
	s.supersede(ctx, claims)
	log.Info().Str("room", claims.Room).Str("member", claims.Member).Str("profile", claims.Profile).Str("authority", claims.Authority).
		Int64("epoch", claims.Epoch).Msg("A profile was seated in a room on another icebath")
	return link.Invited{Grant: token, Profile: claims.Profile, Catalog: catalog, Expires: time.UnixMilli(claims.Expires),
		Horizon: time.UnixMilli(claims.Horizon)}, nil
}

// Stops the replies the profile runs for the room as it was hosted at an epoch before the claims', which no later host takes
func (s *Seats) supersede(ctx context.Context, claims link.Claims) {
	runs, err := s.store.GuestRuns(ctx, claims.Room, claims.Profile)
	if err != nil {
		log.Warn().Err(err).Str("room", claims.Room).Msg("A room's replies from before its host change could not be listed")
		return
	}
	for _, run := range runs {
		if run.Epoch < claims.Epoch {
			s.host.CancelOf(run.Profile, room.Source, run.Origin, supersededWhy)
		}
	}
}

// The grant checked out, with what this icebath offers of its profile now
func (s *Seats) Capabilities(ctx context.Context, cfg *config.Config, token string) (link.Claims, link.Catalog, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayStatus)
	if err != nil {
		return link.Claims{}, link.Catalog{}, err
	}
	catalog, err := s.Catalog(ctx, cfg)
	return claims, catalog, err
}

// A new grant of the seat that starts replies for another day, within the time the old one serves. Refused once what the profile may do
// changed since it was seated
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
		return link.Invited{}, &Refused{Code: link.CodeReauthorize, Err: errors.New("The grant has expired, so the room has to seat the " +
			"member again.")}
	}
	fresh, err := link.Issue(secret, renewed)
	if err != nil {
		return link.Invited{}, err
	}
	return link.Invited{Grant: fresh, Profile: claims.Profile, Catalog: catalog, Expires: time.UnixMilli(renewed.Expires),
		Horizon: time.UnixMilli(renewed.Horizon)}, nil
}

// Revokes every grant of the seat issued so far, and stops the replies running for it. A seat revoked before is revoked again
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
		return &Refused{Code: link.CodeGrant, Err: errors.New("The grant is for another profile.")}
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

// Opens or takes up again a file of a reply the room hands the seat
func (s *Seats) Offer(ctx context.Context, cfg *config.Config, token string, file link.Handed) (room.GuestFile, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayDispatch)
	if err != nil {
		return room.GuestFile{}, err
	}
	return s.store.BeginGuest(ctx, claims.Scope(), room.GuestFile{Name: file.Name, Kind: file.Kind, Mime: file.Mime, Size: file.Size,
		SHA256: file.SHA256})
}

// Takes one chunk of a file of the seat at the offset given
func (s *Seats) Chunk(ctx context.Context, cfg *config.Config, token, id string, offset int64, data []byte) (room.GuestFile, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayDispatch)
	if err != nil {
		return room.GuestFile{}, err
	}
	return s.store.ChunkGuest(ctx, claims.Scope(), id, offset, data)
}

// One chunk of a file a reply of the seat shared, from the offset given
func (s *Seats) Read(ctx context.Context, cfg *config.Config, token, id string, offset int64) ([]byte, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayStatus)
	if err != nil {
		return nil, err
	}
	_, data, err := s.store.ReadGuest(ctx, claims.Scope(), id, offset)
	return data, err
}

// What a run of a reply for a room elsewhere is started as among the runs of its profile
func origin(scope, task string, generation int64) string {
	return "guest/" + scope[:24] + "/" + task + "/" + strconv.FormatInt(generation, 10)
}

// Starts the reply the dispatch asks of the profile, as a run of the profile in the hidden session it answers the room in, with the
// files the room handed it. The run as it stands, and whether the same try was asked before, which gives the run it started then. A
// dispatch made under another key than its try, for another seat than its grant, or under a policy or an offer of the profile that
// changed is refused, and so is one whose files did not all come
func (s *Seats) Dispatch(ctx context.Context, cfg *config.Config, token, key string, dispatch link.Dispatch) (room.GuestRun, bool, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayDispatch)
	if err != nil {
		return room.GuestRun{}, false, err
	}
	if err := dispatch.Check(claims); err != nil {
		return room.GuestRun{}, false, err
	}
	if key != dispatch.Key() {
		return room.GuestRun{}, false, errors.New("The reply was sent under another Idempotency-Key than its try, " + dispatch.Key() + ".")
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
	g := &guest{run: kept, settings: settings, session: session}
	request := runner.Request{Profile: claims.Profile, Source: room.Source, Origin: kept.Origin, Title: title, Session: session,
		Text: dispatch.Prompt + lines, Media: media, Instructions: dispatch.Instructions, Hidden: true,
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
	kept.Status = room.GuestRunning
	if err := s.store.TellGuest(ctx, kept); err != nil {
		log.Warn().Err(err).Str("room", kept.Room).Str("run", kept.Run).Msg("A reply for a room on another icebath could not be marked as running")
	}
	log.Info().Str("room", kept.Room).Str("member", kept.Member).Str("profile", kept.Profile).Str("run", kept.Run).
		Msg("A profile is answering in a room on another icebath")
	return kept, false, nil
}

// Takes back a run of a reply that never started, so the same try asked again starts it again
func (s *Seats) drop(ctx context.Context, run room.GuestRun) {
	if err := s.store.DropGuest(ctx, run.Run); err != nil {
		log.Warn().Err(err).Str("run", run.Run).Msg("A reply for a room on another icebath did not start and could not be rolled back")
	}
}

// The session the profile of the seat answers the room in, empty when it has none or the one it had is no longer a session of the
// profile made for a room: the next reply starts a session of its own, so a reply never runs in a session that is not the room's. A
// session that no longer carries the room's title, as after the room was renamed, takes the title again and is hidden. A title that could
// not be given is logged, and the reply runs in the session all the same, since the seat finds it by its runs and not by its title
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
			Msg("The session a profile answered a room on another icebath in is not a session made for a room, so its next reply starts a " +
				"session of its own")
		return ""
	}
	if _, err := sessions.Label(ctx, kept, held, title, room.Source); err != nil {
		log.Warn().Str("room", claims.Room).Str("member", claims.Member).Str("session", session).Err(err).
			Msg("The session a profile answers a room on another icebath in could not take the room's title")
	}
	return session
}

// Told each thing the session of a reply does: the session it goes on in and the approvals it waits on are kept, for the room that
// asked to read and answer
func (s *Seats) watched(g *guest, step runner.Step) {
	if !step.Prompted && step.Continued == "" {
		return
	}
	g.mu.Lock()
	if step.Prompted {
		g.prompts = slices.Clone(step.Approvals)
	}
	if step.Continued != "" {
		g.session = step.Continued
	}
	run := g.run
	run.Session = g.session
	run.Status = room.GuestRunning
	run.Approvals = asks(g.prompts)
	if len(g.prompts) > 0 {
		run.Status = room.GuestWaiting
	}
	g.mu.Unlock()
	if err := s.store.TellGuest(context.Background(), run); err != nil {
		log.Warn().Err(err).Str("run", run.Run).Msg("The wait state for a reply in a room on another icebath could not be recorded")
	}
}

// The approvals as the room that asked is told them: once and deny of those each takes, both where it names neither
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

// Notes how a reply for a room elsewhere ended: completed with its text and the files its MEDIA: tags share kept for the room to pull,
// failed with why, or cancelled as stopped, with why the host stopped it. The files it was handed go
func (s *Seats) ended(g *guest, reply runner.Reply, current string) {
	s.mu.Lock()
	delete(s.running, g.run.Run)
	s.mu.Unlock()
	s.conclude(context.Background(), g.run, g.settings, reply, cmp.Or(reply.Session, current, g.session))
}

// Ends the run of a reply by what came of it
func (s *Seats) conclude(ctx context.Context, run room.GuestRun, settings *config.Config, reply runner.Reply, session string) {
	run.Session, run.Approvals, run.Cause, run.Halt = session, nil, reply.Cause, reply.Halt
	switch {
	case reply.Stopped || reply.Halt != "":
		run.Status, run.Error = room.GuestCancelled, strs.Filled(reply.Failure, "The reply was stopped before it ended.")
	case strings.TrimSpace(reply.Failure) != "":
		run.Status, run.Error = room.GuestFailed, reply.Failure
	default:
		run.Status = room.GuestCompleted
		clean, shared, err := files.Gather(ctx, s.host, s.shells, settings, session, reply.Text)
		if err != nil {
			run.Status, run.Error = room.GuestFailed, "The reply's shared files could not be read: "+strs.Sentence(err.Error())
			break
		}
		staged, err := s.store.StageGuest(ctx, run.Scope, run.Run, shared)
		if err != nil {
			run.Status, run.Error = room.GuestFailed, "The reply's shared files could not be stored: "+strs.Sentence(err.Error())
			break
		}
		run.Output, run.Files = clean, staged
	}
	if err := files.Forget(settings, run.Scope, run.Run); err != nil {
		log.Warn().Err(err).Str("run", run.Run).Msg("Input files for a reply in a room on another icebath were not cleaned up")
	}
	if err := s.store.TellGuest(ctx, run); err != nil {
		log.Warn().Err(err).Str("run", run.Run).Msg("The outcome for a reply in a room on another icebath could not be recorded")
		return
	}
	log.Info().Str("room", run.Room).Str("member", run.Member).Str("run", run.Run).Str("came", run.Status).
		Msg("A reply for a room on another icebath finished")
}

// How the run of a reply of the seat stands: as this icebath follows it, otherwise found among the runs of its profile, otherwise, once its
// icebath went away before it ended, cut off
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
	_, followed := s.running[run.Run]
	s.mu.Unlock()
	if followed {
		return run, nil
	}
	for _, record := range s.host.Live(run.Profile) {
		if record.Source == room.Source && record.Origin == run.Origin {
			return run, nil
		}
	}
	for _, record := range s.host.Recent(run.Profile) {
		if record.Source == room.Source && record.Origin == run.Origin {
			// A run its icebath left cut off, which the keeper did not take up again, ends as cut, which the room's icebath reads as such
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

// The run of the try of the task of the seat, as Status tells it: what a room that lost the answer of its dispatch asks. ErrNoTask for a
// try this icebath never took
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

// Stops the run of a reply of the seat, saying why, wherever on this computer it goes on, and how it stands
func (s *Seats) Stop(ctx context.Context, cfg *config.Config, token, id, why string) (room.GuestRun, error) {
	claims, err := s.authorize(ctx, cfg, token, link.MayStop)
	if err != nil {
		return room.GuestRun{}, err
	}
	run, err := s.store.GuestRun(ctx, claims.Scope(), id)
	if err != nil || room.GuestOver(run.Status) {
		return run, err
	}
	s.host.CancelOf(run.Profile, room.Source, run.Origin, strs.Filled(strs.Full(why), "The room stopped the reply."))
	run.Status = room.GuestStopping
	if err := s.store.TellGuest(ctx, run); err != nil {
		return room.GuestRun{}, err
	}
	return s.store.GuestRun(ctx, claims.Scope(), id)
}

// Answers an approval a run of a reply of the seat waits on, in the session it asked in
func (s *Seats) Approve(ctx context.Context, cfg *config.Config, token, id, request, choice string) error {
	claims, err := s.authorize(ctx, cfg, token, link.MayApprove)
	if err != nil {
		return err
	}
	if choice != approvals.Once && choice != approvals.Deny {
		return errors.New("A room answers an approval with once or deny.")
	}
	run, err := s.store.GuestRun(ctx, claims.Scope(), id)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(run.Approvals, func(ask room.GuestAsk) bool { return ask.ID == request }) {
		return room.ErrNoAsk
	}
	session := run.Session
	s.mu.Lock()
	if g := s.running[run.Run]; g != nil {
		g.mu.Lock()
		session = cmp.Or(g.session, session)
		g.mu.Unlock()
	}
	s.mu.Unlock()
	if session == "" || s.gate.Resolve(session, approvals.Answer{ID: request, Choice: choice}) == 0 {
		return room.ErrNoAsk
	}
	return nil
}
