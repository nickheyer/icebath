package notify

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/mediacache"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Deliveries to a follow that fail in a row before it is dropped, how long a note waits for a reply running in its session to end, and
// the most bytes of a file a chat is sent from the media cache
const (
	failures  = 12
	noteWait  = 10 * time.Second
	sendLimit = 50 << 20
)

// Who kept the copies of the files a handoff names as attachments of its task, by the kind of event of the handoff: the tools a worker
// completes its task and asks for review with
var keepers = map[string]string{board.EventCompleted: "kanban_complete", board.EventReview: "kanban_request_review"}

// A session a follow names that is of another profile than the follow's, which the follow never tells
var errForeign = errors.New("The follow's session belongs to another profile, so it is not notified.")

// Tells the follow what became of its task since it last heard: a ping for each event, for a follow that is pinged, then a wake of the
// session the follow's place talks in, for one that wakes it. The events are taken for the follow first, so no other icebath tells them
// too. When a delivery fails they go back to it to be told again, the pings told already left out, and a follow whose deliveries keep
// failing is dropped. A follow of an archived task goes once it was told
func (n *Notifier) deliver(ctx context.Context, store *board.Store, sub board.Subscription) {
	events, err := store.Take(ctx, sub, kinds)
	if err != nil {
		log.Warn().Str("board", store.Slug()).Str("task", sub.Task).Err(err).Msg("A followed task's updates could not be claimed")
		return
	}
	if len(events) == 0 {
		return
	}
	task, err := store.Task(ctx, sub.Task)
	if err != nil {
		// A task deleted meanwhile took its follow with it
		if !errors.Is(err, board.ErrNoTask) {
			log.Warn().Str("board", store.Slug()).Str("task", sub.Task).Err(err).Msg("A followed task could not be read")
			n.handBack(ctx, store, sub)
		}
		return
	}
	cfg := n.boards.Settings(sub.Profile)
	pinged := false
	if sub.Mode != board.ModeWake {
		// A chat whose app keeps the warnings of the agent out is told of no trouble, only of what was decided
		quiet := sub.Place != board.PlaceSession && gatewayconfig.ShownOn(cfg, sub.Place, gatewayconfig.LeafQuietWarnings, false)
		// A session that is woken hears of what its wake tells from the wake alone, rather than twice in a row
		woken := sub.Place == board.PlaceSession && sub.Mode == board.ModeBoth
		for _, event := range events {
			said, ok := ping(store.Slug(), task, event)
			if !ok || event.ID <= sub.Pinged || quiet && trouble(event) || woken && slices.Contains(wakes, event.Kind) {
				continue
			}
			if err := n.say(ctx, cfg, sub, said.line+n.media(ctx, cfg, store, sub, task, event)); err != nil {
				n.failed(ctx, store, sub, err)
				return
			}
			// What reached the place is noted even as icebath stops, so it is never told twice
			if err := store.Pinged(context.WithoutCancel(ctx), sub, event.ID); err != nil {
				n.failed(ctx, store, sub, err)
				return
			}
			pinged = true
		}
	}
	if sub.Mode != board.ModeNotify {
		if words := wake(store.Slug(), task, events); words != "" {
			woke, err := n.rouse(ctx, cfg, store, sub, task, words)
			switch {
			case err != nil:
				n.failed(ctx, store, sub, err)
				return
			case woke != "":
				log.Info().Str("board", store.Slug()).Str("task", task.ID).Str("session", woke).Str("profile", sub.Profile).
					Msg("Woke the session that follows a task")
			}
		}
	}
	done := context.WithoutCancel(ctx)
	// Deliveries that failed before count no more once one went
	if !pinged && sub.Failures > 0 {
		if err := store.Pinged(done, sub, sub.Pinged); err != nil {
			log.Debug().Str("board", store.Slug()).Str("task", sub.Task).Err(err).
				Msg("A follow's failed delivery count could not be reset")
		}
	}
	if task.Status == board.Archived {
		if _, err := store.Unsubscribe(done, sub.Task, sub.Place, sub.Chat, sub.Thread); err != nil {
			log.Debug().Str("board", store.Slug()).Str("task", sub.Task).Err(err).Msg("An archived task's follow could not be dropped")
		}
	}
}

// Posts the line where the follow is: a message in the chat of the chat app, or a note for a follow of a session in the newest
// continuation of that session, where a compression went on with it, which waits a little for a reply running there to end and is
// ErrBusy when it did not
func (n *Notifier) say(ctx context.Context, cfg *config.Config, sub board.Subscription, line string) error {
	if sub.Place != board.PlaceSession {
		_, err := n.chats.Say(ctx, sub.Profile, sub.Place, gateway.Chat{ID: sub.Chat, Kind: sub.Kind, Thread: sub.Thread, Scope: sub.Scope},
			line)
		return err
	}
	kept, err := n.host.Store(cfg)
	if err != nil {
		return err
	}
	tip, err := kept.Tip(ctx, sub.Chat)
	if err != nil {
		return err
	}
	found, err := kept.Get(ctx, tip)
	switch {
	case err != nil:
		return err
	case found.GetProfile() != sub.Profile:
		return errForeign
	}
	if driver, ok := n.host.Driver(); ok && !driver.Idle(tip) {
		return runner.ErrBusy
	}
	waiting, cancel := context.WithTimeout(ctx, noteWait)
	defer cancel()
	err = n.host.Note(waiting, tip, line)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return runner.ErrBusy
	}
	return err
}

// Starts a run of the words of a wake in the session the follow's place talks in, as its profile. The session woken, empty when there is
// none to wake. ErrBusy when a reply runs there
func (n *Notifier) rouse(ctx context.Context, cfg *config.Config, store *board.Store, sub board.Subscription, task board.Task,
	words string) (string, error) {
	session, err := n.woken(ctx, cfg, sub, task)
	if err != nil || session == "" {
		return "", err
	}
	first, _, _ := strings.Cut(words, "\n")
	_, err = n.host.Dispatch(ctx, runner.Request{Profile: sub.Profile, Source: board.Source, Origin: "wake/" + store.Slug() + "/" + task.ID,
		Title: "Task board", Session: session, Text: words, Display: "[board] " + strings.TrimPrefix(first, "[kanban] "), WhenIdle: true}, nil)
	if err != nil {
		return "", err
	}
	return session, nil
}

// woken returns the session that a follow's wake goes to: always a session on the follow's profile, and its newest continuation after
// compression. A session follow wakes that session. A chat follow wakes the chat's current session, which posts its reply in the chat:
// first the user's own session when the chat has a session per user, otherwise the task's source session while it still belongs to the
// chat. It returns an empty string when no session matches, so a wake never goes to another profile's session or another chat's session
func (n *Notifier) woken(ctx context.Context, cfg *config.Config, sub board.Subscription, task board.Task) (string, error) {
	kept, err := n.host.Store(cfg)
	if err != nil {
		return "", err
	}
	// The newest continuation of the session, when it is one of the follow's profile and, for a follow of a chat, talks in that chat
	own := func(id string) (string, error) {
		if id == "" {
			return "", nil
		}
		tip, err := kept.Tip(ctx, id)
		if err != nil {
			return "", err
		}
		found, err := kept.Get(ctx, tip)
		switch {
		case errors.Is(err, sessions.ErrNotFound):
			return "", nil
		case err != nil:
			return "", err
		case found.GetProfile() != sub.Profile:
			return "", nil
		case sub.Place != board.PlaceSession && (sessions.Surface(found) != sub.Place || found.GetPeer().GetChatId() != sub.Chat ||
			found.GetPeer().GetThreadId() != sub.Thread):
			return "", nil
		}
		return tip, nil
	}
	if sub.Place == board.PlaceSession {
		return own(sub.Chat)
	}
	// The chat's newest session as narrowly as the follow names the chat first: the user's own, then any of the chat of its kind, then any
	// of the chat, as a follow made by naming a chat may hold no person and no kind of its own
	for _, narrow := range slices.Compact([]struct{ person, kind string }{{sub.Person, sub.Kind}, {"", sub.Kind}, {"", ""}}) {
		current, err := kept.PeerSession(ctx, sub.Place, &sessionsv1.Peer{ChatId: sub.Chat, ThreadId: sub.Thread, ChatType: narrow.kind,
			UserId: narrow.person})
		if err != nil {
			return "", err
		}
		if session, err := own(current); err != nil || session != "" {
			return session, err
		}
	}
	return own(task.Session)
}

// Hands the events taken back to the follow uncounted, to be told at the next look, even as icebath stops
func (n *Notifier) handBack(ctx context.Context, store *board.Store, sub board.Subscription) {
	if _, err := store.Rewind(context.WithoutCancel(ctx), sub, sub.Seen, 0); err != nil {
		log.Warn().Str("board", store.Slug()).Str("task", sub.Task).Err(err).Msg("A followed task's updates could not be requeued")
	}
}

// Hands the events taken back to the follow after a delivery failed. Nothing counts when icebath stops, the session is busy with a reply
// or the chat app went away meanwhile. Any other failure counts, and a follow whose deliveries failed too often in a row is dropped, as
// is one whose place refused it for good, such as a chat that is gone, a session deleted or one of another profile, at once
func (n *Notifier) failed(ctx context.Context, store *board.Store, sub board.Subscription, cause error) {
	if ctx.Err() != nil || errors.Is(cause, runner.ErrBusy) || errors.Is(cause, runner.ErrStopping) || errors.Is(cause, gateway.ErrOffline) ||
		!n.reached(sub) {
		log.Debug().Str("board", store.Slug()).Str("task", sub.Task).Str("place", sub.Place).Err(cause).
			Msg("A delivery to a follow did not go now and goes again")
		n.handBack(ctx, store, sub)
		return
	}
	most, refused := failures, false
	if _, ok := errors.AsType[*gateway.Refusal](cause); ok || errors.Is(cause, sessions.ErrNotFound) || errors.Is(cause, errForeign) {
		most, refused = 1, true
	}
	dropped, err := store.Rewind(context.WithoutCancel(ctx), sub, sub.Seen, most)
	switch {
	case err != nil:
		log.Warn().Str("board", store.Slug()).Str("task", sub.Task).Err(err).AnErr("failure", cause).
			Msg("A followed task's updates could not be requeued after a failed delivery")
	case dropped && refused:
		log.Warn().Str("board", store.Slug()).Str("task", sub.Task).Str("place", sub.Place).Str("chat", sub.Chat).Err(cause).
			Msg("Dropped a follow whose place refused it for good")
	case dropped:
		log.Warn().Str("board", store.Slug()).Str("task", sub.Task).Str("place", sub.Place).Str("chat", sub.Chat).
			Int("failures", sub.Failures+1).Err(cause).Msg("Dropped a follow whose deliveries failed too often in a row")
	default:
		log.Debug().Str("board", store.Slug()).Str("task", sub.Task).Str("place", sub.Place).Int("failures", sub.Failures+1).Err(cause).
			Msg("A delivery to a follow failed and goes again")
	}
}

// MEDIA lines of the files the handoff of the event brought, nothing for an event of no handoff. A chat is sent each file from a copy in
// the media cache of the follow's profile, which its apps send from whether the profile's commands run on this computer or in a sandbox,
// and none the profile's guards keep from being read. A session is told where each file is
func (n *Notifier) media(ctx context.Context, cfg *config.Config, store *board.Store, sub board.Subscription, task board.Task,
	event board.Event) string {
	if _, ok := keepers[event.Kind]; !ok {
		return ""
	}
	var lines strings.Builder
	told := map[string]bool{}
	for _, f := range n.files(ctx, store, task, event) {
		path := f.path
		if sub.Place != board.PlaceSession {
			if refusal := n.host.Unreadable(cfg, path); refusal != "" {
				log.Info().Str("board", store.Slug()).Str("task", task.ID).Str("path", path).Str("refusal", refusal).
					Msg("The profile's guards block a task's handoff file for the following chat")
				continue
			}
			path = cached(cfg, f)
		}
		if !told[path] {
			told[path] = true
			lines.WriteString("\nMEDIA: " + tagged(path))
		}
	}
	return lines.String()
}

// Copy of the file in the media cache of the profile of the settings, under the name it goes by, which a chat of the profile is sent
// from. The file itself when no copy could be kept, such as one larger than a chat is sent
func cached(cfg *config.Config, f file) string {
	body, err := os.Open(f.path)
	if err != nil {
		return f.path
	}
	defer body.Close()
	kept, err := mediacache.Keep(cfg, mediacache.Source{Name: f.name}, body, sendLimit)
	if err != nil {
		log.Debug().Str("path", f.path).Err(err).
			Msg("A task's handoff file was not stored in the media cache, so it is sent to the chat from its original path")
		return f.path
	}
	return kept.Path
}

// One file a handoff brought: where it is, and the name it goes by
type file struct {
	path, name string
}

// Files of this computer the handoff of the event brought, each once by its path and once by its name: the artifacts it names, one named
// by a relative path read in the task's folder. The copies the board kept of them as attachments of the task, which last once the task's
// folder went, a copy kept under a numbered name, such as notes (2).md, going by the name of what it copies. Then the files its words
// name, as a user writes a path in a sentence
func (n *Notifier) files(ctx context.Context, store *board.Store, task board.Task, event board.Event) []file {
	kept := n.copies(ctx, store, task, event)
	// Name of each kept copy by its path, which an artifact the board swapped for its copy names it by
	called := map[string]string{}
	for _, attachment := range kept {
		called[filepath.Clean(attachment.Path)] = unnumbered(attachment.Name)
	}
	var candidates []file
	listed, _ := event.Payload["artifacts"].([]any)
	for _, item := range listed {
		path, _ := item.(string)
		if path = fsx.ExpandHome(strings.TrimSpace(path)); path == "" {
			continue
		}
		if !filepath.IsAbs(path) && task.Workspace.Path != "" {
			path = filepath.Join(fsx.ExpandHome(task.Workspace.Path), path)
		}
		path = filepath.Clean(path)
		candidates = append(candidates, file{path: path, name: cmp.Or(called[path], filepath.Base(path))})
	}
	for _, attachment := range kept {
		candidates = append(candidates, file{path: filepath.Clean(attachment.Path), name: unnumbered(attachment.Name)})
	}
	for _, path := range fsx.Mentioned(n.words(ctx, store, task, event), sendable...) {
		candidates = append(candidates, file{path: path, name: filepath.Base(path)})
	}
	var out []file
	paths, names := map[string]bool{}, map[string]bool{}
	for _, c := range candidates {
		if !filepath.IsAbs(c.path) || paths[c.path] || names[c.name] || !fsx.IsFile(c.path) {
			continue
		}
		paths[c.path], names[c.name] = true, true
		out = append(out, c)
	}
	return out
}

// Attachments the handoff of the event kept copies of its files in: those its tool kept after the handoff before it and before this one,
// as the attached events of the task tell
func (n *Notifier) copies(ctx context.Context, store *board.Store, task board.Task, event board.Event) []board.Attachment {
	by := keepers[event.Kind]
	events, _, err := store.Events(ctx, board.EventQuery{Task: task.ID, Kinds: []string{board.EventAttached, board.EventCompleted,
		board.EventReview}})
	if err != nil {
		log.Debug().Str("board", store.Slug()).Str("task", task.ID).Err(err).Msg("A handoff's files could not be read")
		return nil
	}
	made := map[string]bool{}
	for _, earlier := range events {
		if earlier.ID >= event.ID {
			break
		}
		if earlier.Kind != board.EventAttached {
			clear(made)
			continue
		}
		if keeper, _ := earlier.Payload["by"].(string); keeper == by {
			name, _ := earlier.Payload["filename"].(string)
			made[name] = true
		}
	}
	if len(made) == 0 {
		return nil
	}
	kept, err := store.Attachments(ctx, task.ID)
	if err != nil {
		log.Debug().Str("board", store.Slug()).Str("task", task.ID).Err(err).Msg("A handoff's attachments could not be read")
		return nil
	}
	var out []board.Attachment
	for _, attachment := range kept {
		if attachment.By == by && made[attachment.Name] {
			out = append(out, attachment)
		}
	}
	return out
}

// Words of the handoff a user may name files in: the summary of the run it closed, whole, otherwise the start of it its event keeps, then
// the result of the task
func (n *Notifier) words(ctx context.Context, store *board.Store, task board.Task, event board.Event) string {
	summary := text(value(event.Payload, "summary"))
	if event.Run != 0 {
		if run, err := store.Run(ctx, event.Run); err == nil && run.Summary != "" {
			summary = run.Summary
		}
	}
	return summary + "\n" + task.Result
}

// Ends of the names of files that words may name for a chat to be sent
var sendable = strings.Fields("png jpg jpeg gif webp bmp tiff svg mp4 mov avi mkv webm 3gp mp3 m2a wav ogg opus m4a flac pdf docx doc " +
	"odt rtf txt md epub xlsx xls ods csv tsv json xml yaml yml kmz kml geojson gpx pptx ppt odp key zip tar gz tgz bz2 xz 7z rar apk ipa " +
	"html htm")

// The number the board puts before the first dot of a name an attachment already holds, as in notes (2).tar.gz
var numbered = regexp.MustCompile(`^([^.]*) \(\d+\)(\..*)?$`)

// Name of the file an attachment copies, the number the board gave its copy taken out
func unnumbered(name string) string {
	return numbered.ReplaceAllString(name, "$1$2")
}

// A path as a MEDIA: tag takes it: bare, or in the first of the quotes it holds none of when it holds a space
func tagged(path string) string {
	if !strings.ContainsAny(path, " \t") {
		return path
	}
	for _, mark := range []string{`"`, "'", "`"} {
		if !strings.Contains(path, mark) {
			return mark + path + mark
		}
	}
	return `"` + path + `"`
}
