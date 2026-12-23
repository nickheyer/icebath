// Package server implements the speech Connect RPC service.
package server

import (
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

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/voice"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/audio"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/vad"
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
	srv      *server.Server
	config   *config.Config
	speech   *speech.Speech
	profiles *profile.Profiles
	// approvals prompts for user confirmation before voice actions install packages.
	approvals *approvals.Approvals
	// voice runs the wake-word listener of this computer and voice mode.
	voice *voice.Voice

	mu sync.Mutex
	// lives tracks active live transcription sessions by ID.
	lives map[string]*live

	// Answers of the requests that carried a request ID
	transcribed server.Receipts[*speechv1.Transcript]
	conversed   server.Receipts[*speechv1.ConverseReply]
	added       server.Receipts[*speechv1.ProgramReply]
	changed     server.Receipts[*speechv1.ProgramReply]
	removed     server.Receipts[*speechv1.ProgramReply]
	disarmed    server.Receipts[*speechv1.WakeReply]
}

// listenIdle is how long a live transcription waits for the next Feed before it closes, so a client that opens a session and stops feeding
// it does not hold the service connection open.
const listenIdle = time.Minute

// live tracks one active streaming transcription session.
type live struct {
	session speech.Live
	// whole is set for a session that transcribes the whole recording once the audio ends
	whole    bool
	resample *speech.Resampler
	partials chan string
	final    chan speech.Transcript
	ended    sync.Once
	// fed signals each Feed, which keeps the session from closing as idle.
	fed chan struct{}
	// finishing is set once the client ended or cancelled the audio, after which only the final transcript is awaited.
	finishing atomic.Bool
	// speaking is the text the client plays aloud while it streams, for the echo check of the final transcript
	mu       sync.Mutex
	speaking strings.Builder
	// The server's own endpointing when Listen asked for it: the detector, the 30 ms framer, the audio clock and the end it heard
	endpointer *vad.Endpointer
	framer     *audio.Blocks
	clock      int
	epoch      time.Time
	heardEnd   chan struct{}
	endOnce    sync.Once
}

// Register registers SpeechService, which reads the wake-word listener and voice mode of vo.
func Register(srv *server.Server, cfg *config.Config, sp *speech.Speech, pr *profile.Profiles, ap *approvals.Approvals, vo *voice.Voice) {
	srv.Register(&service{srv: srv, config: cfg, speech: sp, profiles: pr, approvals: ap, voice: vo, lives: map[string]*live{}})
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
		speechv1connect.SpeechServiceInstallEngineProcedure: server.CanLower,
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
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.voice.Settings(ctx, cfg, here(ctx)), nil
}

// hindrance converts a speech.Hindrance into its protobuf representation, removing credentials a service may have echoed into its cause.
func hindrance(profile string, h *speech.Hindrance) *speechv1.Hindrance {
	return voice.Hindrance(profile, h)
}

// asking creates a speech job that prompts for approval before installing packages. The prompt is tagged with the surface the caller
// names, else the client kind its window declared, else surface.Unstated.
func (s *service) asking(ctx context.Context, name, session, surface string) (context.Context, *speech.Job, *speechv1.Install, error) {
	cfg, err := server.Profile(ctx, s.config, name)
	if err != nil {
		return ctx, nil, nil, err
	}
	source := s.srv.Caller(ctx, surface).Stamp()
	refused := &speechv1.Install{}
	ctx = packages.WithConsent(ctx, func(ctx context.Context, program, about string) error {
		err := errors.New("Install " + program + " with /programs install " + program + ".")
		if session != "" && s.approvals != nil {
			err = s.approvals.Gate(ctx, approvals.Context{Session: session, Config: cfg, Source: source},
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
	ctx, job, refused, err := s.asking(ctx, request.GetProfile(), request.GetSession(), request.GetSurface())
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
	return voice.Clean(profile, text)
}

// transcript converts a transcription result of cfg's profile, removing credentials from its error text and marking a stop phrase.
func transcript(cfg *config.Config, t speech.Transcript) *speechv1.Transcript {
	return &speechv1.Transcript{Success: t.Success, Text: t.Text, Error: clean(cfg.Profile(), t.Error), Provider: t.Provider, NoSpeech: t.NoSpeech,
		Filtered: t.Filtered, Segments: int32(t.Segments), Kind: t.Kind,
		StopPhrase: t.Success && speech.StopPhrase(speech.StopPhrases(cfg), t.Text)}
}

func (s *service) Transcribe(ctx context.Context, request *speechv1.TranscribeRequest) (*speechv1.Transcript, error) {
	ctx, job, refused, err := s.asking(ctx, request.GetProfile(), request.GetSession(), request.GetSurface())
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
	scope := job.Config.Profile() + "\x00" + request.GetSession()
	return s.transcribed.Once(ctx, scope, request.GetRequestId(), func() (*speechv1.Transcript, error) {
		dir, err := os.MkdirTemp(job.Scratch(), "icebath-recording-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "recording."+format)
		if err := os.WriteFile(path, request.GetAudio(), 0o600); err != nil {
			return nil, err
		}
		// A transcription once begun runs to its end, so a request sent again after a lost connection reads its transcript.
		heard := transcript(job.Config, job.Recording(context.WithoutCancel(ctx), path))
		// Disable voice mode in the client if a required package installation was declined.
		if refused.GetProgram() != "" {
			heard.Install = refused
		}
		return heard, nil
	})
}

func (s *service) Listen(ctx context.Context, request *speechv1.ListenRequest, out speechv1connect.SpeechServiceListenServerStream) error {
	ctx, job, refused, err := s.asking(ctx, request.GetProfile(), request.GetSession(), request.GetSurface())
	if err != nil {
		return err
	}
	l := &live{partials: make(chan string, 64), final: make(chan speech.Transcript, 1), fed: make(chan struct{}, 1), heardEnd: make(chan struct{})}
	l.speaking.WriteString(request.GetSpeaking())
	if request.GetEndpoint() {
		cfg := job.Config
		limits := vad.DefaultLimits()
		limits.Threshold = float64(cfg.GetInt(speechconfig.SilenceThreshold))
		limits.Silence, limits.Max = cfg.GetDuration(speechconfig.SilenceDuration), cfg.GetDuration(speechconfig.MaxRecording)
		l.epoch = time.Now()
		l.endpointer, l.framer = vad.NewEndpointer(limits, l.epoch), audio.NewBlocks(vad.Frame)
	}
	session, name, err := job.Listen(ctx, func(text string) {
		select {
		case l.partials <- text:
		default:
		}
	})
	if err == nil && session == nil {
		// A recognizer that does not stream, or a live session that could not open, transcribes the whole recording once the audio ends.
		session, name, err = job.Gather(ctx)
		l.whole = true
	}
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, clean(job.Config.Profile(), err.Error()))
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
	// Signal end-of-speech once, when the recognizer supports endpointing or the server endpoints the audio itself.
	var ended, endpointed <-chan struct{}
	if recognizer, ok := session.(speech.Endpointed); ok {
		ended = recognizer.Ended()
	}
	if l.endpointer != nil {
		endpointed = l.heardEnd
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
			return out.Send(&speechv1.Heard{Event: &speechv1.Heard_Final{Final: transcript(job.Config, stopped)}})
		case text := <-l.partials:
			if err := out.Send(&speechv1.Heard{Event: &speechv1.Heard_Partial{Partial: text}}); err != nil {
				return err
			}
		case <-ended:
			ended, endpointed = nil, nil
			if err := out.Send(&speechv1.Heard{Event: &speechv1.Heard_Ended{Ended: true}}); err != nil {
				return err
			}
		case <-endpointed:
			ended, endpointed = nil, nil
			if err := out.Send(&speechv1.Heard{Event: &speechv1.Heard_Ended{Ended: true}}); err != nil {
				return err
			}
		case final := <-l.final:
			heard := transcript(job.Config, job.Spoken(final))
			// Disable voice mode in the client if a required package installation was declined.
			if refused.GetProgram() != "" {
				heard.Install = refused
			}
			l.mu.Lock()
			spoken := l.speaking.String()
			l.mu.Unlock()
			if heard.GetSuccess() && strings.TrimSpace(spoken) != "" && vad.Echo(heard.GetText(), spoken, 0) {
				heard.Text, heard.Echo, heard.StopPhrase = "", true, false
			}
			return out.Send(&speechv1.Heard{Event: &speechv1.Heard_Final{Final: heard}})
		}
	}
}

// endpoint feeds 16 kHz PCM to the session's own endpointing, when Listen asked for it, and marks the end of speech it hears.
func (l *live) endpoint(pcm []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.endpointer == nil {
		return
	}
	for _, frame := range l.framer.Push(vad.Samples(pcm)) {
		l.clock++
		if l.endpointer.Feed(frame, l.epoch.Add(time.Duration(l.clock)*vad.FrameMS*time.Millisecond)) == vad.Ended {
			l.endOnce.Do(func() { close(l.heardEnd) })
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
		l.endpoint(pcm)
	}
	if more := request.GetSpeaking(); more != "" {
		l.mu.Lock()
		l.speaking.WriteString(" " + more)
		l.mu.Unlock()
	}
	if request.GetEnd() {
		// A recognizer that transcribes the whole recording takes as long as the transcription does unless the client bounds it.
		timeout := request.GetTimeout()
		if timeout <= 0 && !l.whole {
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
	s.engines(cfg, reply)
	return reply, nil
}

// engines lists the wake-word engines with their standing on the server's computer, the configured one and the one Automatic picks.
func (s *service) engines(cfg *config.Config, reply *speechv1.ServicesReply) {
	model := s.speech.WakeModel(cfg, nil)
	if provider := speech.Normal(cfg.GetString(speechconfig.WakeProvider)); provider != speechconfig.AutoWake {
		reply.Engine = provider
	}
	if automatic, ok := s.speech.WakeEngine(cfg, speechconfig.AutoWake, model); ok {
		reply.Waking = automatic.Name
	}
	used, _ := s.speech.WakeEngine(cfg, cfg.GetString(speechconfig.WakeProvider), model)
	for _, st := range s.speech.EngineStandings(cfg) {
		e := st.Engine
		row := &speechv1.WakeEngine{Name: e.Name, Title: e.Title, About: e.About, State: st.State, Cause: clean(cfg.Profile(), st.Cause),
			Fix: st.Fix, Supported: st.Supported, Installed: st.Installed, Keyed: st.Keyed, ModelNeeded: st.ModelNeeded, Model: st.Model,
			KeyEnv: e.KeyEnv, KeyLink: e.KeyLink, ModelSetting: e.Model, Fetches: e.Fetch != nil, Extra: e.Extra, InUse: e.Name == used.Name,
			Open: e.Open, Ready: st.Ready, Aliases: e.Aliases}
		if _, ok := cfg.Section(speech.Key(speechconfig.Wake, e.Name)); ok {
			row.Section = speech.Key(speechconfig.Wake, e.Name)
		}
		reply.Engines = append(reply.Engines, row)
	}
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
	scope := cfg.Profile() + "\x00" + request.GetKind().String() + "\x00" + name
	return s.added.Once(ctx, scope, request.GetRequestId(), func() (*speechv1.ProgramReply, error) {
		if err := programs.Add(cfg, name, request.GetCommand()); err != nil {
			return nil, refused(err)
		}
		return &speechv1.ProgramReply{Name: name}, nil
	})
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
	scope := cfg.Profile() + "\x00" + request.GetKind().String() + "\x00" + name
	return s.changed.Once(ctx, scope, request.GetRequestId(), func() (*speechv1.ProgramReply, error) {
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
	})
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
	scope := cfg.Profile() + "\x00" + request.GetKind().String() + "\x00" + name
	return s.removed.Once(ctx, scope, request.GetRequestId(), func() (*speechv1.ProgramReply, error) {
		chosen, err := programs.Remove(cfg, name)
		if err != nil {
			return nil, refused(err)
		}
		return &speechv1.ProgramReply{Name: name, Chosen: chosen}, nil
	})
}

// devices resolves the selector a device setting of cfg holds: the value in force, the value as written, and the title the warnings
// name it by.
func devices(cfg *config.Config, key string) (held, written, title string) {
	held = strings.TrimSpace(cfg.GetString(key))
	written = strings.TrimSpace(cast.ToString(cfg.Written(key)))
	title = key
	if _, setting, ok := cfg.Setting(key); ok && setting.Title != "" {
		title = setting.Title + " (" + key + ")"
	}
	return held, written, title
}

// Microphones lists the microphones of the server's computer and marks the one the profile's microphone setting picks.
func (s *service) Microphones(ctx context.Context, request *speechv1.MicrophonesRequest) (*speechv1.MicrophonesReply, error) {
	key := speechconfig.WakeInput
	if request.GetSetting() == speechconfig.HereInput {
		key = speechconfig.HereInput
	} else if setting := request.GetSetting(); setting != "" && setting != speechconfig.WakeInput {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Microphones resolves wake_word.input_device or voice.here.input_device, not "+
			setting+".")
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	found, err := voice.Microphones()
	if err != nil {
		return &speechv1.MicrophonesReply{Error: err.Error()}, nil
	}
	held, written, title := devices(cfg, key)
	needs := "Wake word detection"
	if key == speechconfig.HereInput {
		needs = "Voice mode on this computer"
	}
	picked := voice.Select(found, held, written, title, needs)
	reply := &speechv1.MicrophonesReply{Selector: held, Warning: picked.Warning}
	for i, m := range found {
		reply.Microphones = append(reply.Microphones, &speechv1.Microphone{Name: m.Name, Host: m.Host, Default: m.Default, Value: m.Value,
			Selected: i == picked.At})
	}
	return reply, nil
}

// Speakers lists the speakers of the server's computer and marks the one voice.here.output_device picks.
func (s *service) Speakers(ctx context.Context, request *speechv1.SpeakersRequest) (*speechv1.SpeakersReply, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	found, err := voice.Speakers()
	if err != nil {
		return &speechv1.SpeakersReply{Error: err.Error()}, nil
	}
	held, written, title := devices(cfg, speechconfig.HereOutput)
	picked := voice.Select(found, held, written, title, "Voice mode on this computer")
	reply := &speechv1.SpeakersReply{Selector: held, Warning: picked.Warning}
	for i, d := range found {
		reply.Speakers = append(reply.Speakers, &speechv1.Speaker{Name: d.Name, Host: d.Host, Default: d.Default, Value: d.Value,
			Selected: i == picked.At})
	}
	return reply, nil
}

// Environment reports whether the server's computer can record and play sound and how to fix what keeps it from doing so.
func (s *service) Environment(context.Context, *speechv1.EnvironmentRequest) (*speechv1.EnvironmentReply, error) {
	env := audio.Detect()
	reply := &speechv1.EnvironmentReply{Available: env.Available, Notices: env.Notices, Portaudio: env.PortAudio, Input: env.Input,
		Output: env.Output, Players: env.Players, Termux: env.Termux, Wsl: env.WSL, Ssh: env.SSH, Container: env.Container,
		Forwarded: env.Forwarded}
	for _, p := range env.Problems {
		reply.Problems = append(reply.Problems, &speechv1.Problem{Cause: p.Cause, Fix: p.Fix, Detail: p.Detail})
	}
	return reply, nil
}

// InstallEngine installs what a wake-word engine needs, streaming each step: its Python package set, then its model download.
func (s *service) InstallEngine(ctx context.Context, request *speechv1.InstallEngineRequest,
	out speechv1connect.SpeechServiceInstallEngineServerStream) error {
	ctx, job, refused, err := s.asking(ctx, request.GetProfile(), request.GetSession(), request.GetSurface())
	if err != nil {
		return err
	}
	cfg := job.Config
	var sent error
	_, failure := voice.InstallEngine(ctx, s.speech, s.profiles, cfg, request.GetEngine(), func(text string) {
		if sent == nil {
			sent = out.Send(&speechv1.InstallEngineEvent{Event: &speechv1.InstallEngineEvent_Step{Step: clean(cfg.Profile(), text)}})
		}
	})
	if sent != nil {
		return sent
	}
	if refused.GetProgram() != "" {
		if err := out.Send(&speechv1.InstallEngineEvent{Event: &speechv1.InstallEngineEvent_Install{Install: refused}}); err != nil {
			return err
		}
	}
	if failure != nil {
		return out.Send(&speechv1.InstallEngineEvent{Event: &speechv1.InstallEngineEvent_Error{Error: strs.Full(clean(cfg.Profile(),
			failure.Error()))}})
	}
	return out.Send(&speechv1.InstallEngineEvent{Event: &speechv1.InstallEngineEvent_Done{Done: true}})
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
