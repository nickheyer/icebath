package voice

import (
	"context"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
)

// Voice is voice mode on this server: the wake-word listener of this computer, the open conversations, and voice mode on this
// computer's own microphone and speakers.
type Voice struct {
	speech    *speech.Speech
	config    *config.Config
	profiles  *profile.Profiles
	approvals *approvals.Approvals
	host      *Host
	open      *Registry
	here      *Here
	// life ends every conversation when the server closes
	life context.Context
	end  context.CancelFunc
	once sync.Once
}

// New returns voice mode for the server that serves cfg's settings folder.
func New(sp *speech.Speech, cfg *config.Config, profiles *profile.Profiles, ap *approvals.Approvals) *Voice {
	life, end := context.WithCancel(context.Background())
	v := &Voice{speech: sp, config: cfg, profiles: profiles, approvals: ap, host: NewHost(sp), open: NewRegistry(), life: life, end: end}
	v.here = &Here{voice: v, kick: make(chan struct{}, 1)}
	return v
}

// Host returns the wake-word listener of this computer.
func (v *Voice) Host() *Host { return v.host }

// Conversations returns the open conversations.
func (v *Voice) Conversations() *Registry { return v.open }

// Open starts a conversation for a client whose identity caller carries, or takes back the one start.resume names. surface is what
// the conversation names itself with, and direct whether the client runs where voice.client_direct lets it call speech services.
func (v *Voice) Open(caller context.Context, cfg *config.Config, start *speechv1.VoiceStart, surface string, direct bool) (*Conversation,
	*Stream, error) {
	return Open(Options{Speech: v.speech, Host: v.host, Registry: v.open, Profiles: v.profiles, Approvals: v.approvals, Config: cfg,
		Start: start, Surface: surface, Caller: caller, Direct: direct, Life: v.life})
}

// Settings returns the voice settings of cfg's profile as SpeechService.Voice reports them.
func (v *Voice) Settings(ctx context.Context, cfg *config.Config, direct bool) *speechv1.VoiceReply {
	return Settings(ctx, v.speech, v.profiles, cfg, direct)
}

// Here reports voice mode on this computer, for cfg's profile when it does not run.
func (v *Voice) Here(ctx context.Context, cfg *config.Config) *speechv1.HereState {
	return v.here.State(ctx, cfg)
}

// StartHere starts voice mode on this computer's microphone and speakers for cfg's profile.
func (v *Voice) StartHere(ctx context.Context, cfg *config.Config, request *speechv1.HereStartRequest) (*speechv1.HereState, error) {
	return v.here.Start(ctx, cfg, request)
}

// StopHere stops voice mode on this computer. persist also turns voice.here.enabled off.
func (v *Voice) StopHere(ctx context.Context, persist bool) (*speechv1.HereState, error) {
	return v.here.Stop(ctx, persist)
}

// Serve starts voice mode here for the first profile, the active one first, whose voice.here.enabled is on, and follows the settings
// until ctx ends or the server closes: it starts, restarts and stops voice mode here as they change.
func (v *Voice) Serve(ctx context.Context) {
	v.here.serve(ctx)
}

// Close ends every conversation and voice mode here, and gives the wake-word listener back.
func (v *Voice) Close() error {
	v.once.Do(func() {
		v.here.close()
		for _, c := range v.open.List() {
			c.Stop()
		}
		v.end()
	})
	return nil
}
