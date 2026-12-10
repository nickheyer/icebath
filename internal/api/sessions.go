package api

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Session continuity headers and maximum character length.
const (
	sessionHeader = "X-Icebath-Session-Id"
	keyHeader     = "X-Icebath-Session-Key"
	headerLimit   = 256
)

// bindTries caps generation-binding retries on concurrent epoch or key conflicts.
const bindTries = 4

// said is a normalized role/text pair from a conversation transcript.
type said struct {
	role sessionsv1.Role
	text string
}

// named reads and validates a session or key header value.
func named(r *http.Request, header string) (string, error) {
	value := strings.TrimSpace(r.Header.Get(header))
	switch {
	case value == "":
		return "", nil
	case strings.ContainsAny(value, "\r\n\x00"), header == sessionHeader && (strings.ContainsAny(value, `/\`) || value == "." || value == ".."):
		return "", invalid("%s contains invalid characters.", header)
	case len([]rune(value)) > headerLimit:
		return "", invalid("%s exceeds the %d character limit.", header, headerLimit)
	}
	return value, nil
}

// derived computes a deterministic conversation key from system instructions and the first user message.
func derived(system, first string) string {
	sum := sha256.Sum256([]byte(system + "\x00" + first))
	return "chat:" + hex.EncodeToString(sum[:16])
}

// declaredKey hashes key into the profile-scoped conversation namespace without colons so generation suffixes cannot collide.
func declaredKey(cfg *config.Config, key string) string {
	sum := sha256.Sum256([]byte(key))
	return sessions.ChatKey(cfg.Profile(), Source, "conversation", hex.EncodeToString(sum[:16]))
}

// transcript returns visible user/assistant turns in the session, matching what clients send back in messages arrays.
func (a *API) transcript(ctx context.Context, store sessions.Store, session string) ([]said, error) {
	messages, err := store.Messages(ctx, session, sessions.Display)
	if err != nil {
		return nil, err
	}
	var out []said
	for _, message := range messages {
		// Compare against the original user text when a pre_llm_call hook rewrote the message.
		text := strings.TrimSpace(cmp.Or(message.GetWithheld(), message.GetText()))
		if message.GetRemoved() || message.GetDisplay() == "hidden" || text == "" {
			continue
		}
		switch message.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			out = append(out, said{message.GetRole(), text})
		case sessionsv1.Role_ROLE_ASSISTANT:
			if n := len(out); n > 0 && out[n-1].role == sessionsv1.Role_ROLE_ASSISTANT {
				out[n-1].text = text
			} else {
				out = append(out, said{message.GetRole(), text})
			}
		}
	}
	return out, nil
}

// same reports whether two conversation transcripts match turn-for-turn.
func same(x, y []said) bool {
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i].role != y[i].role || x[i].text != y[i].text {
			return false
		}
	}
	return true
}

// open creates an API session in the profile's default directory with optional initial history. Bound sessions use the route as session_key.
func (a *API) open(ctx context.Context, cfg *config.Config, store sessions.Store, who, title string, history []said, bound bool) (string, error) {
	dir, err := a.sessions.Folder(cfg)
	if err != nil {
		return "", err
	}
	made := &sessionsv1.Session{Profile: cfg.Profile(), Source: Source, Directory: dir}
	// Store the caller key as Peer.UserId for per-user session queries.
	if who != "" {
		made.Peer = &sessionsv1.Peer{UserId: who}
		if !bound {
			made.Peer.SessionKey = who
		}
	}
	messages := make([]*sessionsv1.Message, 0, len(history))
	for _, one := range history {
		messages = append(messages, &sessionsv1.Message{Role: one.role, Text: one.text})
	}
	session, err := store.Create(ctx, made, messages...)
	if err != nil {
		return "", err
	}
	if title = strings.TrimSpace(title); title != "" {
		if next, err := store.NextTitle(ctx, cfg.Profile(), title); err == nil {
			store.SetTitle(ctx, session.GetId(), next, sessions.TitleDerived)
		}
	}
	return session.GetId(), nil
}

// resolve looks up a profile session by ID or alias, returning 404 if missing or owned by another profile.
func (a *API) resolve(ctx context.Context, cfg *config.Config, store sessions.Store, ref string) (*sessionsv1.Session, error) {
	session, err := store.Resolve(ctx, cfg.Profile(), ref)
	if errors.Is(err, sessions.ErrNotFound) || err == nil && session.GetProfile() != cfg.Profile() {
		return nil, missing("session_not_found", "Session %s was not found.", ref)
	}
	return session, err
}

// generations holds the ordered generation numbers and bound session IDs for a declared conversation key.
type generations struct {
	held    map[int]string
	numbers []int
}

// declared loads all registered generations for base.
func declared(ctx context.Context, store sessions.Store, base string) (generations, error) {
	held, err := store.Bindings().DeclaredGenerations(ctx, base)
	if err != nil {
		return generations{}, err
	}
	return generations{held: held, numbers: slices.Sorted(maps.Keys(held))}, nil
}

// next returns the next monotonically increasing generation number, never reusing deleted gaps.
func (g generations) next() int {
	if len(g.numbers) == 0 {
		return 0
	}
	return g.numbers[len(g.numbers)-1] + 1
}

// leads resolves bound generations to active tip session IDs within cfg.Profile().
func (a *API) leads(ctx context.Context, cfg *config.Config, store sessions.Store, g generations) ([]string, error) {
	var out []string
	for _, n := range g.numbers {
		session, err := store.Resolve(ctx, cfg.Profile(), g.held[n])
		switch {
		case errors.Is(err, sessions.ErrNotFound):
		case err != nil:
			return nil, err
		case session.GetProfile() == cfg.Profile():
			out = append(out, session.GetId())
		}
	}
	return out, nil
}

// conversing resolves or creates a session for key. For full-history matching, it reuses an existing generation matching history;
// otherwise it binds a new generation.
func (a *API) conversing(ctx context.Context, cfg *config.Config, store sessions.Store, key, who, title string, history []said,
	whole bool) (string, error) {
	base := declaredKey(cfg, key)
	for tries := 1; ; tries++ {
		g, err := declared(ctx, store, base)
		if err != nil {
			return "", err
		}
		led, err := a.leads(ctx, cfg, store, g)
		if err != nil {
			return "", err
		}
		if !whole && len(led) > 0 {
			return led[len(led)-1], nil
		}
		opened := history
		if whole {
			for _, session := range led {
				holds, err := a.transcript(ctx, store, session)
				if err != nil {
					return "", err
				}
				if same(holds, history) {
					return session, nil
				}
			}
		} else {
			opened = nil
		}
		session, err := a.open(ctx, cfg, store, who, title, opened, true)
		if err != nil {
			return "", err
		}
		err = a.bind(ctx, cfg, store, session, authority.GenerationRequest(base, g.next()), who)
		if err == nil {
			return session, nil
		}
		// Clean up the newly opened session and retry if another request won the generation race.
		if dropped := a.drop(ctx, store, session); dropped != nil {
			return "", errors.Join(err, dropped)
		}
		if !taken(err) || tries >= bindTries {
			return "", err
		}
	}
}

// retold creates a session seeded with explicit history and binds it as the latest generation of key.
func (a *API) retold(ctx context.Context, cfg *config.Config, store sessions.Store, key, who, title string, history []said) (string, error) {
	session, err := a.open(ctx, cfg, store, who, title, history, true)
	if err != nil {
		return "", err
	}
	base := declaredKey(cfg, key)
	for tries := 1; ; tries++ {
		g, err := declared(ctx, store, base)
		if err == nil {
			err = a.bind(ctx, cfg, store, session, authority.GenerationRequest(base, g.next()), who)
		}
		if err == nil {
			return session, nil
		}
		// Retry on generation conflict with the next number; delete the orphaned session on fatal errors.
		if !taken(err) || tries >= bindTries {
			return "", errors.Join(err, a.drop(ctx, store, session))
		}
	}
}

// bind atomically binds an API session to its route and declared generation, retrying on stale process epochs.
func (a *API) bind(ctx context.Context, cfg *config.Config, store sessions.Store, session, declared, who string) error {
	route := sessions.ChatKey(cfg.Profile(), Source, "dm", session)
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	origin := map[string]any{"platform": Source, "chat_id": session, "chat_type": "dm", "user_id": who, "profile": cfg.Profile()}
	entry := map[string]any{"session_key": route, "session_id": session, "created_at": stamp, "updated_at": stamp, "origin": origin,
		"platform": Source}
	binding := authority.NewAPIBinding{Session: session, Route: route, Source: authority.APISource, Declared: declared, Origin: origin,
		Entry: entry, Receipt: map[string]any{"profile_id": cfg.Profile(), "session_id": session, "route": route, "entry": entry,
			"declared_key": declared, "storage_source": authority.APISource}, Started: time.Now()}
	for tries := 1; ; tries++ {
		epoch, err := epochOf(ctx, store.Epochs())
		if err != nil {
			return err
		}
		err = store.Bindings().BindAPI(ctx, epoch, binding, nil, "")
		if err == nil || tries >= bindTries || !errors.Is(err, fault.ErrStaleEpoch) {
			return err
		}
	}
}

// epochOf returns the process's active epoch, or begins a new one.
func epochOf(ctx context.Context, epochs authority.Epochs) (authority.Epoch, error) {
	epoch, ok, err := epochs.CurrentEpoch(ctx)
	if err != nil || ok {
		return epoch, err
	}
	return epochs.BeginEpoch(ctx, Source)
}

// taken reports whether err is a declared_key admission conflict.
func taken(err error) bool {
	refusal, refused := fault.Refused(err)
	return refused && refusal.Reason == fault.ReasonAdmissionConflict && refusal.Field == "declared_key"
}

// drop deletes a newly opened session after a failed bind or model lock, ignoring already-deleted sessions.
func (a *API) drop(ctx context.Context, store sessions.Store, session string) error {
	ctx = context.WithoutCancel(ctx)
	opened, err := store.Get(ctx, session)
	if errors.Is(err, sessions.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = a.writer(ctx).Delete(ctx, store, opened, &sessionsv1.DeleteRequest{Id: session, Profile: opened.GetProfile()})
	if errors.Is(err, sessions.ErrNotFound) {
		return nil
	}
	return err
}
