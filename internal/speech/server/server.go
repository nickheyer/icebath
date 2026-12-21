// Package server implements the speech Connect RPC service.
package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/speech/voice"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// recordingCap is the maximum audio upload size for transcription.
const recordingCap = 200 << 20

// formats matches valid audio file extensions.
var formats = lazyRegexp(`^[a-z0-9]{1,8}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

type service struct {
	config   *config.Config
	speech   *speech.Speech
	profiles *profile.Profiles
	// approvals prompts for user confirmation before voice actions install packages.
	approvals *approvals.Approvals

	mu sync.Mutex
	// lives tracks active live transcription sessions by ID.
	lives map[string]*live
	// host runs the wake-word listener of this computer for remote apps.
	host *voice.Host
}

// listenIdle is how long a live transcription waits for the next Feed before it closes, so a client that opens a session and stops feeding
// it does not hold the service connection open.
const listenIdle = time.Minute

// live tracks one active streaming transcription session.
type live struct {
	session  speech.Live
	resample *speech.Resampler
	partials chan string
	final    chan speech.Transcript
	ended    sync.Once
	// fed signals each Feed, which keeps the session from closing as idle.
	fed chan struct{}
	// finishing is set once the client ended or cancelled the audio, after which only the final transcript is awaited.
	finishing atomic.Bool
}

func Register(srv *server.Server, cfg *config.Config, sp *speech.Speech, pr *profile.Profiles, ap *approvals.Approvals) {
	srv.Register(&service{config: cfg, speech: sp, profiles: pr, approvals: ap, lives: map[string]*live{}, host: voice.NewHost(sp)})
}

func (s *service) Mount(services *connect.Server) {
	speechv1connect.RegisterSpeechServiceHandler(services, s)
}

// Guards requires user confirmation from unproven local callers before changing speech services, programs, or wake settings.
func (s *service) Guards() map[string]string {
	return map[string]string{
		speechv1connect.SpeechServiceAddProgramProcedure:    server.CanLower,
		speechv1connect.SpeechServiceChangeProgramProcedure: server.CanLower,
		speechv1connect.SpeechServiceRemoveProgramProcedure: server.CanLower,
		speechv1connect.SpeechServiceChooseProcedure:        server.CanLower,
		speechv1connect.SpeechServiceSetWakeProcedure:       server.CanLower,
	}
}

// job resolves the profile speech job for the request.
func (s *service) job(ctx context.Context, name string) (*speech.Job, error) {
	cfg, err := server.Profile(ctx, s.config, name)
	if err != nil {
		return nil, err
	}
	return s.speech.Job(cfg).For(ctx), nil
}

// reading resolves the profile speech job for status inspection.
func (s *service) reading(ctx context.Context, name string) (*speech.Job, error) {
	cfg, err := server.Profile(ctx, s.config, name)
	if err != nil {
		return nil, err
	}
	return s.speech.Reading(cfg), nil
}

func (s *service) Voice(ctx context.Context, request *speechv1.VoiceRequest) (*speechv1.VoiceReply, error) {
	job, err := s.reading(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	cfg := job.Config
	volume := job.Float(speechconfig.BeepVolume)
	mode := &speechv1.Mode{
		Input: cfg.GetBool(speechconfig.Input), Speak: cfg.GetBool(speechconfig.SpeakReplies), SubmitMode: cfg.GetString(speechconfig.SubmitMode), BargeIn: cfg.GetBool(speechconfig.BargeIn), BargeInGrace: job.Config.GetDuration(speechconfig.BargeInGrace).Seconds(),
		BargeInMultiplier: job.Float(speechconfig.BargeInMultiplier), Beep: cfg.GetBool(speechconfig.Beep), BeepVolume: volume,
		Debug: cfg.GetBool(speechconfig.Debug), MaxRecording: job.Config.GetDuration(speechconfig.MaxRecording).Seconds(),
		SilenceDuration: job.Float(speechconfig.SilenceDuration), SilenceThreshold: int32(cfg.GetInt(speechconfig.SilenceThreshold)),
		StopPhrases: speech.StopPhrases(cfg), ThinkingSound: cfg.GetBool(speechconfig.ThinkingSound),
		EchoTranscripts: cfg.GetBool(speechconfig.EchoTranscripts), ChatMode: speechconfig.ChainedChat,
		ClientDirect: job.DirectFor(here(ctx)),
	}
	if speech.Chosen(cfg, speechconfig.ChatMode) == speechconfig.LiveChat {
		mode.ChatMode = speechconfig.LiveChat
	}
	// Query recognition, speaking, and wake word status concurrently.
	var heard *speechv1.Recognition
	var spoken *speechv1.Speaking
	var woken *speechv1.Wake
	var wg sync.WaitGroup
	wg.Go(func() { heard = recognition(ctx, job) })
	wg.Go(func() { spoken = speaking(job) })
	wg.Go(func() { woken = s.wake(job) })
	wg.Wait()
	return &speechv1.VoiceReply{Profile: cfg.Profile(), Mode: mode, Recognition: heard, Speaking: spoken, Wake: woken}, nil
}

// recognition builds the recognition status message from a speech job.
func recognition(ctx context.Context, job *speech.Job) *speechv1.Recognition {
	cfg := job.Config
	r := job.Recognition(ctx)
	out := &speechv1.Recognition{Enabled: cfg.GetBool(speechconfig.STTEnabled), Provider: r.Name, Label: r.Label(), Chosen: r.Chosen,
		Title: r.Recognizer.Title, State: r.Standing.State, Hindrance: hindrance(cfg.Profile(), r.Hindrance)}
	out.Live = r.Hindrance == nil && cfg.GetBool(speechconfig.Streaming) && !r.Recognizer.Local && r.Recognizer.Live != nil
	return out
}

// speaking builds the speaking status message from a speech job.
func speaking(job *speech.Job) *speechv1.Speaking {
	s := job.Speaking()
	return &speechv1.Speaking{Voice: s.Name, Chosen: s.Chosen, Title: cmp.Or(s.Voice.Title, s.Chosen), Ready: s.Hindrance == nil, Streams: job.Streams(),
		Least: int32(max(1, job.Config.GetInt(speechconfig.StreamingMinLen))), State: s.Standing.State, Hindrance: hindrance(job.Config.Profile(), s.Hindrance)}
}

// hindrance converts a speech.Hindrance into its protobuf representation, removing credentials a service may have echoed into its cause.
func hindrance(profile string, h *speech.Hindrance) *speechv1.Hindrance {
	if h == nil {
		return nil
	}
	return &speechv1.Hindrance{Cause: clean(profile, h.Cause), Lack: speechv1.Lack(h.Lack), Service: h.Service, Install: h.Install}
}

// wake returns resolved wake word settings and enrolled profile phrases when routing is enabled.
func (s *service) wake(job *speech.Job) *speechv1.Wake {
	cfg := job.Config
	settings := speech.WakeSettings(cfg)
	wake := &speechv1.Wake{
		Enabled: cfg.GetBool(speechconfig.WakeEnabled), Surface: cfg.GetString(speechconfig.WakeSurface), InputDevice: cfg.GetString(speechconfig.WakeInput),
		Provider: speech.Normal(cfg.GetString(speechconfig.WakeProvider)), Phrase: speech.WakePhrase(cfg),
		Sensitivity: job.Float(speechconfig.WakeSensitivity), Frames: int32(min(10, max(1, cfg.GetInt(speechconfig.WakeConfirmationFrames)))),
		NewSession: cfg.GetBool(speechconfig.WakeNewSession), Routing: cfg.GetBool(speechconfig.WakeProfileRouting), Settings: settings,
		Capture: cmp.Or(speech.Normal(cfg.GetString(speechconfig.WakeCapture)), speechconfig.AutoWake),
	}
	for _, engine := range s.speech.Engines(cfg) {
		if engine.KeyEnv != "" && strings.TrimSpace(job.Getenv(engine.KeyEnv)) != "" && !slices.Contains(wake.Keys, engine.KeyEnv) {
			wake.Keys = append(wake.Keys, engine.KeyEnv)
		}
	}
	if wake.Provider == "" {
		wake.Provider = speechconfig.AutoWake
	}
	wake.Sensitivity = min(1, max(0, wake.Sensitivity))
	if wake.Routing {
		wake.Profiles = s.enrolled()
	}
	return wake
}

// enrolled returns the active wake phrase for each profile with wake word enabled.
func (s *service) enrolled() []*speechv1.Phrase {
	names, err := s.profiles.List()
	if err != nil {
		return nil
	}
	var out []*speechv1.Phrase
	for _, name := range names {
		cfg, err := s.config.Of(name)
		if err != nil || !cfg.GetBool(speechconfig.WakeEnabled) {
			continue
		}
		out = append(out, &speechv1.Phrase{Profile: name, Phrase: speech.WakePhrase(cfg)})
	}
	return out
}

// asking creates a speech job that prompts for approval before installing packages.
func (s *service) asking(ctx context.Context, name, session string) (context.Context, *speech.Job, *speechv1.Install, error) {
	cfg, err := server.Profile(ctx, s.config, name)
	if err != nil {
		return ctx, nil, nil, err
	}
	refused := &speechv1.Install{}
	ctx = packages.WithConsent(ctx, func(ctx context.Context, program, about string) error {
		err := errors.New("Install " + program + " in /programs.")
		if session != "" && s.approvals != nil {
			err = s.approvals.Gate(ctx, approvals.Context{Session: session, Config: cfg, Source: "tui"},
				tools.Gate{Key: "install:" + program, Description: "Install " + program, Target: about})
		}
		if err != nil && refused.GetProgram() == "" {
			refused.Program, refused.About = program, about
		}
		return err
	})
	return ctx, s.speech.Job(cfg).For(ctx), refused, nil
}

func (s *service) Speak(ctx context.Context, request *speechv1.SpeakRequest, out speechv1connect.SpeechServiceSpeakServerStream) error {
	ctx, job, refused, err := s.asking(ctx, request.GetProfile(), request.GetSession())
	if err != nil {
		return err
	}
	sink := speech.Sink{
		Clip: func(format string, rate int) error {
			return out.Send(&speechv1.Audio{Part: &speechv1.Audio_Clip{Clip: &speechv1.Clip{Format: format, Rate: int32(rate)}}})
		},
		Data: func(data []byte) error {
			// Chunk audio data to stay below the RPC message size limit.
			for len(data) > 0 {
				n := min(len(data), 256<<10)
				if err := out.Send(&speechv1.Audio{Part: &speechv1.Audio_Data{Data: data[:n]}}); err != nil {
					return err
				}
				data = data[n:]
			}
			return nil
		},
	}
	err = job.Speak(ctx, request.GetText(), request.GetLive(), sink)
	// Disable voice mode in the client if a required package installation was declined.
	if refused.GetProgram() != "" {
		return out.Send(&speechv1.Audio{Part: &speechv1.Audio_Install{Install: refused}})
	}
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, clean(job.Config.Profile(), err.Error()))
	}
	return nil
}

// clean removes credentials from error text bound for a client, since services echo the submitted key or bearer in their errors.
func clean(profile, text string) string {
	if text == "" {
		return ""
	}
	return redact.Text(profile, text, redact.Mode{Force: true})
}

// transcript converts a transcription result, removing credentials from its error text.
func transcript(profile string, t speech.Transcript) *speechv1.Transcript {
	return &speechv1.Transcript{Success: t.Success, Text: t.Text, Error: clean(profile, t.Error), Provider: t.Provider, NoSpeech: t.NoSpeech,
		Filtered: t.Filtered, Segments: int32(t.Segments), Kind: t.Kind}
}

func (s *service) Transcribe(ctx context.Context, request *speechv1.TranscribeRequest) (*speechv1.Transcript, error) {
	ctx, job, refused, err := s.asking(ctx, request.GetProfile(), request.GetSession())
	if err != nil {
		return nil, err
	}
	format := strings.ToLower(strings.TrimPrefix(request.GetFormat(), "."))
	if !formats().MatchString(format) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%q is not a valid audio file extension.", request.GetFormat()))
	}
	if len(request.GetAudio()) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Recording is empty.")
	}
	if len(request.GetAudio()) > recordingCap {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("Recording exceeds %d MB.", recordingCap>>20))
	}
	dir, err := os.MkdirTemp(job.Scratch(), "icebath-recording-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "recording."+format)
	if err := os.WriteFile(path, request.GetAudio(), 0o600); err != nil {
		return nil, err
	}
	heard := transcript(job.Config.Profile(), job.Recording(ctx, path))
	// Disable voice mode in the client if a required package installation was declined.
	if refused.GetProgram() != "" {
		heard.Install = refused
	}
	return heard, nil
}

func (s *service) Listen(ctx context.Context, request *speechv1.ListenRequest, out speechv1connect.SpeechServiceListenServerStream) error {
	job, err := s.job(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	l := &live{partials: make(chan string, 64), final: make(chan speech.Transcript, 1), fed: make(chan struct{}, 1)}
	session, name, err := job.Listen(ctx, func(text string) {
		select {
		case l.partials <- text:
		default:
		}
	})
	if err != nil || session == nil {
		return out.Send(&speechv1.Heard{Event: &speechv1.Heard_Opened{Opened: &speechv1.Opened{}}})
	}
	l.session = session
	if rate := int(request.GetRate()); rate > 0 && rate != speech.LiveRate {
		l.resample = speech.NewResampler(rate, speech.LiveRate)
	}
	id := strs.Random(12)
	s.mu.Lock()
	s.lives[id] = l
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.lives, id)
		s.mu.Unlock()
		l.session.Cancel()
	}()
	if err := out.Send(&speechv1.Heard{Event: &speechv1.Heard_Opened{Opened: &speechv1.Opened{Id: id, Provider: name}}}); err != nil {
		return err
	}
	// Signal end-of-speech once if the recognizer supports endpointing.
	var ended <-chan struct{}
	if endpointed, ok := session.(speech.Endpointed); ok {
		ended = endpointed.Ended()
	}
	idle := time.NewTimer(listenIdle)
	defer idle.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-l.fed:
			idle.Reset(listenIdle)
		case <-idle.C:
			if l.finishing.Load() {
				continue
			}
			l.ended.Do(func() { l.session.Cancel() })
			stopped := speech.Transcript{Error: "No audio arrived for " + strs.Span(listenIdle) + ", so live transcription stopped."}
			return out.Send(&speechv1.Heard{Event: &speechv1.Heard_Final{Final: transcript(job.Config.Profile(), stopped)}})
		case text := <-l.partials:
			if err := out.Send(&speechv1.Heard{Event: &speechv1.Heard_Partial{Partial: text}}); err != nil {
				return err
			}
		case <-ended:
			ended = nil
			if err := out.Send(&speechv1.Heard{Event: &speechv1.Heard_Ended{Ended: true}}); err != nil {
				return err
			}
		case final := <-l.final:
			return out.Send(&speechv1.Heard{Event: &speechv1.Heard_Final{Final: transcript(job.Config.Profile(), job.Spoken(final))}})
		}
	}
}

// Feed sends audio samples or control signals to an active live transcription session.
func (s *service) Feed(ctx context.Context, request *speechv1.FeedRequest) (*speechv1.FeedReply, error) {
	s.mu.Lock()
	l, ok := s.lives[request.GetId()]
	s.mu.Unlock()
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "That live transcription is no longer open.")
	}
	select {
	case l.fed <- struct{}{}:
	default:
	}
	if request.GetCancel() || request.GetEnd() {
		l.finishing.Store(true)
	}
	switch {
	case request.GetCancel():
		l.ended.Do(func() {
			l.session.Cancel()
			l.final <- speech.Transcript{Error: "cancelled"}
		})
	case len(request.GetPcm()) > 0:
		pcm := request.GetPcm()
		if l.resample != nil {
			pcm = l.resample.Resample(pcm)
		}
		l.session.Push(pcm)
	}
	if request.GetEnd() {
		timeout := request.GetTimeout()
		if timeout <= 0 {
			timeout = speech.FinishTimeout
		}
		l.ended.Do(func() {
			go func() { l.final <- l.session.Finish(timeout) }()
		})
	}
	return &speechv1.FeedReply{}, nil
}

// Lease takes or drops a warm-up lease and reports the outcome. A failed warm-up is reported in the reply, never as an RPC error, so the
// client's toggle or recording still starts.
func (s *service) Lease(ctx context.Context, request *speechv1.LeaseRequest) (*speechv1.LeaseReply, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	lease := strings.TrimSpace(request.GetLease())
	if lease == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "A lease needs a name.")
	}
	// Warming loads a local engine that outlives the RPC, so a caller that gives up does not cancel the load.
	bound := context.WithoutCancel(ctx)
	job := s.speech.Job(cfg).For(bound)
	reply := &speechv1.LeaseReply{Lease: lease, Active: request.GetActive()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		recognizer := request.GetKind() == speechv1.Kind_KIND_RECOGNIZER
		switch {
		case request.GetKind() == speechv1.Kind_KIND_TALKER:
			// A live voice model runs at its service, so nothing loads here: taking the lease reports whether a session can open.
			if request.GetActive() {
				talk := job.Talking(bound)
				reply.Provider, reply.Warmed = talk.Name, talk.Hindrance == nil
				if h := talk.Hindrance; h != nil {
					reply.Error = clean(cfg.Profile(), h.Sentence())
				}
			}
		case recognizer && request.GetActive():
			warmed(reply, cfg.Profile(), job.WarmRecognizer(bound))
		case recognizer:
			// Releasing never unloads the recognizer: other clients share its engine, and its idle setting governs eviction.
		case request.GetActive():
			outcome, holders := s.speech.Acquire(bound, job, lease)
			warmed(reply, cfg.Profile(), outcome)
			reply.Holders = int32(holders)
		default:
			reply.Holders = int32(s.speech.Drop(bound, job, lease))
		}
	}()
	select {
	case <-done:
		return reply, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// warmed copies a warm-up outcome into reply, removing credentials from its error text.
func warmed(reply *speechv1.LeaseReply, profile string, outcome speech.Warmed) {
	reply.Provider, reply.Warmed, reply.Action = outcome.Provider, outcome.Ready, string(outcome.Action)
	reply.Error, reply.ElapsedMs = clean(profile, outcome.Error), outcome.Elapsed.Milliseconds()
}

// choices returns raw written setting values for service picker fields.
func choices(job *speech.Job, given []speech.Choices) []*speechv1.Choice {
	var out []*speechv1.Choice
	for _, c := range given {
		choice := &speechv1.Choice{Setting: c.Setting, Value: strings.TrimSpace(cast.ToString(job.Config.Written(c.Setting)))}
		if _, setting, ok := job.Config.Setting(c.Setting); ok {
			choice.Title, choice.About = setting.Title, setting.About
		}
		out = append(out, choice)
	}
	return out
}

func setup(job *speech.Job, given speech.Setup) *speechv1.Setup {
	out := &speechv1.Setup{Keys: given.Keys, SignIn: given.SignIn, Extra: given.Extra, Programs: given.Programs, Link: given.Link, Badge: given.Badge}
	if given.SignIn != "" {
		out.SignInProvider = job.Provider(given.SignIn)
	}
	if given.Extra != "" {
		out.Installed = job.Provisioned(given.Extra)
		out.Unsupported = job.Unsupported(given.Extra)
	}
	for _, key := range given.Keys {
		if job.Getenv(key) != "" {
			out.Set = append(out.Set, key)
		}
	}
	for _, program := range job.AbsentPrograms(given.Programs) {
		out.Absent = append(out.Absent, &speechv1.Program{Name: program.Name, Install: program.Install})
	}
	return out
}

// offered populates a service row with its resolved status and metadata, removing credentials from its problem text.
func offered(row *speechv1.Service, profile, title, about string, local bool, standing speech.Standing, inUse bool) {
	state := standing.State
	if inUse && standing.Hindrance == nil {
		state = speech.InUse
	}
	row.Title, row.About, row.Local, row.Ready, row.Missing = title, about, local, standing.Hindrance == nil, clean(profile, standing.Missing)
	row.State, row.Hindrance, row.InUse = state, hindrance(profile, standing.Hindrance), inUse
}

// distinct deduplicates items by name while preserving order.
func distinct[T any](items []T, name func(T) string) []T {
	seen := map[string]bool{}
	return slices.DeleteFunc(items, func(item T) bool {
		taken := seen[name(item)]
		seen[name(item)] = true
		return taken
	})
}

func (s *service) Services(ctx context.Context, request *speechv1.ServicesRequest) (*speechv1.ServicesReply, error) {
	job, err := s.reading(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	cfg := job.Config
	// Bound local program, model, and key checks together.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	voices := distinct(s.speech.Voices(cfg), func(v speech.Voice) string { return v.Name })
	// Sort recognizers by priority rank, placing unranked engines last.
	recognizers := s.speech.Recognizers(cfg)
	slices.SortStableFunc(recognizers, func(a, b speech.Recognizer) int { return rank(a.Rank) - rank(b.Rank) })
	recognizers = distinct(recognizers, func(r speech.Recognizer) string { return r.Name })
	talkers := distinct(s.speech.Talkers(cfg), func(t speech.Talker) string { return t.Name })
	// Evaluate all services and active selections concurrently.
	voiceRows, voiceStandings := make([]*speechv1.Service, len(voices)), make([]speech.Standing, len(voices))
	recognizerRows, recognizerStandings := make([]*speechv1.Service, len(recognizers)), make([]speech.Standing, len(recognizers))
	talkerRows, talkerStandings := make([]*speechv1.Service, len(talkers)), make([]speech.Standing, len(talkers))
	var speaking speech.Speaking
	var recognizing speech.Recognition
	var automatic speech.Recognizer
	var automated bool
	var reader speech.Voice
	var read bool
	var talk speech.Talk
	var wg sync.WaitGroup
	for i, voice := range voices {
		wg.Go(func() {
			voiceStandings[i] = job.VoiceStanding(voice)
			voiceRows[i] = &speechv1.Service{Name: voice.Name}
			s.detail(job, voiceRows[i], voice.Setup, voice.Choices, speechconfig.TTS, voice.Program)
		})
	}
	for i, recognizer := range recognizers {
		wg.Go(func() {
			recognizerStandings[i] = job.RecognizerStanding(ctx, recognizer)
			recognizerRows[i] = &speechv1.Service{Name: recognizer.Name, Settings: recognizer.Settings}
			s.detail(job, recognizerRows[i], recognizer.Setup, recognizer.Choices, speechconfig.STT, recognizer.Program)
		})
	}
	for i, talker := range talkers {
		wg.Go(func() {
			talkerStandings[i] = job.TalkerStanding(ctx, talker)
			talkerRows[i] = &speechv1.Service{Name: talker.Name}
			s.detail(job, talkerRows[i], talker.Setup, talker.Choices, speechconfig.Live, false)
		})
	}
	wg.Go(func() { speaking = job.Speaking() })
	wg.Go(func() { recognizing = job.Recognition(ctx) })
	wg.Go(func() { automatic, _, automated = job.Automatic(ctx) })
	wg.Go(func() { reader, _, read = job.AutomaticVoice() })
	wg.Go(func() { talk = job.Talking(ctx) })
	wg.Wait()
	reply := &speechv1.ServicesReply{Voice: speaking.Chosen, Recognizer: recognizing.Chosen}
	if automated {
		reply.Automatic = automatic.Name
	}
	if read {
		reply.Speaking = reader.Name
	}
	if chosen := speech.Chosen(cfg, speechconfig.LiveService); chosen != speechconfig.AutoLive {
		reply.Talker = chosen
	}
	// Automatic picks the first live voice service that is ready, in registration order.
	for i, talker := range talkers {
		if talkerStandings[i].Hindrance == nil {
			reply.Talking = talker.Name
			break
		}
	}
	for i, voice := range voices {
		offered(voiceRows[i], cfg.Profile(), voice.Title, voice.About, voice.Local, voiceStandings[i], voice.Name == speaking.Name)
		reply.Voices = append(reply.Voices, voiceRows[i])
	}
	for i, recognizer := range recognizers {
		offered(recognizerRows[i], cfg.Profile(), recognizer.Title, recognizer.About, recognizer.Local || recognizer.Program, recognizerStandings[i],
			recognizer.Name == recognizing.Name && recognizing.Hindrance == nil)
		reply.Recognizers = append(reply.Recognizers, recognizerRows[i])
	}
	for i, talker := range talkers {
		offered(talkerRows[i], cfg.Profile(), talker.Title, talker.About, false, talkerStandings[i],
			talker.Name == talk.Name && talk.Hindrance == nil && talk.Mode == speechconfig.LiveChat)
		reply.Talkers = append(reply.Talkers, talkerRows[i])
	}
	slices.SortStableFunc(reply.Voices, func(a, b *speechv1.Service) int { return boolOrder(a.Local, b.Local) })
	slices.SortStableFunc(reply.Recognizers, func(a, b *speechv1.Service) int { return boolOrder(a.Local, b.Local) })
	return reply, nil
}

// detail populates setup metadata, choices, section name, and custom program fields.
func (s *service) detail(job *speech.Job, row *speechv1.Service, given speech.Setup, picks []speech.Choices, section string, program bool) {
	cfg := job.Config
	row.Setup, row.Choices, row.Program = setup(job, given), choices(job, picks), program
	if _, ok := cfg.Section(speech.Key(section, row.Name)); ok {
		row.Section = speech.Key(section, row.Name)
	}
	if !program {
		return
	}
	programs := s.programs(section)
	_, table, ok := cfg.Setting(programs.Table)
	key := programs.Key(cfg, row.Name)
	if !ok || table.Entry == nil || key == "" {
		return
	}
	// Read raw field values so env var references remain unexpanded.
	entry := cast.ToStringMap(cfg.Stored(key))
	named := kinds()
	for _, field := range table.Entry.Fields {
		held := entry[field.Key]
		if held == nil {
			held = field.DefaultValue()
		}
		described := &configv1.Setting{Key: field.Key, Title: field.Title, Description: field.About, Help: field.Help, Kind: named[field.Kind()],
			Empty: field.Empty, Counts: field.Counts, Bounds: field.Takes(), Need: field.Need, Shown: field.Say(held)}
		if field.Options != nil {
			for _, option := range field.Options() {
				described.Options = append(described.Options, &configv1.Option{Value: option.Value, Title: option.Title, Description: option.About})
			}
		}
		if value, err := yaml.Marshal(entry[field.Key]); err == nil && entry[field.Key] != nil {
			described.Value = strings.TrimSpace(string(value))
		}
		if field.Least != nil {
			described.Least = strconv.FormatFloat(*field.Least, 'f', -1, 64)
		}
		if field.Most != nil {
			described.Most = strconv.FormatFloat(*field.Most, 'f', -1, 64)
		}
		if field.Kind() == config.Duration {
			described.Unit = field.UnitName()
		}
		if field.Entry != nil {
			described.Entry = &configv1.Entry{Noun: field.Entry.Noun}
		}
		row.Fields = append(row.Fields, described)
	}
}

// kinds maps internal config kinds to protobuf setting kinds.
var kinds = sync.OnceValue(func() map[config.Kind]configv1.Kind {
	return map[config.Kind]configv1.Kind{config.Toggle: configv1.Kind_KIND_TOGGLE, config.Number: configv1.Kind_KIND_NUMBER, config.List: configv1.Kind_KIND_LIST,
		config.Table: configv1.Kind_KIND_TABLE, config.Duration: configv1.Kind_KIND_DURATION, config.Choice: configv1.Kind_KIND_CHOICE, config.Text: configv1.Kind_KIND_TEXT}
})

// programs returns custom programs for the given config section.
func (s *service) programs(section string) speech.Programs {
	if section == speechconfig.STT {
		return s.speech.RecognitionPrograms()
	}
	return s.speech.SpeechPrograms()
}

// kind returns custom programs for the requested protobuf kind.
func (s *service) kind(kind speechv1.Kind) (speech.Programs, error) {
	switch kind {
	case speechv1.Kind_KIND_VOICE:
		return s.speech.SpeechPrograms(), nil
	case speechv1.Kind_KIND_RECOGNIZER:
		return s.speech.RecognitionPrograms(), nil
	case speechv1.Kind_KIND_TALKER:
		return speech.Programs{}, connect.NewError(connect.CodeInvalidArgument, "Live voice takes no custom programs: a live voice model "+
			"holds the whole spoken exchange. Add a program for text to speech or speech to text instead.")
	}
	return speech.Programs{}, connect.NewError(connect.CodeInvalidArgument, "Specify whether the program is for text-to-speech or speech-to-text.")
}

// refused converts a speech configuration error into a Connect error.
func refused(err error) error {
	if err == nil {
		return nil
	}
	if locked, ok := errors.AsType[*config.LockedError](err); ok {
		return connect.NewError(connect.CodePermissionDenied, locked.Error())
	}
	if ignored, ok := errors.AsType[*config.IgnoredError](err); ok {
		return connect.NewError(connect.CodeFailedPrecondition, ignored.Error())
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

func (s *service) AddProgram(ctx context.Context, request *speechv1.AddProgramRequest) (*speechv1.ProgramReply, error) {
	programs, err := s.kind(request.GetKind())
	if err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := speech.Normal(request.GetName())
	if err := programs.Add(cfg, name, request.GetCommand()); err != nil {
		return nil, refused(err)
	}
	return &speechv1.ProgramReply{Name: name}, nil
}

func (s *service) ChangeProgram(ctx context.Context, request *speechv1.ChangeProgramRequest) (*speechv1.ProgramReply, error) {
	programs, err := s.kind(request.GetKind())
	if err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := speech.Normal(request.GetName())
	if to := strings.TrimSpace(request.GetRename()); to != "" {
		chosen, err := programs.Rename(cfg, name, to)
		if err != nil {
			return nil, refused(err)
		}
		return &speechv1.ProgramReply{Name: speech.Normal(to), Chosen: chosen}, nil
	}
	var value any
	if err := yaml.Unmarshal([]byte(request.GetValue()), &value); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	if err := programs.Change(cfg, name, strings.ToLower(strings.TrimSpace(request.GetField())), value); err != nil {
		return nil, refused(err)
	}
	return &speechv1.ProgramReply{Name: name, Chosen: speech.Chosen(cfg, programs.Choice) == name}, nil
}

func (s *service) RemoveProgram(ctx context.Context, request *speechv1.RemoveProgramRequest) (*speechv1.ProgramReply, error) {
	programs, err := s.kind(request.GetKind())
	if err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := speech.Normal(request.GetName())
	chosen, err := programs.Remove(cfg, name)
	if err != nil {
		return nil, refused(err)
	}
	return &speechv1.ProgramReply{Name: name, Chosen: chosen}, nil
}

// Microphones lists audio input devices on the server host.
func (s *service) Microphones(context.Context, *speechv1.MicrophonesRequest) (*speechv1.MicrophonesReply, error) {
	found, err := voice.Microphones()
	if err != nil {
		return &speechv1.MicrophonesReply{Error: err.Error()}, nil
	}
	reply := &speechv1.MicrophonesReply{}
	for _, m := range found {
		reply.Microphones = append(reply.Microphones, &speechv1.Microphone{Name: m.Name, Host: m.Host, Default: m.Default, Value: m.Value})
	}
	return reply, nil
}

// rank returns the sort key for recognizer priority, placing 0 last.
func rank(n int) int {
	if n == 0 {
		return 1 << 20
	}
	return n
}

func (s *service) Values(ctx context.Context, request *speechv1.ValuesRequest) (*speechv1.ValuesReply, error) {
	job, err := s.job(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	var given []speech.Choices
	switch request.GetKind() {
	case speechv1.Kind_KIND_VOICE:
		if voice, ok := s.speech.Voice(job.Config, request.GetService()); ok {
			given = voice.Choices
		}
	case speechv1.Kind_KIND_RECOGNIZER:
		if recognizer, ok := s.speech.Recognizer(job.Config, request.GetService()); ok {
			given = recognizer.Choices
		}
	case speechv1.Kind_KIND_TALKER:
		if talker, ok := s.speech.Talker(job.Config, request.GetService()); ok {
			given = talker.Choices
		}
	}
	for _, c := range given {
		if c.Setting != request.GetSetting() {
			continue
		}
		// Fetching choices may query a remote service or catalog.
		bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		picks, err := c.List(bounded, job)
		reply := &speechv1.ValuesReply{}
		if err != nil {
			reply.Error = clean(job.Config.Profile(), err.Error())
		}
		for _, pick := range picks {
			reply.Values = append(reply.Values, &speechv1.Value{Value: pick.Value, Title: pick.Title, About: pick.About})
		}
		return reply, nil
	}
	return nil, connect.NewError(connect.CodeNotFound, clean(job.Config.Profile(), request.GetService()+" does not provide choices for "+
		request.GetSetting()+"."))
}

// Choose selects the active voice, speech-to-text service, or live voice service for a profile, or Automatic when empty.
func (s *service) Choose(ctx context.Context, request *speechv1.ChooseRequest) (*speechv1.ChooseResponse, error) {
	var choose func(*config.Config, string) (string, error)
	switch request.GetKind() {
	case speechv1.Kind_KIND_VOICE:
		choose = s.speech.ChooseVoice
	case speechv1.Kind_KIND_RECOGNIZER:
		choose = s.speech.ChooseRecognizer
	case speechv1.Kind_KIND_TALKER:
		choose = s.speech.ChooseTalker
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, "Specify whether to choose a voice, speech-to-text service, or live voice service.")
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	chosen, err := choose(cfg, request.GetService())
	if err != nil {
		return nil, refused(err)
	}
	return &speechv1.ChooseResponse{Service: chosen}, nil
}

// SetWake updates wake_word.provider, wake_word.phrase, or both for a profile.
func (s *service) SetWake(ctx context.Context, request *speechv1.SetWakeRequest) (*speechv1.SetWakeResponse, error) {
	if request.Provider == nil && request.Phrase == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Specify a wake word engine, a wake phrase, or both.")
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	provider, phrase, err := s.speech.SetWake(cfg, request.Provider, request.Phrase)
	if err != nil {
		return nil, refused(err)
	}
	return &speechv1.SetWakeResponse{Provider: provider, Phrase: phrase}, nil
}

// boolOrder sorts true values before false.
func boolOrder(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	}
	return 1
}
