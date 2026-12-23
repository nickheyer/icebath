package server

import (
	"context"
	"sync/atomic"

	"google.golang.org/protobuf/types/known/structpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// contract holds the state behind the verbs a client calls outside a reply: the change signals it follows and what the last reload
// reported.
type contract struct {
	// Open Changes streams and what each still owes its client (changes.go).
	changes changes
	// Carrier features raise change signals on (nil until Signals sets it).
	carrier atomic.Pointer[hooks.Changes]
	// Digests of the .env values last reported per profile (reload.go).
	envs envSeen
	// Methods extensions registered for clients to call (nil until Calling sets it).
	methods Methods
}

// Methods reaches the methods extensions registered for clients to call.
type Methods interface {
	// Methods lists the methods the profile's enabled extensions registered, once the ones still starting have settled.
	Methods(ctx context.Context, cfg *config.Config) []*agentv1.ExtensionMethod
	// Watch calls fn with a profile name whenever that profile's extensions change the methods they registered, and with an empty
	// name when any profile's extensions may have. It returns the function that stops the calls.
	Watch(fn func(profile string)) (stop func())
	// Call runs one registered method and returns the JSON value it answered. session is the session the call acts in, or "".
	Call(ctx context.Context, cfg *config.Config, extension, method, session string, params *structpb.Struct) (*structpb.Value, error)
}

// Calling sets how the agent reaches the methods extensions registered.
func (a *Agent) Calling(methods Methods) {
	a.contract.methods = methods
}
