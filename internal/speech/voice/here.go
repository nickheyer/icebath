package voice

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/portaudio"
	"github.com/lotekrelay/icebath/v2/pkg/audio"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/vad"
)

// ErrHereOwned is why voice mode here cannot start while another icebath server on this computer runs it.
var ErrHereOwned = errors.New("Another icebath server on this computer already runs voice mode on its microphone and speakers.")

// Here runs voice mode on the microphone and speakers of this computer: the always-listening assistant, which needs no client. It
// records with its own capture, plays the reply and its cue tones on its own player, and is one conversation the clients can watch
// and push controls into.
type Here struct {
	voice *Voice
	// kick wakes the goroutine that follows the settings
	kick chan struct{}

	mu  sync.Mutex
	run *hereRun
	// problem is why the last start by the settings failed, with the settings it failed for, so the same settings are not tried again
	problem, failed string
	// stopped holds the settings of a run that a stop phrase or a failure ended, which the settings follower does not start again
	stopped string
	// persisted is whether the last StartHere or StopHere wrote voice.here.enabled
	persisted bool
	closed    bool
	follow    func()
}

// hereRun is one run of voice mode here.
type hereRun struct {
	profile      string
	cfg          *config.Config
	spec         string
	auto         bool
	trigger      speechv1.Trigger
	input        Device
	output       Device
	conversation *Conversation
	stream       *Stream
	capture      audio.Capture
	player       *audio.Player
	release      func()
	stop         context.CancelFunc
	done         chan struct{}
	// thinking stops the thinking tones while they play
	thinking chan struct{}
	// speaker orders what goes to the player, reply clips, cue tones and cuts, and finish is what the reply clip open in the player tells
	// once it ended, nil while none is open
	speaker sync.Mutex
	finish  func(time.Duration, bool)
	// sounding tells the conversation how much of each sentence of the reply sounded
	sounding *sounding
}

// sounding follows the sentences of a reply as the speaker plays them and tells how much of each sounded: while it plays, with all clips
// of the sentence added up, and done once the sentence sounded to its end, in the order the sentences play. A sentence a clip of which
// stopped before its end is told with what sounded and not done.
type sounding struct {
	take func(*speechv1.Played)
	mu   sync.Mutex
	// sentences are the sentences not told done yet, in order
	sentences map[int32]*sounded
	order     []int32
}

// sounded is a sentence of the reply as it plays: how much of each of its clips sounded, how many of them still play, whether its last
// audio arrived, whether a clip of it stopped short, how much of it was told, and whether a cut dropped it.
type sounded struct {
	index    int32
	clips    []time.Duration
	playing  int
	complete bool
	short    bool
	told     time.Duration
	dropped  bool
}

// newSounding returns the accounting of a reply's playback that tells take.
func newSounding(take func(*speechv1.Played)) *sounding {
	return &sounding{take: take, sentences: map[int32]*sounded{}}
}

// sentence returns the sentence index, following it from now on if it is new. s.mu is held.
func (s *sounding) sentence(index int32) *sounded {
	if found := s.sentences[index]; found != nil {
		return found
	}
	sentence := &sounded{index: index}
	s.sentences[index] = sentence
	s.order = append(s.order, index)
	return sentence
}

// clip follows a clip of sentence index that starts to play, and returns what the player tells about it: how much of it sounded while
// it plays, and once it ended.
func (s *sounding) clip(index int32) (progress func(time.Duration), finish func(time.Duration, bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sentence := s.sentence(index)
	at := len(sentence.clips)
	sentence.clips = append(sentence.clips, 0)
	sentence.playing++
	progress = func(played time.Duration) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if sentence.dropped {
			return
		}
		sentence.clips[at] = max(sentence.clips[at], played)
		if total := sentence.total(); total > sentence.told {
			sentence.told = total
			s.take(&speechv1.Played{Sentence: index, Ms: total.Milliseconds()})
		}
	}
	finish = func(played time.Duration, cut bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if sentence.dropped {
			return
		}
		sentence.clips[at] = played
		sentence.playing--
		sentence.short = sentence.short || cut
		s.flush()
	}
	return progress, finish
}

// failed marks sentence index as not sounded to its end, because a clip of it could not start.
func (s *sounding) failed(index int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sentence(index).short = true
}

// complete marks that the last audio of sentence index arrived, and tells every sentence that ended, in order.
func (s *sounding) complete(index int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sentence(index).complete = true
	s.flush()
}

// flush tells, in order, each sentence whose last audio arrived and whose clips all ended: done when they sounded to their ends, else
// with what sounded. s.mu is held.
func (s *sounding) flush() {
	for len(s.order) > 0 {
		sentence := s.sentences[s.order[0]]
		if !sentence.complete || sentence.playing > 0 {
			return
		}
		s.take(&speechv1.Played{Sentence: sentence.index, Ms: sentence.total().Milliseconds(), Done: !sentence.short})
		delete(s.sentences, sentence.index)
		s.order = s.order[1:]
	}
}

// drop forgets the reply: the conversation cut it and takes no more reports of it.
func (s *sounding) drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sentence := range s.sentences {
		sentence.dropped = true
	}
	clear(s.sentences)
	s.order = nil
}

// total returns how much of the sentence sounded, all its clips added up.
func (s *sounded) total() time.Duration {
	var total time.Duration
	for _, played := range s.clips {
		total += played
	}
	return total
}

// triggerOf returns the trigger voice.here.trigger names.
func triggerOf(value string) speechv1.Trigger {
	switch speech.Normal(value) {
	case speechconfig.HereOpen:
		return speechv1.Trigger_TRIGGER_OPEN
	case speechconfig.HerePush:
		return speechv1.Trigger_TRIGGER_PUSH
	}
	return speechv1.Trigger_TRIGGER_WAKE_SERVER
}

// hereSpec fingerprints the settings a run of voice mode here starts with, so a change to one of them starts it again.
func hereSpec(cfg *config.Config, request *speechv1.HereStartRequest) string {
	trigger := request.GetTrigger()
	if trigger == speechv1.Trigger_TRIGGER_UNSPECIFIED {
		trigger = triggerOf(cfg.GetString(speechconfig.HereTrigger))
	}
	settings := speech.WakeSettings(cfg)
	var wake []string
	for _, key := range slices.Sorted(maps.Keys(settings)) {
		wake = append(wake, key+"="+settings[key])
	}
	return strings.Join([]string{cfg.Profile(), trigger.String(), cmp.Or(request.GetSessionId(), cfg.GetString(speechconfig.HereSession)),
		cmp.Or(request.GetInputDevice(), cfg.GetString(speechconfig.HereInput)), cmp.Or(request.GetOutputDevice(),
			cfg.GetString(speechconfig.HereOutput)), fmt.Sprint(cfg.GetBool(speechconfig.WakeEnabled)), speech.WakePhrase(cfg),
		cfg.GetString(speechconfig.WakeSurface), strings.Join(wake, "\x00")}, "\x01")
}

// serve starts voice mode here as the settings say and follows them until ctx ends or voice mode closes.
func (h *Here) serve(ctx context.Context) {
	h.mu.Lock()
	if h.closed || h.follow != nil {
		h.mu.Unlock()
		return
	}
	h.follow = h.voice.config.FollowProfiles(func() { signal(h.kick) })
	h.mu.Unlock()
	signal(h.kick)
	go func() {
		for {
			select {
			case <-h.kick:
				h.reconcile(ctx)
			case <-ctx.Done():
				return
			case <-h.voice.life.Done():
				return
			}
		}
	}()
}

// wanted returns the config of the first profile, the active one first, whose voice.here.enabled is on, or nil when none is.
func (h *Here) wanted() *config.Config {
	names := []string{h.voice.config.Profile()}
	if h.voice.profiles != nil {
		if listed, err := h.voice.profiles.List(); err == nil {
			names = append(names, listed...)
		}
	}
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		cfg, err := h.voice.speech.Profile(name)
		if err == nil && cfg.GetBool(speechconfig.HereEnabled) {
			return cfg
		}
	}
	return nil
}

// reconcile starts, restarts or stops the run that the settings asked for, leaving a run a client started alone.
func (h *Here) reconcile(ctx context.Context) {
	want := h.wanted()
	h.mu.Lock()
	run := h.run
	spec := ""
	if want != nil {
		spec = hereSpec(want, nil)
	}
	switch {
	case h.closed:
		h.mu.Unlock()
		return
	case run != nil && !run.auto:
		h.mu.Unlock()
		return
	case run != nil && want == nil:
		h.mu.Unlock()
		h.end(run)
		return
	case run != nil && run.spec == spec:
		h.mu.Unlock()
		return
	case want == nil || spec == h.failed || spec == h.stopped:
		h.mu.Unlock()
		if run != nil {
			h.end(run)
		}
		return
	}
	h.mu.Unlock()
	if run != nil {
		h.end(run)
	}
	if _, err := h.launch(ctx, want, &speechv1.HereStartRequest{}, true); err != nil {
		log.Warn().Str("profile", want.Profile()).Err(err).Msg("Voice mode on this computer did not start")
		h.mu.Lock()
		h.problem, h.failed = err.Error(), spec
		h.mu.Unlock()
	}
}

// Start starts voice mode here for cfg's profile with the values of request, after stopping a run in progress. persist turns
// voice.here.enabled on and saves the values, so voice mode here starts with the server.
func (h *Here) Start(ctx context.Context, cfg *config.Config, request *speechv1.HereStartRequest) (*speechv1.HereState, error) {
	persisted := false
	if request.GetPersist() {
		for key, value := range map[string]string{speechconfig.HereSession: request.GetSessionId(), speechconfig.HereInput: request.GetInputDevice(),
			speechconfig.HereOutput: request.GetOutputDevice()} {
			if value == "" {
				continue
			}
			if err := cfg.Change(key, value); err != nil {
				return nil, err
			}
		}
		if trigger := request.GetTrigger(); trigger != speechv1.Trigger_TRIGGER_UNSPECIFIED {
			value := speechconfig.HereWake
			switch trigger {
			case speechv1.Trigger_TRIGGER_OPEN:
				value = speechconfig.HereOpen
			case speechv1.Trigger_TRIGGER_PUSH:
				value = speechconfig.HerePush
			}
			if err := cfg.Change(speechconfig.HereTrigger, value); err != nil {
				return nil, err
			}
		}
		if err := cfg.Change(speechconfig.HereEnabled, true); err != nil {
			return nil, err
		}
		persisted = true
	}
	h.mu.Lock()
	run := h.run
	h.stopped, h.failed, h.problem = "", "", ""
	h.mu.Unlock()
	if run != nil {
		h.end(run)
	}
	if _, err := h.launch(ctx, cfg, request, request.GetPersist()); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.persisted = persisted
	h.mu.Unlock()
	return h.State(ctx, cfg), nil
}

// Stop stops voice mode here. persist also turns voice.here.enabled off in the profile it ran on.
func (h *Here) Stop(ctx context.Context, persist bool) (*speechv1.HereState, error) {
	h.mu.Lock()
	run := h.run
	h.mu.Unlock()
	cfg := h.voice.config
	if run != nil {
		cfg = run.cfg
		h.end(run)
	}
	persisted := false
	if persist && cfg.GetBool(speechconfig.HereEnabled) {
		if err := cfg.Change(speechconfig.HereEnabled, false); err != nil {
			return nil, err
		}
		persisted = true
	}
	h.mu.Lock()
	h.persisted = persisted
	h.mu.Unlock()
	return h.State(ctx, cfg), nil
}

// launch opens the devices and the conversation of a run and starts pumping audio and events between them.
func (h *Here) launch(ctx context.Context, cfg *config.Config, request *speechv1.HereStartRequest, auto bool) (*hereRun, error) {
	trigger := request.GetTrigger()
	if trigger == speechv1.Trigger_TRIGGER_UNSPECIFIED {
		trigger = triggerOf(cfg.GetString(speechconfig.HereTrigger))
	}
	session, sessions := strings.TrimSpace(request.GetSessionId()), SessionsWake
	if session == "" {
		switch setting := strings.TrimSpace(cfg.GetString(speechconfig.HereSession)); speech.Normal(setting) {
		case speechconfig.HereNew:
			sessions = SessionsNew
		case speechconfig.HereLast:
			sessions = SessionsKeep
		case speechconfig.HereAuto, "":
		default:
			session, sessions = setting, SessionsKeep
		}
	} else {
		sessions = SessionsKeep
	}
	input := cmp.Or(strings.TrimSpace(request.GetInputDevice()), strings.TrimSpace(cfg.GetString(speechconfig.HereInput)))
	output := cmp.Or(strings.TrimSpace(request.GetOutputDevice()), strings.TrimSpace(cfg.GetString(speechconfig.HereOutput)))
	capture, err := audio.OpenMicrophone(selector(input))
	if err != nil {
		return nil, err
	}
	if !capture.Live() && trigger != speechv1.Trigger_TRIGGER_PUSH {
		return nil, errors.New("This computer records only whole recordings, through Termux:API, so voice mode here can only start with " +
			"begin and end controls from a client. Set voice.here.trigger to push.")
	}
	release, ok, err := fsx.TryLock(filepath.Join(h.voice.speech.Dir(), "runtime", "voice-here.lock"))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrHereOwned
	}
	runCtx, stop := context.WithCancel(h.voice.life)
	run := &hereRun{profile: cfg.Profile(), cfg: cfg, spec: hereSpec(cfg, request), auto: auto, trigger: trigger, capture: capture,
		release: release, stop: stop, done: make(chan struct{})}
	run.input = describe(selector(input), portaudio.Input, nil)
	run.output = describe(selector(output), portaudio.Output, nil)
	var blocks <-chan []int16
	if capture.Live() {
		if blocks, err = capture.Start(runCtx); err != nil {
			stop()
			release()
			return nil, err
		}
	}
	run.player = audio.NewPlayer(selector(output), nil)
	run.sounding = newSounding(func(played *speechv1.Played) {
		run.conversation.Take(&speechv1.DuplexRequest{Part: &speechv1.DuplexRequest_Played{Played: played}})
	})
	speak := true
	start := &speechv1.VoiceStart{Profile: cfg.Profile(), SessionId: session, Trigger: trigger, Speak: &speak, ReportsPlayback: true,
		Input:  &speechv1.AudioFormat{Encoding: speechv1.Encoding_ENCODING_PCM_S16LE, SampleRate: vad.Rate, Channels: 1},
		Output: []*speechv1.AudioFormat{{Encoding: speechv1.Encoding_ENCODING_PCM_S16LE}, {Encoding: speechv1.Encoding_ENCODING_FILE}}}
	var recorded func() []int16
	if !capture.Live() {
		recorded = func() []int16 { return drain(capture) }
	}
	c, stream, err := Open(Options{Speech: h.voice.speech, Host: h.voice.host, Registry: h.voice.open, Profiles: h.voice.profiles,
		Approvals: h.voice.approvals, Config: cfg, Start: start, Surface: speech.HereSurface, Caller: runCtx, Life: runCtx, Here: true,
		Sessions: sessions, Source: run.input, Recorded: recorded})
	if err != nil {
		capture.Stop()
		run.player.Close()
		stop()
		release()
		return nil, err
	}
	run.conversation, run.stream = c, stream
	h.mu.Lock()
	h.run = run
	h.mu.Unlock()
	log.Info().Str("profile", run.profile).Str("trigger", trigger.String()).Msg("Voice mode on this computer started")
	var pumps sync.WaitGroup
	if blocks != nil {
		pumps.Go(func() { h.hear(run, blocks) })
	}
	pumps.Go(func() { h.play(runCtx, run) })
	go func() {
		pumps.Wait()
		close(run.done)
	}()
	return run, nil
}

// drain stops a capture that is not live and returns every sample it delivers.
func drain(capture audio.Capture) []int16 {
	blocks, err := capture.Start(context.Background())
	if err != nil {
		return nil
	}
	capture.Stop()
	var samples []int16
	for block := range blocks {
		samples = append(samples, block...)
	}
	return samples
}

// hear passes the microphone to the conversation until the capture ends. A microphone that fails ends voice mode here.
func (h *Here) hear(run *hereRun, blocks <-chan []int16) {
	for block := range blocks {
		run.conversation.Hear(block)
	}
	if err := run.capture.Err(); err != nil {
		run.conversation.Fail(speechv1.EndReason_END_REASON_FAILED, "The microphone of this computer stopped: "+strs.Full(err.Error()))
	}
}

// play plays the conversation's reply audio and cue tones on the speaker, reports how far each sentence played, and ends the run when
// the conversation ends.
func (h *Here) play(ctx context.Context, run *hereRun) {
	defer h.ended(run)
	stage := speechv1.VoiceStage_VOICE_STAGE_UNSPECIFIED
	for {
		e, ok := run.stream.Next(ctx)
		if !ok {
			return
		}
		switch part := e.GetEvent().(type) {
		case *speechv1.DuplexEvent_State:
			next := part.State.GetStage()
			if !run.capture.Live() && hearing(next) && !hearing(stage) {
				// A capture that records whole recordings starts when listening starts, and the conversation stops it.
				if _, err := run.capture.Start(ctx); err != nil {
					run.conversation.Fail(speechv1.EndReason_END_REASON_FAILED, strs.Full(err.Error()))
				}
			}
			h.cue(ctx, run, stage, next)
			stage = next
		case *speechv1.DuplexEvent_Audio:
			run.sound(part.Audio)
		case *speechv1.DuplexEvent_Cut:
			run.cut()
		case *speechv1.DuplexEvent_Ended:
			if reason := part.Ended.GetReason(); reason != speechv1.EndReason_END_REASON_STOPPED {
				h.mu.Lock()
				h.stopped = run.spec
				if failure := part.Ended.GetError(); failure != "" {
					h.problem = failure
				}
				h.mu.Unlock()
			}
			return
		}
	}
}

// sound plays one chunk of reply audio. Each clip tells the conversation how much of its sentence sounded while it plays, and the
// sentence is told done once all its clips sounded to their ends.
func (r *hereRun) sound(a *speechv1.ReplyAudio) {
	r.speaker.Lock()
	defer r.speaker.Unlock()
	sentence := a.GetSentence()
	if format := a.GetFormat(); format != nil {
		// A new clip: the clip before it, of the same sentence, ends here.
		r.endClip()
		var err error
		if format.GetEncoding() == speechv1.Encoding_ENCODING_FILE {
			err = r.player.Clip(format.GetContainer(), 0)
		} else {
			err = r.player.Clip("pcm", int(format.GetSampleRate()))
		}
		if err != nil {
			log.Debug().Err(err).Msg("Voice mode on this computer could not start a clip")
			r.sounding.failed(sentence)
		} else {
			var progress func(time.Duration)
			progress, r.finish = r.sounding.clip(sentence)
			r.player.Follow(progress)
		}
	}
	if len(a.GetData()) > 0 && r.finish != nil {
		if err := r.player.Write(a.GetData()); err != nil && !errors.Is(err, audio.ErrCut) {
			log.Debug().Err(err).Msg("Voice mode on this computer could not play speech")
		}
	}
	if a.GetLast() {
		r.endClip()
		r.sounding.complete(sentence)
	}
}

// endClip ends the reply clip open in the player, which tells its sentence once it sounded. r.speaker is held.
func (r *hereRun) endClip() {
	if r.finish != nil {
		r.player.End(r.finish)
		r.finish = nil
	}
}

// cut silences the speaker at once and forgets the reply it played, which the conversation cut.
func (r *hereRun) cut() {
	r.speaker.Lock()
	defer r.speaker.Unlock()
	r.sounding.drop()
	r.finish = nil
	r.player.Cut()
	r.player.End(nil)
}

// cue plays the tones of a stage change on this computer's speaker: a start tone when listening starts, a stop tone when it ends, and
// soft tones while a spoken reply is prepared, each as voice.here.cues, voice.here.thinking and voice.here.cue_volume say.
func (h *Here) cue(ctx context.Context, run *hereRun, from, to speechv1.VoiceStage) {
	cfg := run.cfg
	volume := speech.Number(cfg.Get(speechconfig.HereCueVolume))
	if run.thinking != nil && to != speechv1.VoiceStage_VOICE_STAGE_THINKING {
		close(run.thinking)
		run.thinking = nil
	}
	switch {
	case hearing(to) && !hearing(from) && cfg.GetBool(speechconfig.HereCues):
		h.tone(run, audio.StartCue(volume, audio.Rate))
	case hearing(from) && !hearing(to) && cfg.GetBool(speechconfig.HereCues):
		h.tone(run, audio.StopCue(volume, audio.Rate))
	}
	if to == speechv1.VoiceStage_VOICE_STAGE_THINKING && run.thinking == nil && cfg.GetBool(speechconfig.HereThinking) {
		quiet := make(chan struct{})
		run.thinking = quiet
		go h.think(ctx, run, volume, quiet)
	}
}

// hearing reports whether stage listens to the user.
func hearing(stage speechv1.VoiceStage) bool {
	return stage == speechv1.VoiceStage_VOICE_STAGE_LISTENING || stage == speechv1.VoiceStage_VOICE_STAGE_HEARING
}

// tone plays a cue tone on the speaker, unless a clip of the reply is open in the player, which a tone never breaks into.
func (h *Here) tone(run *hereRun, samples []int16) {
	run.speaker.Lock()
	defer run.speaker.Unlock()
	if run.finish != nil || run.player.Clip("pcm", audio.Rate) != nil {
		return
	}
	if err := run.player.Write(vad.Bytes(samples)); err != nil && !errors.Is(err, audio.ErrCut) {
		log.Debug().Err(err).Msg("Voice mode on this computer could not play a cue tone")
	}
	run.player.End(nil)
}

// think plays the thinking glides in turn, a pause apart, until quiet closes.
func (h *Here) think(ctx context.Context, run *hereRun, volume float64, quiet chan struct{}) {
	glides := audio.ThinkingCues(volume, audio.Rate)
	for played := 0; ; played++ {
		select {
		case <-quiet:
			return
		case <-ctx.Done():
			return
		case <-time.After(audio.ThinkingPause()):
		}
		select {
		case <-quiet:
			return
		default:
		}
		if !run.player.Playing() {
			h.tone(run, glides[played%len(glides)])
		}
	}
}

// end stops a run and waits for its goroutines.
func (h *Here) end(run *hereRun) {
	run.conversation.Stop()
	run.capture.Stop()
	run.stop()
	<-run.done
}

// ended lets a run's devices and lock go once its conversation ended.
func (h *Here) ended(run *hereRun) {
	run.conversation.Stop()
	run.capture.Stop()
	if run.thinking != nil {
		close(run.thinking)
		run.thinking = nil
	}
	run.player.Close()
	run.release()
	run.stop()
	h.mu.Lock()
	if h.run == run {
		h.run = nil
	}
	h.mu.Unlock()
	log.Info().Str("profile", run.profile).Msg("Voice mode on this computer stopped")
}

// close stops voice mode here for good.
func (h *Here) close() {
	h.mu.Lock()
	h.closed = true
	run, follow := h.run, h.follow
	h.follow = nil
	h.mu.Unlock()
	if follow != nil {
		follow()
	}
	if run != nil {
		h.end(run)
	}
}

// State reports voice mode here: the run when it runs, else what cfg's settings would start and what keeps it from running.
func (h *Here) State(ctx context.Context, cfg *config.Config) *speechv1.HereState {
	h.mu.Lock()
	run, problem, persisted := h.run, h.problem, h.persisted
	h.mu.Unlock()
	if run != nil {
		cfg = run.cfg
	}
	env := audio.Detect()
	state := &speechv1.HereState{Profile: cfg.Profile(), Enabled: cfg.GetBool(speechconfig.HereEnabled), Persisted: persisted,
		Notices: env.Notices, Phrase: speech.WakePhrase(cfg)}
	for _, p := range env.Problems {
		state.Problems = append(state.Problems, &speechv1.Problem{Cause: p.Cause, Fix: p.Fix, Detail: p.Detail})
	}
	if run != nil {
		c := run.conversation
		ready := c.Ready()
		state.Running, state.Available = true, true
		state.SessionId, state.Stage, state.Trigger, state.Conversation = c.Session(), c.Stage(), run.trigger, c.ID()
		state.Input, state.Output = run.input.InputDevice(), run.output.OutputDevice()
		state.Phrase = cmp.Or(ready.GetPhrase(), state.Phrase)
		if holder := c.wakeHolder(); holder != "" {
			status := h.voice.host.Status(Settings(ctx, h.voice.speech, h.voice.profiles, cfg, true), speechconfig.HerePlace, holder, false)
			state.Silent = status.Silent
			if status.Silent {
				state.Hint = silentHint(run.input)
			}
		}
		return state
	}
	trigger := triggerOf(cfg.GetString(speechconfig.HereTrigger))
	state.Trigger, state.Stage = trigger, speechv1.VoiceStage_VOICE_STAGE_UNSPECIFIED
	input := describe(selector(cfg.GetString(speechconfig.HereInput)), portaudio.Input, nil)
	output := describe(selector(cfg.GetString(speechconfig.HereOutput)), portaudio.Output, nil)
	state.Input, state.Output = input.InputDevice(), output.OutputDevice()
	var hints []string
	switch {
	case len(env.Problems) > 0:
		hints = append(hints, env.Problems[0].Sentence())
	case input.Error != "" && !audio.TermuxCapture():
		hints = append(hints, "The microphone of voice.here.input_device could not be found: "+strings.TrimSuffix(input.Error, ".")+
			". Pick another microphone.")
	case output.Error != "" && len(env.Players) == 0:
		hints = append(hints, "The speaker of voice.here.output_device could not be found: "+strings.TrimSuffix(output.Error, ".")+
			". Pick another speaker.")
	}
	if trigger == speechv1.Trigger_TRIGGER_WAKE_SERVER {
		settings := Settings(ctx, h.voice.speech, h.voice.profiles, cfg, true)
		if !settings.GetWake().GetEnabled() {
			hints = append(hints, "The wake word is off. Turn it on with /wake on.")
		} else if check := checkWake(h.voice.speech, settings, speechconfig.CaptureLocal, false); !check.Available {
			hints = append(hints, check.Line())
		}
	}
	if problem != "" {
		hints = append(hints, strs.Full(problem))
	}
	state.Available = len(hints) == 0
	state.Hint = strings.Join(hints, " ")
	return state
}

// wakeHolder returns the holder ID of the conversation's wake-word listener, empty when it holds none.
func (c *Conversation) wakeHolder() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.holder
}
