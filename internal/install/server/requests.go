package server

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	installv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/install/v1"
)

const (
	// keptMost is how many answers a ledger holds, the oldest dropped first.
	keptMost = 64
	// keptFor is how long a ledger holds an answer.
	keptFor = 24 * time.Hour
)

// ledger holds on disk the answers DaemonService gave the requests that carried a request ID and may stop or restart this server, so the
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
// the same ID gets the first answer from this server and from the server that takes the settings folder over after this one stopped or
// restarted. An empty id runs do every time and holds nothing, and an answer do failed to give is held nowhere.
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

// asker names whose request a change to the background service is and what it acts on, for the request IDs of Remove and Restart: the
// settings folder and the window of the request.
func (s *service) asker(ctx context.Context) string {
	return s.daemon.Dir() + "\x00" + server.WindowID(ctx)
}

// minter names whose ticket request it is and what it asks for, for the request IDs of Ticket: the profile and the window of the request,
// the person and the process a ticket that authenticated the connection stands for, and the purpose and the profile the ticket is for.
func minter(ctx context.Context, cfg *config.Config, request *installv1.TicketRequest) string {
	grant, _ := server.Granted(ctx)
	return strings.Join([]string{cfg.Profile(), server.WindowID(ctx), grant.Subject, strconv.Itoa(grant.PID), request.GetPurpose(),
		request.GetProfile()}, "\x00")
}
