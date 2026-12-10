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

// Headers a program names the session of its conversation and the key of its conversation with, and the longest either may be
const (
	sessionHeader = "X-Icebath-Session-Id"
	keyHeader     = "X-Icebath-Session-Key"
	headerLimit   = 256
)

// bindTries caps the binds of one session the API opened: an epoch that another begin of this process retired after it was read costs
// one more, and so does a generation of the conversation that another request bound first
const bindTries = 4

// One message of a conversation as a program tells it: who wrote it and what it said
type said struct {
	role sessionsv1.Role
	text string
}

// The value of a header that names a session or the key of a conversation, refused when it holds what no such name may or is longer than
// either may be
func named(r *http.Request, header string) (string, error) {
	value := strings.TrimSpace(r.Header.Get(header))
	switch {
	case value == "":
		return "", nil
	case strings.ContainsAny(value, "\r\n\x00"), header == sessionHeader && (strings.ContainsAny(value, `/\`) || value == "." || value == ".."):
		return "", invalid("%s has an invalid character. Send a plain word.", header)
	case len([]rune(value)) > headerLimit:
		return "", invalid("%s is over the %d character limit.", header, headerLimit)
	}
	return value, nil
}

// Key of the conversation a request with no session of its own belongs to: the same for every request that starts as it does, so a
// conversation a program sends again with one more message goes on where it was
func derived(system, first string) string {
	sum := sha256.Sum256([]byte(system + "\x00" + first))
	return "chat:" + hex.EncodeToString(sum[:16])
}

// declaredKey returns the key the store registers a conversation of the profile under, the base of its generations: a digest of the
// conversation's own key in the chat namespace of the profile. One store serves every profile, a profile that moves takes its keys
// along with its chats, and a digest holds no colon, so no base reads as a later generation of another (authority.GenerationRequest)
func declaredKey(cfg *config.Config, key string) string {
	sum := sha256.Sum256([]byte(key))
	return sessions.ChatKey(cfg.Profile(), Source, "conversation", hex.EncodeToString(sum[:16]))
}

// The messages a person and the agent wrote in the session, as a program would tell them: each message of the user, and after it the
// last thing the agent wrote before the user wrote again
func (a *API) transcript(ctx context.Context, store sessions.Store, session string) ([]said, error) {
	messages, err := store.Messages(ctx, session, sessions.Display)
	if err != nil {
		return nil, err
	}
	var out []said
	for _, message := range messages {
		// A message a pre_llm_call hook withheld is compared by what the user typed, which is what the program tells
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

// Whether two tellings of a conversation say the same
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

// open creates an API session in the profile's default session folder and stores the conversation so far in it. A session the API binds
// to a route takes the route as its session key when it is bound, so only one left unbound takes the key a program sends for whom it
// talks as its session key.
func (a *API) open(ctx context.Context, cfg *config.Config, store sessions.Store, who, title string, history []said, bound bool) (string, error) {
	dir, err := a.sessions.Folder(cfg)
	if err != nil {
		return "", err
	}
	made := &sessionsv1.Session{Profile: cfg.Profile(), Source: Source, Directory: dir}
	// The key a program sends for whom it talks is who the session is with, which the sessions of one person are found by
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

// The session of the profile a program names, followed to where a compression continued it. Not found for one of another profile
func (a *API) resolve(ctx context.Context, cfg *config.Config, store sessions.Store, ref string) (*sessionsv1.Session, error) {
	session, err := store.Resolve(ctx, cfg.Profile(), ref)
	if errors.Is(err, sessions.ErrNotFound) || err == nil && session.GetProfile() != cfg.Profile() {
		return nil, missing("session_not_found", "There is no session %s.", ref)
	}
	return session, err
}

// The generations the store holds of one declared conversation key: the session each was bound with, by its number, and the numbers in
// order
type generations struct {
	held    map[int]string
	numbers []int
}

// Reads the generations of the declared conversation key base
func declared(ctx context.Context, store sessions.Store, base string) (generations, error) {
	held, err := store.Bindings().DeclaredGenerations(ctx, base)
	if err != nil {
		return generations{}, err
	}
	return generations{held: held, numbers: slices.Sorted(maps.Keys(held))}, nil
}

// The number the next generation of the key takes: one past the last the store holds, so a gap a delete left below it is never filled
// and the last generation is always the one bound last
func (g generations) next() int {
	if len(g.numbers) == 0 {
		return 0
	}
	return g.numbers[len(g.numbers)-1] + 1
}

// The sessions of the profile the generations lead to, in the order of their numbers, each followed to where a compression continued it.
// A generation whose session moved to another profile leads nowhere here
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

// The session a conversation goes on in. One a program names by the key of its conversation goes on where that key last led, the
// session of the last generation of the key the store holds, and in a new session when it led nowhere yet. One a program tells whole
// goes on in the first generation of the key whose session holds exactly what it tells, and in a new one holding what it tells otherwise,
// such as after the program changed what was said earlier. A new session is bound as the next generation of the key, so every process
// that serves the profile finds it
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
		// Nothing of a bind the store refused stays: the session it was for goes. When another request bound the generation first, the
		// conversation goes on where that request left it, which the next read of the generations finds
		if dropped := a.drop(ctx, store, session); dropped != nil {
			return "", errors.Join(err, dropped)
		}
		if !taken(err) || tries >= bindTries {
			return "", err
		}
	}
}

// retold starts a session that holds what a program tells was said, which the conversation of the key goes on in from then on: the
// session is bound as the next generation of the key, after every generation the store holds.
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
		// A generation another request bound first moves this session on to the generation after it, and any other failure lets the
		// session go, so nothing of the request stays
		if !taken(err) || tries >= bindTries {
			return "", errors.Join(err, a.drop(ctx, store, session))
		}
	}
}

// bind binds a session the API opened to its route under declared, a generation of a declared conversation key, in one write of the
// store: the row takes the route as its session key and the person the program talks for as its user, the routing entry is stored
// under the route, the key is registered to the session and the receipt is stored. A bind refused because another begin of this process
// retired the epoch it read is made again under the live epoch. Every other refusal is returned as the store gave it.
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

// The live epoch of this process on the store, begun when the process holds none
func epochOf(ctx context.Context, epochs authority.Epochs) (authority.Epoch, error) {
	epoch, ok, err := epochs.CurrentEpoch(ctx)
	if err != nil || ok {
		return epoch, err
	}
	return epochs.BeginEpoch(ctx, Source)
}

// Whether the store refused a bind because another session holds the generation of the declared conversation key
func taken(err error) bool {
	refusal, refused := fault.Refused(err)
	return refused && refusal.Reason == fault.ReasonAdmissionConflict && refusal.Field == "declared_key"
}

// Lets go of a session the API opened for a bind the store refused, or for a model it can't be held to, also when the request that asked
// for it is gone. The delete is a receipted change of the session for the API client of the request, as a delete the program sends is. A
// session gone already needs nothing more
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
