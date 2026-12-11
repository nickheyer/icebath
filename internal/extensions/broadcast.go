package extensions

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// listenerBuffer is how many events a slow client may fall behind before newer events skip it.
const listenerBuffer = 64

// Broadcast is an event an extension pushed to every client connected to icebath for its profile.
type Broadcast struct {
	Profile, Extension, Event string
	// Name is the full wire name, extension.event.
	Name    string
	Payload *structpb.Struct
	At      time.Time
}

// Viewers publishes extension events on a session's event stream, so the clients watching it receive them and a reconnecting client replays
// them.
type Viewers interface {
	// SessionEvent publishes name with payload on session's event stream and reports whether a live client took it.
	SessionEvent(ctx context.Context, cfg *config.Config, session, extension, name string, payload *structpb.Struct) (bool, error)
}

// broadcasts fans extension events out to the clients listening for them.
type broadcasts struct {
	mu        sync.Mutex
	listeners map[int]*listener
	next      int
}

type listener struct {
	profile string
	out     chan Broadcast
}

// Hear subscribes to the events extensions of profile broadcast (every profile when empty) and returns the channel and its stop. A
// listener that falls more than listenerBuffer events behind misses the newer ones instead of holding up the extension that sent them.
func (h *Extensions) Hear(profile string) (<-chan Broadcast, func()) {
	b := &h.broadcasts
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.listeners == nil {
		b.listeners = map[int]*listener{}
	}
	b.next++
	id := b.next
	l := &listener{profile: profile, out: make(chan Broadcast, listenerBuffer)}
	b.listeners[id] = l
	return l.out, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.listeners, id)
	}
}

// send delivers event to every listener of its profile without blocking and returns how many took it.
func (b *broadcasts) send(event Broadcast) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	count := 0
	for _, l := range b.listeners {
		if l.profile != "" && l.profile != event.Profile {
			continue
		}
		select {
		case l.out <- event:
			count++
		default:
		}
	}
	return count
}

// finite reports a payload value that is not valid JSON: a NaN or infinite number anywhere inside it.
func finite(value *structpb.Value) error {
	switch kind := value.GetKind().(type) {
	case *structpb.Value_NumberValue:
		if math.IsNaN(kind.NumberValue) || math.IsInf(kind.NumberValue, 0) {
			return fmt.Errorf("Event payloads must be JSON: NaN and infinite numbers are not allowed.")
		}
	case *structpb.Value_StructValue:
		for _, field := range kind.StructValue.GetFields() {
			if err := finite(field); err != nil {
				return err
			}
		}
	case *structpb.Value_ListValue:
		for _, item := range kind.ListValue.GetValues() {
			if err := finite(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// payloadOf returns a checked copy of payload, an empty object when nil.
func payloadOf(payload *structpb.Struct) (*structpb.Struct, error) {
	if payload == nil {
		return &structpb.Struct{Fields: map[string]*structpb.Value{}}, nil
	}
	if err := finite(structpb.NewStructValue(payload)); err != nil {
		return nil, err
	}
	return proto.CloneOf(payload), nil
}

// broadcastEvent serves BroadcastEvent.
func (h *Extensions) broadcastEvent(_ context.Context, asker Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.BroadcastEvent)
	name, err := EventName(asker.Extension.Name, asked.GetEvent())
	if err != nil {
		return nil, err
	}
	payload, err := payloadOf(asked.GetPayload())
	if err != nil {
		return nil, err
	}
	count := h.broadcasts.send(Broadcast{Profile: asker.Config.Profile(), Extension: asker.Extension.Name, Event: asked.GetEvent(), Name: name,
		Payload: payload, At: time.Now()})
	return &protocolv1.Count{Count: int32(count)}, nil
}

// sessionEvent serves SessionEvent through the registered Viewers.
func (h *Extensions) sessionEvent(ctx context.Context, asker Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SessionEvent)
	name, err := EventName(asker.Extension.Name, asked.GetEvent())
	if err != nil {
		return nil, err
	}
	session := asker.aimed(strings.TrimSpace(asked.GetSession()))
	if session == "" {
		return nil, fmt.Errorf("Name the session to reach; this request does not come from a call made for a session.")
	}
	if err := asker.Owned(ctx, session); err != nil {
		return nil, err
	}
	payload, err := payloadOf(asked.GetPayload())
	if err != nil {
		return nil, err
	}
	viewers, ok := capability[Viewers](&h.Registry)
	if !ok {
		return nil, wire.Unavailable("This icebath build has no session event stream to publish on.")
	}
	took, err := viewers.SessionEvent(ctx, asker.Config, session, asker.Extension.Name, name, payload)
	if err != nil {
		return nil, err
	}
	return &protocolv1.Found{On: took}, nil
}
