package server

import (
	"cmp"
	"context"
	"fmt"
	"sync"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
)

// HelloSessionsMost is the most sessions one hello names in each of its maps, the most reconnect cursors a client keeps.
const HelloSessionsMost = 256

// Hello is what a connecting client holds when it says hello.
type Hello struct {
	// Window's profile and ID.
	Profile, Window string
	// Session ID to the last event sequence the client observed. Only sessions named here have anything to catch up on.
	Watermarks map[string]int64
	// Session ID to that session's own epoch, when the client holds one.
	Epochs map[string]string
	// Session ID to the owning profile when the session belongs to another profile than the window's.
	Profiles map[string]string
	// Server-to-client request kinds the calling window handles once its declaration is recorded, sorted.
	HandledRequests []string
}

// Greeter is implemented by registrants that contribute canonical state to the hello answer, so a connecting client needs one call.
type Greeter interface {
	// Greeting names the registrant's part.
	Greeting() string
	// Greet returns the registrant's part for the calling window. An error refuses only this part: one failing contributor never costs
	// the other parts their answer. A per-session problem belongs inside the part, never as a whole-part failure.
	Greet(ctx context.Context, hello Hello) (proto.Message, error)
}

// Greeted is one contributor's answer to a hello.
type Greeted struct {
	Part    string
	Message proto.Message
}

// Refusal is a hello contributor that could not answer.
type Refusal struct {
	Part, Why string
}

// HelloAnswer is the whole hello answer before the server facet adds its own health and capabilities.
type HelloAnswer struct {
	Declared Declared
	Parts    []Greeted
	Refused  []Refusal
}

// SayHello applies the client's declaration exactly as Declare does and gathers every contributor's part concurrently. Oversized maps
// and a malformed declaration refuse the whole call before anything applies.
func (s *Server) SayHello(ctx context.Context, d Declaration, hello Hello) (HelloAnswer, error) {
	for name, size := range map[string]int{"watermarks": len(hello.Watermarks), "epochs": len(hello.Epochs), "profiles": len(hello.Profiles)} {
		if size > HelloSessionsMost {
			return HelloAnswer{}, connect.NewError(connect.CodeInvalidArgument,
				fmt.Sprintf("The hello names %d sessions in %s, more than the %d allowed.", size, name, HelloSessionsMost))
		}
	}
	declared, err := s.Declare(ctx, d)
	if err != nil {
		return HelloAnswer{}, err
	}
	hello.Window, hello.Profile = WindowID(ctx), cmp.Or(hello.Profile, Window(ctx), s.config.Profile())
	hello.HandledRequests = s.Windows.HandledRequests(hello.Window)
	var greeters []Greeter
	for _, registrant := range s.registrants {
		if greeter, ok := registrant.(Greeter); ok {
			greeters = append(greeters, greeter)
		}
	}
	parts := make([]Greeted, len(greeters))
	refused := make([]*Refusal, len(greeters))
	var group sync.WaitGroup
	for i, greeter := range greeters {
		group.Go(func() {
			name := greeter.Greeting()
			defer func() {
				if recovered := recover(); recovered != nil {
					log.Error().Str("part", name).Interface("panic", recovered).Msg("A hello contributor panicked")
					refused[i] = &Refusal{Part: name, Why: "The " + name + " part failed unexpectedly. Ask for it again."}
				}
			}()
			message, err := greeter.Greet(ctx, hello)
			switch {
			case err != nil:
				refused[i] = &Refusal{Part: name, Why: err.Error()}
			case message != nil:
				parts[i] = Greeted{Part: name, Message: message}
			}
		})
	}
	group.Wait()
	answer := HelloAnswer{Declared: declared}
	for i := range greeters {
		if refused[i] != nil {
			answer.Refused = append(answer.Refused, *refused[i])
		} else if parts[i].Message != nil {
			answer.Parts = append(answer.Parts, parts[i])
		}
	}
	return answer, nil
}
