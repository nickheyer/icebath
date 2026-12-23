package server

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	updatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1"
)

const (
	// keptMost is how many answers a ledger holds, the oldest dropped first.
	keptMost = 64
	// keptFor is how long a ledger holds an answer.
	keptFor = 24 * time.Hour
	// appliedMost is how many updates started with a request ID applying holds, the oldest forgotten first.
	appliedMost = 16
)

// ledger holds on disk the answers UpdateService gave the requests that carried a request ID, which may restart this server, so the
// server that takes the settings folder over answers such a request sent again with the same ID instead of doing the work a second time.
type ledger struct {
	// File in the settings folder that holds the answers
	path string
}

// entry is one answer a ledger holds: the answer in protobuf wire form and when it was given.
type entry struct {
	Answer []byte    `json:"answer"`
	At     time.Time `json:"at"`
}

// once runs do for the request ID id within scope as receipts.Once does, and holds its answer in l as well, so a request sent again with
// the same ID gets the first answer from this server and from the server that takes the settings folder over after this one restarted.
// An empty id runs do every time and holds nothing, and an answer do failed to give is held nowhere.
func once[T proto.Message](ctx context.Context, l *ledger, receipts *server.Receipts[T], scope, id string,
	do func() (T, error)) (T, error) {
	if id == "" {
		return do()
	}
	key := scope + "\x00" + id
	if answer, ok := kept[T](l, key); ok {
		return answer, nil
	}
	return receipts.Once(ctx, scope, id, func() (T, error) {
		answer, err := do()
		if err == nil {
			l.keep(key, answer)
		}
		return answer, err
	})
}

// kept returns the answer l holds under key, when it holds one given less than keptFor ago.
func kept[T proto.Message](l *ledger, key string) (T, bool) {
	var none T
	held, err := fsx.ReadJSON[map[string]entry](l.path)
	if err != nil {
		return none, false
	}
	found, ok := held[key]
	if !ok || time.Since(found.At) > keptFor {
		return none, false
	}
	answer, ok := none.ProtoReflect().New().Interface().(T)
	if !ok || proto.Unmarshal(found.Answer, answer) != nil {
		return none, false
	}
	return answer, true
}

// keep holds answer under key, and drops the answers given keptFor ago or longer and, past keptMost, the oldest ones.
func (l *ledger) keep(key string, answer proto.Message) {
	data, err := proto.Marshal(answer)
	if err == nil {
		err = fsx.UpdateJSON(l.path, 0o600, func(held *map[string]entry) error {
			if *held == nil {
				*held = map[string]entry{}
			}
			now := time.Now()
			for old, e := range *held {
				if now.Sub(e.At) >= keptFor {
					delete(*held, old)
				}
			}
			(*held)[key] = entry{Answer: data, At: now}
			for len(*held) > keptMost {
				oldest := key
				for name, e := range *held {
					if e.At.Before((*held)[oldest].At) {
						oldest = name
					}
				}
				delete(*held, oldest)
			}
			return nil
		})
	}
	if err != nil {
		log.Warn().Err(err).Str("file", l.path).Msg("Could not keep the answer to a request with a request ID, so a server that " +
			"takes the settings folder over does that request again when it is sent again")
	}
}

// lasting returns the context the work of a request runs under: ctx, or for a request that carries the request ID id, ctx without its
// cancellation, so the first request finishes what it started after its connection dropped and the request sent again reads its answer.
func lasting(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// asker names whose request it is and what it acts on, for the request IDs of UpdateService: the window of the request, its profile and
// this installation.
func asker(ctx context.Context) string {
	return server.WindowID(ctx) + "\x00" + server.Window(ctx) + "\x00" + install.ID()
}

// applying holds the updates Apply started for a request ID while they run and for a while after, so an Apply stream sent again with the
// same ID follows the update the first one started, from its first event, instead of starting another. The zero value is ready to use.
type applying struct {
	mu    sync.Mutex
	taken map[string]*applied
	// Keys of taken in the order their first request arrived, the oldest first
	order []string
}

// applied is one update Apply started for a request ID: the events it sent so far and how it ended.
type applied struct {
	mu     sync.Mutex
	events []*updatev1.ApplyResponse
	// changed closes when an event is added or the update ends, and a new one takes its place
	changed chan struct{}
	ended   bool
	failed  error
}

// hold returns the update held under key, or holds a new one and reports that the caller's request is the first under key.
func (a *applying) hold(key string) (*applied, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if held := a.taken[key]; held != nil {
		return held, false
	}
	if a.taken == nil {
		a.taken = map[string]*applied{}
	}
	held := &applied{changed: make(chan struct{})}
	a.taken[key] = held
	a.order = append(a.order, key)
	if over := len(a.order) - appliedMost; over > 0 {
		for _, old := range a.order[:over] {
			delete(a.taken, old)
		}
		a.order = slices.Delete(a.order, 0, over)
	}
	return held, true
}

// drop forgets held, the update held under key, so a request sent again with its ID starts an update again.
func (a *applying) drop(key string, held *applied) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.taken[key] != held {
		return
	}
	delete(a.taken, key)
	if at := slices.Index(a.order, key); at >= 0 {
		a.order = slices.Delete(a.order, at, at+1)
	}
}

// add records event and wakes the streams that follow the update.
func (r *applied) add(event *updatev1.ApplyResponse) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	close(r.changed)
	r.changed = make(chan struct{})
}

// end records how the update ended, err nil for an update that gave its last event, and wakes the streams that follow it.
func (r *applied) end(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ended, r.failed = true, err
	close(r.changed)
	r.changed = make(chan struct{})
}

// last returns the last event of the update, nil before the first.
func (r *applied) last() *updatev1.ApplyResponse {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.events) == 0 {
		return nil
	}
	return r.events[len(r.events)-1]
}

// follow sends the events of the update to send from the first on, as they come, and once the update ended and its last event was sent
// returns how it ended. It returns early with the error of send, or of ctx when the stream ends first.
func (r *applied) follow(ctx context.Context, send func(*updatev1.ApplyResponse) error) error {
	sent := 0
	for {
		r.mu.Lock()
		events, ended, failed, changed := r.events[sent:], r.ended, r.failed, r.changed
		r.mu.Unlock()
		for _, event := range events {
			if err := send(event); err != nil {
				return err
			}
		}
		sent += len(events)
		if ended {
			return failed
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
