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
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/mediacache"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Delivery retry limit before dropping a subscription, session note wait timeout, and media cache size cap.
const (
	failures  = 12
	noteWait  = 10 * time.Second
	sendLimit = 50 << 20
)

// handoffTool returns the handoff tool recorded as the attachment uploader for a handoff event kind. Its flag is false when kind is not
// a handoff.
func handoffTool(kind string) (string, bool) {
	switch kind {
	case board.EventCompleted:
		return "kanban_complete", true
	case board.EventReview:
		return "kanban_request_review", true
	}
	return "", false
}

// Returned when a subscription targets a session belonging to a different profile.
var errForeign = errors.New("The subscription's session belongs to another profile, so it cannot be notified.")

// deliver claims new events for sub, sends chat pings and session wakes, updates cursors, and drops failed or archived subscriptions.
func (n *Notifier) deliver(ctx context.Context, store *board.Store, sub board.Subscription) {
	events, err := store.Take(ctx, sub, kinds)
	if err != nil {
		log.Warn().Str("board", store.Slug()).Str("task", sub.Task).Err(err).Msg("Failed to claim updates for task subscription")
		return
	}
	if len(events) == 0 {
		return
	}
	task, err := store.Task(ctx, sub.Task)
	if err != nil {
		// Deleted tasks remove their subscriptions automatically.
		if !errors.Is(err, board.ErrNoTask) {
			log.Warn().Str("board", store.Slug()).Str("task", sub.Task).Err(err).Msg("Failed to read subscribed task")
			n.handBack(ctx, store, sub)
		}
		return
	}
	cfg := n.boards.Settings(sub.Profile)
	pinged := false
	if sub.Mode != board.ModeWake {
		// Suppress transient failure pings on chats configured for quiet warnings.
		quiet := sub.Place != board.PlaceSession && gatewayconfig.ShownOn(cfg, sub.Place, gatewayconfig.LeafQuietWarnings, false)
		// Avoid duplicate notifications in sessions that receive wake prompts for the same events.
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
			// Persist delivered ping cursors even during shutdown to prevent duplicates.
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
					Msg("Woke subscribed session for task")
			}
		}
	}
	done := context.WithoutCancel(ctx)
	// Reset failure counter once delivery succeeds.
	if !pinged && sub.Failures > 0 {
		if err := store.Pinged(done, sub, sub.Pinged); err != nil {
			log.Debug().Str("board", store.Slug()).Str("task", sub.Task).Err(err).
				Msg("Failed to reset subscription delivery failure count")
		}
	}
	if task.Status == board.Archived {
		if _, err := store.Unsubscribe(done, sub.Task, sub.Place, sub.Chat, sub.Thread); err != nil {
			log.Debug().Str("board", store.Slug()).Str("task", sub.Task).Err(err).Msg("Failed to unsubscribe archived task")
		}
	}
}

// say sends a notification line to a gateway chat or injects a note into the latest continuation of a subscribed session.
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

// senderHeld defers a wake while its chat sender lacks permission to write in the target chat, retrying once allowed.
type senderHeld struct{ why string }

func (e *senderHeld) Error() string { return e.why }

// rouse dispatches a wake turn in the target session for the subscription and returns that session ID, or empty if none matches.
func (n *Notifier) rouse(ctx context.Context, cfg *config.Config, store *board.Store, sub board.Subscription, task board.Task,
	words string) (string, error) {
	session, err := n.woken(ctx, cfg, sub, task)
	if err != nil || session == "" {
		return "", err
	}
	first, _, _ := strings.Cut(words, "\n")
	// Run the wake under the subscriber's or task author's chat identity (never locally) and defer if they lack chat access.
	by := cmp.Or(sub.By, task.By)
	if why := n.host.Refuses(ctx, cfg, session, by); why != "" {
		return "", &senderHeld{why: why}
	}
	_, err = n.host.Dispatch(ctx, runner.Request{Profile: sub.Profile, Source: board.Source, Origin: "wake/" + store.Slug() + "/" + task.ID,
		Title: "Task board", Session: session, Text: words, Display: "[board] " + strings.TrimPrefix(first, "[kanban] "),
		Author: by, WhenIdle: true}, nil)
	if err != nil {
		return "", err
	}
	return session, nil
}

// woken resolves the newest continuation of the subscription's session belonging to sub.Profile and matching the subscribed chat.
func (n *Notifier) woken(ctx context.Context, cfg *config.Config, sub board.Subscription, task board.Task) (string, error) {
	kept, err := n.host.Store(cfg)
	if err != nil {
		return "", err
	}
	// Resolve the latest continuation only if it matches the subscription's profile and chat peer.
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
	// Match the most specific peer first: user + chat type, then chat type, then any session in the chat.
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

// handBack rewinds claimed events without incrementing the failure counter.
func (n *Notifier) handBack(ctx context.Context, store *board.Store, sub board.Subscription) {
	if _, err := store.Rewind(context.WithoutCancel(ctx), sub, sub.Seen, 0); err != nil {
		log.Warn().Str("board", store.Slug()).Str("task", sub.Task).Err(err).Msg("Failed to requeue subscription updates")
	}
}

// failed rewinds undelivered events, incrementing failure counts for real delivery errors and dropping permanently refused or failing targets.
func (n *Notifier) failed(ctx context.Context, store *board.Store, sub board.Subscription, cause error) {
	_, held := errors.AsType[*senderHeld](cause)
	if ctx.Err() != nil || held || errors.Is(cause, runner.ErrBusy) || errors.Is(cause, runner.ErrStopping) ||
		errors.Is(cause, gateway.ErrOffline) || !n.reached(sub) {
		log.Debug().Str("board", store.Slug()).Str("task", sub.Task).Str("place", sub.Place).Err(cause).
			Msg("Deferred subscription delivery, requeuing updates")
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
			Msg("Failed to requeue updates after delivery error")
	case dropped && refused:
		log.Warn().Str("board", store.Slug()).Str("task", sub.Task).Str("place", sub.Place).Str("chat", sub.Chat).Err(cause).
			Msg("Dropped subscription after permanent target refusal")
	case dropped:
		log.Warn().Str("board", store.Slug()).Str("task", sub.Task).Str("place", sub.Place).Str("chat", sub.Chat).
			Int("failures", sub.Failures+1).Err(cause).Msg("Dropped subscription after repeated delivery failures")
	default:
		log.Debug().Str("board", store.Slug()).Str("task", sub.Task).Str("place", sub.Place).Int("failures", sub.Failures+1).Err(cause).
			Msg("Subscription delivery failed, retrying")
	}
}

// media formats MEDIA lines for handoff artifacts, caching files in the profile media cache for chat deliveries while honoring file guards.
func (n *Notifier) media(ctx context.Context, cfg *config.Config, store *board.Store, sub board.Subscription, task board.Task,
	event board.Event) string {
	if _, ok := handoffTool(event.Kind); !ok {
		return ""
	}
	var lines strings.Builder
	told := map[string]bool{}
	for _, f := range n.files(ctx, store, task, event) {
		path := f.path
		if sub.Place != board.PlaceSession {
			if refusal := n.host.Unreadable(cfg, path); refusal != "" {
				log.Info().Str("board", store.Slug()).Str("task", task.ID).Str("path", path).Str("refusal", refusal).
					Msg("Skipped handoff attachment blocked by profile file guards")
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

// cached stores a copy of file f in the profile's media cache, falling back to f.path on error or size overflow.
func cached(cfg *config.Config, f file) string {
	body, err := os.Open(f.path)
	if err != nil {
		return f.path
	}
	defer body.Close()
	kept, err := mediacache.Keep(cfg, mediacache.Source{Name: f.name}, body, sendLimit)
	if err != nil {
		log.Debug().Str("path", f.path).Err(err).
			Msg("Failed to copy handoff file to media cache, sending original path")
		return f.path
	}
	return kept.Path
}

// file pairs a local file path with its display filename.
type file struct {
	path, name string
}

// files collects deduplicated local handoff files from declared artifacts, stored task attachments, and paths mentioned in text.
func (n *Notifier) files(ctx context.Context, store *board.Store, task board.Task, event board.Event) []file {
	kept := n.copies(ctx, store, task, event)
	// Map stored attachment paths back to their unnumbered original filenames.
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

// copies returns task attachments created during the handoff window preceding event.
func (n *Notifier) copies(ctx context.Context, store *board.Store, task board.Task, event board.Event) []board.Attachment {
	by, _ := handoffTool(event.Kind)
	events, _, err := store.Events(ctx, board.EventQuery{Task: task.ID, Kinds: []string{board.EventAttached, board.EventCompleted,
		board.EventReview}})
	if err != nil {
		log.Debug().Str("board", store.Slug()).Str("task", task.ID).Err(err).Msg("Failed to read handoff events")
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
		log.Debug().Str("board", store.Slug()).Str("task", task.ID).Err(err).Msg("Failed to read handoff attachments")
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

// words returns the full run summary (falling back to the event payload summary) and task result text for path scanning.
func (n *Notifier) words(ctx context.Context, store *board.Store, task board.Task, event board.Event) string {
	summary := text(value(event.Payload, "summary"))
	if event.Run != 0 {
		if run, err := store.Run(ctx, event.Run); err == nil && run.Summary != "" {
			summary = run.Summary
		}
	}
	return summary + "\n" + task.Result
}

// File extensions eligible for attachment extraction from handoff prose.
var sendable = []string{"png", "jpg", "jpeg", "gif", "webp", "bmp", "tiff", "svg", "mp4", "mov", "avi", "mkv", "webm", "3gp", "mp3", "m2a",
	"wav", "ogg", "opus", "m4a", "flac", "pdf", "docx", "doc", "odt", "rtf", "txt", "md", "epub", "xlsx", "xls", "ods", "csv", "tsv", "json",
	"xml", "yaml", "yml", "kmz", "kml", "geojson", "gpx", "pptx", "ppt", "odp", "key", "zip", "tar", "gz", "tgz", "bz2", "xz", "7z", "rar",
	"apk", "ipa", "html", "htm"}

// Matches collision suffixes added to stored attachment filenames (e.g., notes (2).tar.gz).
var numbered = lazyRegexp(`^([^.]*) \(\d+\)(\..*)?$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// unnumbered strips a collision suffix from a stored attachment filename.
func unnumbered(name string) string {
	return numbered().ReplaceAllString(name, "$1$2")
}

// tagged formats a path for a MEDIA: line, quoting it if it contains whitespace.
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
