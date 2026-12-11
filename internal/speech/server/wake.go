package server

import (
	"cmp"
	"context"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/speech/voice"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
)

// feedCap is the largest PCM feed accepted at once: 2 seconds of 16 kHz 16-bit mono audio.
const feedCap = 2 * speech.WakeRate * 2

// notOwner is the refusal reason when the caller does not hold the wake-word listener.
const notOwner = "not_owner"

// persist writes wake_word.enabled for an explicit gesture and reports whether it was written.
func (s *service) persist(cfg *config.Config, on bool) bool {
	if err := cfg.Set(speechconfig.WakeEnabled, on); err != nil {
		log.Warn().Msgf("wake: failed to save %s=%t: %s", speechconfig.WakeEnabled, on, err)
		return false
	}
	return true
}

// owner reports the outcome of a holder-gated wake call.
func owner(ok bool) *speechv1.WakeReply {
	if ok {
		return &speechv1.WakeReply{Ok: true}
	}
	return &speechv1.WakeReply{Reason: notOwner}
}

// Arm arms this computer's wake-word listener for the caller and streams its detections until the listener ends or the caller leaves.
func (s *service) Arm(ctx context.Context, request *speechv1.ArmRequest, out speechv1connect.SpeechServiceArmServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	settings, err := s.Voice(ctx, &speechv1.VoiceRequest{Profile: request.GetProfile()})
	if err != nil {
		return err
	}
	armed, err := s.host.Arm(ctx, voice.Arm{Settings: settings, Surface: request.GetSurface(), Client: request.GetClientCapture(),
		Session: request.GetSession(), Holder: request.GetHolder(),
		Persist: func() bool { return request.GetPersist() && s.persist(cfg, true) }})
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, clean(cfg.Profile(), err.Error()))
	}
	started := &speechv1.Arming{Started: armed.Started, Reason: armed.Reason, Hint: armed.Hint, Holder: armed.Holder, Phrase: armed.Phrase,
		Provider: armed.Engine, OwnerSurface: armed.Surface, EnabledPersisted: armed.Persisted, Capture: armed.Capture}
	if armed.Started {
		started.SampleRate, started.FrameLength = speech.WakeRate, int32(armed.Frame)
	}
	if err := out.Send(&speechv1.Armed{Event: &speechv1.Armed_Started{Started: started}}); err != nil {
		if armed.Watch != nil {
			armed.Watch.Leave()
		}
		return err
	}
	if !armed.Started {
		return nil
	}
	watch := armed.Watch
	defer watch.Leave()
	for {
		select {
		case <-ctx.Done():
			return nil
		case woke := <-watch.Woken():
			detected := &speechv1.Woken{Phrase: woke.Phrase, Profile: woke.Profile, NewSession: woke.Fresh, Session: woke.Session}
			if err := out.Send(&speechv1.Armed{Event: &speechv1.Armed_Detected{Detected: detected}}); err != nil {
				return err
			}
		case <-watch.Done():
			return out.Send(&speechv1.Armed{Event: &speechv1.Armed_Stopped{Stopped: &speechv1.Unarmed{Reason: watch.Reason()}}})
		}
	}
}

// Disarm stops the caller's listener; persist also turns the wake word off in settings.
func (s *service) Disarm(ctx context.Context, request *speechv1.DisarmRequest) (*speechv1.WakeReply, error) {
	reply := owner(s.host.Disarm(request.GetHolder()))
	if request.GetPersist() {
		cfg, err := server.Profile(ctx, s.config, request.GetProfile())
		if err != nil {
			return nil, err
		}
		reply.DisabledPersisted = cfg.GetBool(speechconfig.WakeEnabled) && s.persist(cfg, false)
	}
	return reply, nil
}

// PauseWake releases the microphone of the caller's listener, for example while the app records with its own microphone.
func (s *service) PauseWake(_ context.Context, request *speechv1.WakeHolder) (*speechv1.WakeReply, error) {
	return owner(s.host.Pause(request.GetHolder())), nil
}

// ResumeWake reopens the microphone of the caller's paused listener.
func (s *service) ResumeWake(_ context.Context, request *speechv1.WakeHolder) (*speechv1.WakeReply, error) {
	return owner(s.host.Resume(request.GetHolder())), nil
}

// FeedWake pushes client-captured PCM into the caller's listener armed for client capture.
func (s *service) FeedWake(_ context.Context, request *speechv1.FeedWakeRequest) (*speechv1.WakeReply, error) {
	pcm := request.GetPcm()
	switch rate := request.GetSampleRate(); {
	case len(pcm) == 0:
		return &speechv1.WakeReply{Reason: "empty"}, nil
	case len(pcm) > feedCap:
		return nil, connect.NewError(connect.CodeInvalidArgument, "A wake word feed holds at most 2 seconds of 16 kHz audio.")
	case rate != 0 && rate != speech.WakeRate:
		return nil, connect.NewError(connect.CodeInvalidArgument, "The wake word feed accepts only 16 kHz audio.")
	}
	return owner(s.host.Feed(request.GetHolder(), pcm)), nil
}

// WakeStatus reports wake-word readiness and the listener state for the caller.
func (s *service) WakeStatus(ctx context.Context, request *speechv1.WakeStatusRequest) (*speechv1.WakeStatusReply, error) {
	settings, err := s.Voice(ctx, &speechv1.VoiceRequest{Profile: request.GetProfile()})
	if err != nil {
		return nil, err
	}
	w := settings.GetWake()
	st := s.host.Status(settings, request.GetSurface(), request.GetHolder(), request.GetClientCapture())
	device := &speechv1.InputDevice{Selector: st.Device.Text(), Name: st.Device.Name, Host: st.Device.HostAPI, Channels: int32(st.Device.Channels),
		Rate: st.Device.Rate, Error: st.Device.Error}
	return &speechv1.WakeStatusReply{Listening: st.Listening, OwnedByCaller: st.Owned, OwnerSurface: st.Surface, Phrase: cmp.Or(st.Check.Phrase, w.GetPhrase()),
		Provider: st.Check.Title, ConfiguredSurface: cmp.Or(w.GetSurface(), speechconfig.AutoWake), InputDevice: device, Available: st.Check.Available,
		Hint: st.Hint, Enabled: w.GetEnabled(), AudioSilent: st.Silent, Capture: st.Capture, LocalInputAvailable: st.LocalInput,
		SampleRate: speech.WakeRate, FrameLength: int32(st.Frame)}, nil
}
