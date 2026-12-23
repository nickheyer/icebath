// Package voice runs voice mode for clients and for this computer's own microphone and speakers: wake-word listening, speech
// detection, barge-in and spoken replies.
package voice

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/silence"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/audio"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/vad"
)

// Conversation timings.
const (
	// parkFor is how long a conversation whose stream left waits to be taken back
	parkFor = 30 * time.Second
	// rearmAfter is the pause between the end of a spoken reply and listening again
	rearmAfter = 300 * time.Millisecond
	// converseWait bounds the hand-off of one message to the agent
	converseWait = 2 * time.Minute
	// fileRate is the PCM rate speech files are decoded to for a client that takes no files and names no rate
	fileRate = 24000
	// wordTime estimates how long one spoken word of a file clip lasts when nothing measures it
	wordTime = 400 * time.Millisecond
	// pushWait is how long a push waits for the pushes before it in the order
	pushWait = 2 * time.Second
)

// Sessions says which session the words of voice mode here go to after a wake phrase.
type Sessions int

const (
	// SessionsWake starts a new session when the wake word says so (wake_word.start_new_session)
	SessionsWake Sessions = iota
	// SessionsNew starts a new session for each wake phrase
	SessionsNew
	// SessionsKeep keeps talking in the conversation's session
	SessionsKeep
)

// Refusal is why a conversation cannot start. Invalid marks a request that is wrong in itself rather than settings or devices that
// keep it from running.
type Refusal struct {
	Text    string
	Invalid bool
}

func (r *Refusal) Error() string { return r.Text }

// Options start a conversation.
type Options struct {
	Speech    *speech.Speech
	Host      *Host
	Registry  *Registry
	Profiles  *profile.Profiles
	Approvals *approvals.Approvals
	// Config holds the settings of the profile the conversation starts on
	Config *config.Config
	// Start is what the client asked for
	Start *speechv1.VoiceStart
	// Surface is what the conversation names itself with on sessions and approval prompts
	Surface string
	// Caller carries the identity of the client, which the messages to the session are sent as. Its end does not end the conversation.
	Caller context.Context
	// Direct tells whether the client runs where voice.client_direct lets it call online speech services itself
	Direct bool
	// Life ends the conversation when it ends
	Life context.Context
	// Here marks voice mode on this computer: no window holds it, its silence never ends it, and it takes no audio pushes
	Here bool
	// Sessions says which session the words go to after a wake phrase, for voice mode here
	Sessions Sessions
	// Source is the microphone voice mode here records from, which the wake-word listener reports
	Source Device
	// Recorded stops a capture that is not live and returns what it recorded, for voice mode here on a computer that records only
	// whole recordings. It is nil for a live capture.
	Recorded func() []int16
}

// Conversation is one spoken conversation with a session: it hears the client's audio, finds where speech starts and ends,
// transcribes it, sends it to the session, reads the reply aloud, lets the user talk over it, and listens again.
type Conversation struct {
	id        string
	speech    *speech.Speech
	host      *Host
	agent     speech.Conversant
	registry  *Registry
	profiles  *profile.Profiles
	approvals *approvals.Approvals
	here      bool
	sessions  Sessions
	source    Device
	recorded  func() []int16
	started   time.Time
	life      context.Context
	end       context.CancelFunc

	mu      sync.Mutex
	cfg     *config.Config
	start   *speechv1.VoiceStart
	surface string
	caller  context.Context
	direct  bool
	ready   *speechv1.VoiceReady
	owner   *outbox
	watched map[*outbox]bool
	ended   bool
	parked  *time.Timer
	// Pushes arrive in the order of their sequence: pushed is the last applied, and turn wakes the pushes that wait
	pushed int64
	turn   chan struct{}
	// stage is where the conversation is, and resting where it waits between utterances
	stage, resting speechv1.VoiceStage
	session        string
	// fresh makes the next message start a new session, and engaged marks an exchange under way that a hands-free conversation keeps
	// listening in
	fresh, engaged bool
	// Values in force
	limits             vad.Limits
	barging            vad.BargeLimits
	bargeOn            bool
	preroll, closing   time.Duration
	captureLimit       time.Duration
	echoSimilarity     float64
	silentLimit        int
	recognizerEndpoint bool
	continuous         bool
	speak              bool
	scope              string
	// Audio in: the normalizer and framer of the client's stream, the audio clock in frames, and the newest frames for a barge-in
	normalizer *audio.Normalizer
	framer     *audio.Blocks
	clock      int
	epoch      time.Time
	ring       *vad.Ring[[]int16]
	// The capture in progress: capture counts captures, so late results of an earlier one are told apart
	capturing  bool
	capture    int
	heldUp     chan struct{}
	endpointer *vad.Endpointer
	closer     *vad.Closing
	captured   []int16
	file       []byte
	live       speech.Live
	barged     vad.Phase
	silent     int
	// The reply. acked is set for a client that reports playback, said at the start or shown by its first report: its reports alone tell
	// what the user heard of the reply and when the reply ended.
	detector    *vad.Barge
	echoes      *vad.Echoes
	awaiting    bool
	busy        bool
	following   context.CancelFunc
	follows     int
	followed    string
	replying    bool
	muted       int
	reading     *speech.Reading
	voicing     *voicing
	reply       int
	next        int
	sentences   map[int]*sentence
	acked       bool
	playEnd     time.Time
	clientPlay  bool
	settle      *time.Timer
	replyDone   bool
	hold        silence.Hold
	text        strings.Builder
	scrubbed    string
	said        int
	fed         bool
	interrupted bool
	heard       string
	// The wake word: the listener's holder ID and watch, where it hears, and the phrase and engine it listens with
	holder      string
	watch       *Watch
	wakeCapture string
	phrase      string
	engine      string
	// wakeOn is whether the listener should hear now, and wakeKick wakes the goroutine that pauses and resumes it to match
	wakeOn   bool
	wakeKick chan struct{}
	// What the client plays: PCM in pcmOut, and files when fileOK in containers, any container when empty
	pcmOut     *speechv1.AudioFormat
	fileOK     bool
	containers []string
	leased     bool
}

// sentence is one sentence of the reply as it plays.
type sentence struct {
	index int
	text  string
	// length is how long its audio sent so far lasts, words counts its words for clips whose length is not known, and complete marks
	// that all of it was sent
	length   time.Duration
	words    int
	complete bool
	// played and done are what the client reported
	played time.Duration
	done   bool
	// begin and finish are when the server reckons it starts and ends playing
	begin, finish time.Time
}

// Registry holds the open conversations of this server.
type Registry struct {
	mu   sync.Mutex
	open map[string]*Conversation
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{open: map[string]*Conversation{}}
}

// Get returns the open conversation id.
func (r *Registry) Get(id string) (*Conversation, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.open[strings.TrimSpace(id)]
	return c, ok
}

// List returns the open conversations, oldest first.
func (r *Registry) List() []*Conversation {
	r.mu.Lock()
	out := make([]*Conversation, 0, len(r.open))
	for _, c := range r.open {
		out = append(out, c)
	}
	r.mu.Unlock()
	slices.SortFunc(out, func(a, b *Conversation) int { return a.started.Compare(b.started) })
	return out
}

func (r *Registry) add(c *Conversation) {
	r.mu.Lock()
	r.open[c.id] = c
	r.mu.Unlock()
}

func (r *Registry) remove(c *Conversation) {
	r.mu.Lock()
	if r.open[c.id] == c {
		delete(r.open, c.id)
	}
	r.mu.Unlock()
}

// Stream is the queue of one stream's events from a conversation.
type Stream struct {
	c   *Conversation
	box *outbox
}

// Next returns the next event, or false once the stream ended or ctx ended.
func (s *Stream) Next(ctx context.Context) (*speechv1.DuplexEvent, bool) {
	return s.box.next(ctx)
}

// event wraps one part of a conversation event into the event.
func event(part any) *speechv1.DuplexEvent {
	switch v := part.(type) {
	case *speechv1.DuplexEvent_Ready:
		return &speechv1.DuplexEvent{Event: v}
	case *speechv1.DuplexEvent_State:
		return &speechv1.DuplexEvent{Event: v}
	case *speechv1.DuplexEvent_Partial:
		return &speechv1.DuplexEvent{Event: v}
	case *speechv1.DuplexEvent_Transcribed:
		return &speechv1.DuplexEvent{Event: v}
	case *speechv1.DuplexEvent_Submitted:
		return &speechv1.DuplexEvent{Event: v}
	case *speechv1.DuplexEvent_Reply:
		return &speechv1.DuplexEvent{Event: v}
	case *speechv1.DuplexEvent_Sentence:
		return &speechv1.DuplexEvent{Event: v}
	case *speechv1.DuplexEvent_Audio:
		return &speechv1.DuplexEvent{Event: v}
	case *speechv1.DuplexEvent_Cut:
		return &speechv1.DuplexEvent{Event: v}
	case *speechv1.DuplexEvent_Woke:
		return &speechv1.DuplexEvent{Event: v}
	case *speechv1.DuplexEvent_Install:
		return &speechv1.DuplexEvent{Event: v}
	case *speechv1.DuplexEvent_Notice:
		return &speechv1.DuplexEvent{Event: v}
	case *speechv1.DuplexEvent_Ended:
		return &speechv1.DuplexEvent{Event: v}
	}
	return &speechv1.DuplexEvent{}
}

// wakes reports whether trigger starts listening with a wake phrase.
func wakes(trigger speechv1.Trigger) bool {
	return trigger == speechv1.Trigger_TRIGGER_WAKE_SERVER || trigger == speechv1.Trigger_TRIGGER_WAKE_CLIENT
}

// Open starts a conversation and returns it with the stream of its owner, or takes over the conversation VoiceStart.resume names.
func Open(o Options) (*Conversation, *Stream, error) {
	start := o.Start
	if start == nil {
		start = &speechv1.VoiceStart{}
	}
	if resume := strings.TrimSpace(start.GetResume()); resume != "" && o.Registry != nil {
		if c, ok := o.Registry.Get(resume); ok {
			stream, err := c.resume(o)
			return c, stream, err
		}
		return nil, nil, &Refusal{Text: "That conversation is no longer open. Start a new one."}
	}
	agent, ok := o.Speech.Conversant()
	if !ok {
		return nil, nil, &Refusal{Text: "Voice mode needs the agent, which this server does not run."}
	}
	input := start.GetInput()
	if input.GetEncoding() == speechv1.Encoding_ENCODING_FILE {
		if !start.GetClientVad() {
			return nil, nil, &Refusal{Text: "A conversation that sends whole recordings needs client_vad, so the client marks where each " +
				"utterance starts and ends.", Invalid: true}
		}
		if !formatted(input.GetContainer()) {
			return nil, nil, &Refusal{Text: "Name the container of the recordings, such as webm or wav, in the input format.", Invalid: true}
		}
	}
	if start.GetTrigger() == speechv1.Trigger_TRIGGER_WAKE_SERVER && o.Host == nil {
		return nil, nil, &Refusal{Text: "This server has no wake-word listener, so pick another trigger.", Invalid: true}
	}
	parent, caller := o.Life, o.Caller
	if parent == nil {
		parent = context.Background()
	}
	if caller == nil {
		caller = context.Background()
	}
	life, end := context.WithCancel(parent)
	c := &Conversation{id: strs.Random(16), speech: o.Speech, host: o.Host, agent: agent, registry: o.Registry, profiles: o.Profiles,
		approvals: o.Approvals, here: o.Here, sessions: o.Sessions, source: o.Source, recorded: o.Recorded, started: time.Now(),
		life: life, end: end, cfg: o.Config, start: start, surface: o.Surface, caller: context.WithoutCancel(caller), direct: o.Direct,
		owner: newOutbox(false), watched: map[*outbox]bool{}, turn: make(chan struct{}), session: strings.TrimSpace(start.GetSessionId()),
		framer: audio.NewBlocks(vad.Frame), epoch: time.Now(), echoes: vad.NewEchoes(vad.EchoKeep), sentences: map[int]*sentence{},
		wakeKick: make(chan struct{}, 1), acked: start.GetReportsPlayback()}
	if input.GetEncoding() != speechv1.Encoding_ENCODING_FILE {
		c.normalizer = audio.NewNormalizer(encodingOf(input.GetEncoding()), int(input.GetSampleRate()), int(input.GetChannels()), vad.Rate)
	}
	c.resolve()
	c.outputs(start.GetOutput())
	switch start.GetTrigger() {
	case speechv1.Trigger_TRIGGER_OPEN:
		c.resting = speechv1.VoiceStage_VOICE_STAGE_LISTENING
	case speechv1.Trigger_TRIGGER_WAKE_SERVER, speechv1.Trigger_TRIGGER_WAKE_CLIENT:
		c.resting = speechv1.VoiceStage_VOICE_STAGE_WAITING_WAKE
	default:
		c.resting = speechv1.VoiceStage_VOICE_STAGE_IDLE
	}
	if start.GetTrigger() == speechv1.Trigger_TRIGGER_WAKE_SERVER {
		if err := c.arm(); err != nil {
			end()
			return nil, nil, err
		}
	}
	c.mu.Lock()
	c.ready = c.readyEvent()
	c.owner.put(event(&speechv1.DuplexEvent_Ready{Ready: c.ready}))
	c.mu.Unlock()
	if c.registry != nil {
		c.registry.add(c)
	}
	c.debug("opened (trigger %s, profile %s, session %q)", start.GetTrigger(), c.cfg.Profile(), c.session)
	c.mu.Lock()
	c.rest()
	if c.session != "" && c.scope == speechconfig.ScopeAll {
		c.follow(c.session)
	}
	c.mu.Unlock()
	c.lease()
	go func() {
		<-life.Done()
		c.Stop()
	}()
	return c, &Stream{c: c, box: c.owner}, nil
}

// resolve reads the values in force from the start request and the profile's settings. It runs before the conversation is shared.
func (c *Conversation) resolve() {
	cfg, start := c.cfg, c.start
	given := start.GetEndpointing()
	if given == nil {
		given = &speechv1.Endpointing{}
	}
	seconds := func(v *float64, fallback time.Duration) time.Duration {
		if v == nil {
			return fallback
		}
		return time.Duration(max(0, *v) * float64(time.Second))
	}
	defaults := vad.DefaultLimits()
	threshold := float64(cfg.GetInt(speechconfig.SilenceThreshold))
	if given.SilenceThreshold != nil {
		threshold = float64(given.GetSilenceThreshold())
	}
	c.limits = vad.Limits{Threshold: threshold,
		Silence:  seconds(given.SilenceSeconds, cfg.GetDuration(speechconfig.SilenceDuration)),
		Max:      seconds(given.MaxSeconds, cfg.GetDuration(speechconfig.MaxRecording)),
		Confirm:  seconds(given.ConfirmSeconds, defaults.Confirm),
		Dip:      seconds(given.DipSeconds, defaults.Dip),
		Wait:     seconds(given.WaitSeconds, defaults.Wait),
		Shortest: seconds(given.ShortestSeconds, defaults.Shortest)}
	if c.limits.Silence <= 0 {
		c.limits.Silence = time.Duration(speechconfig.DefaultSilenceSecs * float64(time.Second))
	}
	c.silentLimit = max(1, cfg.GetInt(speechconfig.SilentLimit))
	if given.SilentLimit != nil {
		c.silentLimit = max(1, int(given.GetSilentLimit()))
	}
	c.recognizerEndpoint = given.RecognizerEndpoint == nil || given.GetRecognizerEndpoint()
	barge := start.GetBarging()
	if barge == nil {
		barge = &speechv1.Barging{}
	}
	c.bargeOn = cfg.GetBool(speechconfig.BargeIn)
	if barge.Enabled != nil {
		c.bargeOn = barge.GetEnabled()
	}
	millis := func(v *int32, fallback time.Duration) time.Duration {
		if v == nil {
			return fallback
		}
		return time.Duration(max(0, *v)) * time.Millisecond
	}
	limits := vad.DefaultBargeLimits()
	c.barging = vad.BargeLimits{Multiplier: speech.Number(cfg.Get(speechconfig.BargeInMultiplier)), Grace: cfg.GetDuration(speechconfig.BargeInGrace),
		Calibration: limits.Calibration, Trip: limits.Trip, PlaybackTrigger: limits.PlaybackTrigger, Ceiling: limits.Ceiling,
		Quiet: c.limits.Threshold}
	if barge.Multiplier != nil {
		c.barging.Multiplier = barge.GetMultiplier()
	}
	c.barging.Grace = seconds(barge.GraceSeconds, c.barging.Grace)
	c.barging.Calibration = millis(barge.CalibrationMs, c.barging.Calibration)
	c.barging.Trip = millis(barge.TripMs, c.barging.Trip)
	if barge.PlaybackTrigger != nil {
		c.barging.PlaybackTrigger = float64(barge.GetPlaybackTrigger())
	}
	if barge.TriggerCeiling != nil {
		c.barging.Ceiling = float64(barge.GetTriggerCeiling())
	}
	c.preroll = millis(barge.PrerollMs, 1200*time.Millisecond)
	c.closing = millis(barge.ClosingMs, 1250*time.Millisecond)
	c.captureLimit = seconds(barge.LimitSeconds, 30*time.Second)
	c.echoSimilarity = vad.Similarity
	if barge.EchoSimilarity != nil {
		c.echoSimilarity = barge.GetEchoSimilarity()
	}
	c.ring = vad.NewRing[[]int16](vad.Frames(c.preroll))
	c.continuous = cfg.GetBool(speechconfig.HandsFree) || start.GetTrigger() == speechv1.Trigger_TRIGGER_OPEN
	if start.Continuous != nil {
		c.continuous = start.GetContinuous() || start.GetTrigger() == speechv1.Trigger_TRIGGER_OPEN
	}
	c.speak = cfg.GetBool(speechconfig.SpeakReplies)
	if start.Speak != nil {
		c.speak = start.GetSpeak()
	}
	c.scope = scope(cfg)
	if asked := strings.TrimSpace(start.GetSpeakScope()); asked == speechconfig.ScopeAll || asked == speechconfig.ScopeVoiceOnly {
		c.scope = asked
	}
}

// encodingOf returns the audio codec of a proto encoding.
func encodingOf(encoding speechv1.Encoding) audio.Encoding {
	switch encoding {
	case speechv1.Encoding_ENCODING_PCM_F32LE:
		return audio.F32
	case speechv1.Encoding_ENCODING_MULAW:
		return audio.MuLaw
	case speechv1.Encoding_ENCODING_ALAW:
		return audio.ALaw
	}
	return audio.S16
}

// formatted reports whether container names an audio file extension.
func formatted(container string) bool {
	container = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(container), "."))
	if container == "" || len(container) > 8 {
		return false
	}
	return !strings.ContainsFunc(container, func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') })
}

// outputs reads the formats the client plays: the first PCM format it lists, and whether and which files it takes.
func (c *Conversation) outputs(formats []*speechv1.AudioFormat) {
	if len(formats) == 0 {
		c.pcmOut, c.fileOK = &speechv1.AudioFormat{Encoding: speechv1.Encoding_ENCODING_PCM_S16LE}, true
		return
	}
	for _, f := range formats {
		if f.GetEncoding() == speechv1.Encoding_ENCODING_FILE {
			c.fileOK = true
			if container := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(f.GetContainer()), ".")); container != "" {
				c.containers = append(c.containers, container)
			}
			continue
		}
		if c.pcmOut == nil {
			c.pcmOut = f
		}
	}
	if c.pcmOut == nil {
		c.pcmOut = &speechv1.AudioFormat{Encoding: speechv1.Encoding_ENCODING_PCM_S16LE}
	}
}

// ID returns the conversation ID.
func (c *Conversation) ID() string { return c.id }

// Here reports whether the conversation is voice mode on this computer.
func (c *Conversation) Here() bool { return c.here }

// Profile returns the profile the conversation uses now.
func (c *Conversation) Profile() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg.Profile()
}

// Session returns the session the conversation talks in, empty until its first message.
func (c *Conversation) Session() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session
}

// Stage returns where the conversation is.
func (c *Conversation) Stage() speechv1.VoiceStage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stage
}

// Ready returns the conversation's ready event as it stands.
func (c *Conversation) Ready() *speechv1.VoiceReady {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ready
}

// Ended reports whether the conversation ended.
func (c *Conversation) Ended() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ended
}

// Done is closed when the conversation ends.
func (c *Conversation) Done() <-chan struct{} { return c.life.Done() }

// Listed returns the conversation as Conversations lists it.
func (c *Conversation) Listed() *speechv1.Conversation {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &speechv1.Conversation{Id: c.id, Profile: c.cfg.Profile(), SessionId: c.session, Surface: c.surface, Stage: c.stage, Here: c.here,
		StartedMs: c.started.UnixMilli(), Trigger: c.start.GetTrigger(), Parked: c.parked != nil}
}

// readyEvent builds the ready event from the values in force. c.mu is held.
func (c *Conversation) readyEvent() *speechv1.VoiceReady {
	job := c.speech.Reading(c.cfg)
	recognition := job.Recognition(c.life)
	spoken := job.Speaking()
	silence, wait := c.limits.Silence.Seconds(), c.limits.Wait.Seconds()
	maximum, confirm, dip, shortest := c.limits.Max.Seconds(), c.limits.Confirm.Seconds(), c.limits.Dip.Seconds(), c.limits.Shortest.Seconds()
	threshold, limit, recognizer := int32(c.limits.Threshold), int32(c.silentLimit), c.recognizerEndpoint
	enabled, grace, multiplier := c.bargeOn, c.barging.Grace.Seconds(), c.barging.Multiplier
	calibration, trip := int32(c.barging.Calibration.Milliseconds()), int32(c.barging.Trip.Milliseconds())
	preroll, closing, captured := int32(c.preroll.Milliseconds()), int32(c.closing.Milliseconds()), c.captureLimit.Seconds()
	playback, ceiling, similarity := int32(c.barging.PlaybackTrigger), int32(c.barging.Ceiling), c.echoSimilarity
	ready := &speechv1.VoiceReady{Conversation: c.id, Input: c.inputFormat(), Output: c.pcmOut,
		Endpointing: &speechv1.Endpointing{SilenceThreshold: &threshold, SilenceSeconds: &silence, MaxSeconds: &maximum, ConfirmSeconds: &confirm,
			DipSeconds: &dip, WaitSeconds: &wait, ShortestSeconds: &shortest, SilentLimit: &limit, RecognizerEndpoint: &recognizer},
		Barging: &speechv1.Barging{Enabled: &enabled, GraceSeconds: &grace, Multiplier: &multiplier, CalibrationMs: &calibration, TripMs: &trip,
			PrerollMs: &preroll, ClosingMs: &closing, LimitSeconds: &captured, PlaybackTrigger: &playback, TriggerCeiling: &ceiling,
			EchoSimilarity: &similarity},
		Recognizer: recognition.Name, Live: recognition.Hindrance == nil && c.cfg.GetBool(speechconfig.Streaming) && !recognition.Recognizer.Local &&
			recognition.Recognizer.Live != nil,
		Voice: spoken.Name, Streams: job.Streams(), SessionId: c.session, FrameMs: vad.FrameMS, Trigger: c.start.GetTrigger(),
		Continuous: c.continuous, Speak: c.speak, WakeCapture: c.wakeCapture, Profile: c.cfg.Profile(),
		StopPhrases: speech.StopPhrases(c.cfg), SpeakScope: c.scope}
	if wakes(c.start.GetTrigger()) {
		ready.Phrase = cmp.Or(c.phrase, speech.WakePhrase(c.cfg))
		ready.WakeEngine = c.engine
	}
	return ready
}

// inputFormat returns the format the server reads the client's audio in.
func (c *Conversation) inputFormat() *speechv1.AudioFormat {
	input := c.start.GetInput()
	format := &speechv1.AudioFormat{Encoding: input.GetEncoding(), SampleRate: input.GetSampleRate(), Channels: max(1, input.GetChannels()),
		Container: input.GetContainer()}
	if format.Encoding == speechv1.Encoding_ENCODING_UNSPECIFIED {
		format.Encoding = speechv1.Encoding_ENCODING_PCM_S16LE
	}
	if format.SampleRate <= 0 && format.Encoding != speechv1.Encoding_ENCODING_FILE {
		format.SampleRate = vad.Rate
	}
	return format
}

// debug logs a voice mode step at debug level.
func (c *Conversation) debug(format string, args ...any) {
	log.Debug().Str("conversation", c.id).Msgf("Voice: "+format, args...)
}

// emit sends an event other than audio to the owner and every watcher. c.mu is held.
func (c *Conversation) emit(e *speechv1.DuplexEvent) {
	c.owner.put(e)
	for box := range c.watched {
		box.put(e)
	}
}

// setStage moves the conversation to stage and reports it. c.mu is held.
func (c *Conversation) setStage(stage speechv1.VoiceStage) {
	if c.stage == stage {
		return
	}
	c.debug("%s -> %s", c.stage, stage)
	c.stage = stage
	c.emit(event(&speechv1.DuplexEvent_State{State: &speechv1.VoiceState{Stage: stage}}))
}

// notice sends a sentence to the user. c.mu is held.
func (c *Conversation) notice(text string) {
	c.emit(event(&speechv1.DuplexEvent_Notice{Notice: text}))
}

// Take applies one part a client sent. It returns why it was not taken.
func (c *Conversation) Take(request *speechv1.DuplexRequest) speechv1.PushRefusal {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return speechv1.PushRefusal_PUSH_REFUSAL_ENDED
	}
	switch part := request.GetPart().(type) {
	case *speechv1.DuplexRequest_Start:
		return speechv1.PushRefusal_PUSH_REFUSAL_NOT_ALLOWED
	case *speechv1.DuplexRequest_Audio:
		if c.here {
			return speechv1.PushRefusal_PUSH_REFUSAL_NOT_ALLOWED
		}
		c.audioIn(part.Audio)
	case *speechv1.DuplexRequest_Control:
		c.control(part.Control)
	case *speechv1.DuplexRequest_Interrupt:
		c.interrupt(part.Interrupt)
	case *speechv1.DuplexRequest_Played:
		c.playedReport(part.Played)
	case *speechv1.DuplexRequest_Woke:
		c.clientWoke(part.Woke)
	}
	return speechv1.PushRefusal_PUSH_REFUSAL_UNSPECIFIED
}

// Push applies a pushed part in the order of sequence, waiting up to pushWait for the pushes before it. A sequence of 0 applies at once.
func (c *Conversation) Push(ctx context.Context, sequence int64, request *speechv1.DuplexRequest) speechv1.PushRefusal {
	if sequence <= 0 {
		return c.Take(request)
	}
	deadline := time.NewTimer(pushWait)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		switch {
		case c.ended:
			c.mu.Unlock()
			return speechv1.PushRefusal_PUSH_REFUSAL_ENDED
		case sequence <= c.pushed:
			c.mu.Unlock()
			return speechv1.PushRefusal_PUSH_REFUSAL_OUT_OF_ORDER
		case sequence == c.pushed+1:
			c.mu.Unlock()
			return c.taken(sequence, request)
		}
		turn := c.turn
		c.mu.Unlock()
		select {
		case <-turn:
		case <-deadline.C:
			// The pushes before this one never came, so their places are skipped.
			return c.taken(sequence, request)
		case <-ctx.Done():
			return speechv1.PushRefusal_PUSH_REFUSAL_OUT_OF_ORDER
		case <-c.life.Done():
			return speechv1.PushRefusal_PUSH_REFUSAL_ENDED
		}
	}
}

// taken applies the push at sequence and wakes the pushes that wait for it.
func (c *Conversation) taken(sequence int64, request *speechv1.DuplexRequest) speechv1.PushRefusal {
	refusal := c.Take(request)
	c.mu.Lock()
	if sequence > c.pushed {
		c.pushed = sequence
	}
	close(c.turn)
	c.turn = make(chan struct{})
	c.mu.Unlock()
	return refusal
}

// control applies a client's control. c.mu is held.
func (c *Conversation) control(ctl *speechv1.Control) {
	c.debug("control %s", ctl.GetKind())
	switch ctl.GetKind() {
	case speechv1.ControlKind_CONTROL_KIND_BEGIN:
		switch c.stage {
		case speechv1.VoiceStage_VOICE_STAGE_THINKING, speechv1.VoiceStage_VOICE_STAGE_SPEAKING:
			// A press during the reply cuts it, as talking over it would, and listens at once.
			c.cut(c.phase(), true, -1, -1, false)
			c.listen(false)
		case speechv1.VoiceStage_VOICE_STAGE_IDLE, speechv1.VoiceStage_VOICE_STAGE_WAITING_WAKE, speechv1.VoiceStage_VOICE_STAGE_LISTENING:
			c.pauseWake()
			c.listen(false)
		}
	case speechv1.ControlKind_CONTROL_KIND_END:
		if c.capturing {
			c.endCapture("end")
		}
	case speechv1.ControlKind_CONTROL_KIND_CANCEL:
		if c.capturing {
			c.dropCapture()
			c.silent = 0
			c.rest()
		}
	case speechv1.ControlKind_CONTROL_KIND_HUSH:
		c.cut(c.phase(), true, -1, -1, true)
		c.rest()
	case speechv1.ControlKind_CONTROL_KIND_STOP:
		c.finish(speechv1.EndReason_END_REASON_STOPPED, "", "")
	case speechv1.ControlKind_CONTROL_KIND_PAUSE:
		if c.stage == speechv1.VoiceStage_VOICE_STAGE_PAUSED {
			return
		}
		c.dropCapture()
		c.cut(c.phase(), true, -1, -1, true)
		c.pauseWake()
		c.setStage(speechv1.VoiceStage_VOICE_STAGE_PAUSED)
	case speechv1.ControlKind_CONTROL_KIND_RESUME:
		if c.stage == speechv1.VoiceStage_VOICE_STAGE_PAUSED {
			c.rest()
		}
	case speechv1.ControlKind_CONTROL_KIND_PLAYING:
		c.clientPlay = ctl.GetOn()
	}
}

// StopPhrase reports whether text the user typed is a stop phrase, and stops the conversation as a spoken stop phrase does when it
// is. It also returns whether the conversation stopped.
func (c *Conversation) StopPhrase(text string) (stop, stopped bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !speech.StopPhrase(speech.StopPhrases(c.cfg), text) {
		return false, false
	}
	if c.ended {
		return true, false
	}
	c.stopPhrase(strings.TrimSpace(text))
	return true, true
}

// Stop ends the conversation.
func (c *Conversation) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finish(speechv1.EndReason_END_REASON_STOPPED, "", "")
}

// Fail ends the conversation because something it cannot recover from failed, such as the microphone of this computer.
func (c *Conversation) Fail(reason speechv1.EndReason, failure string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finish(reason, "", failure)
}

// Watch returns a stream of the conversation's events for a watcher: its ready event, its stage, then each event. leave ends it.
func (c *Conversation) Watch() (stream *Stream, leave func()) {
	box := newOutbox(true)
	c.mu.Lock()
	if c.ended {
		box.close()
	} else {
		box.put(event(&speechv1.DuplexEvent_Ready{Ready: c.ready}))
		box.put(event(&speechv1.DuplexEvent_State{State: &speechv1.VoiceState{Stage: c.stage}}))
		c.watched[box] = true
	}
	c.mu.Unlock()
	return &Stream{c: c, box: box}, func() {
		c.mu.Lock()
		delete(c.watched, box)
		c.mu.Unlock()
		box.close()
	}
}

// Leave tells the conversation its owner's stream left. It parks the conversation for parkFor, so the client takes it back, and ends
// it after that. Voice mode here has no owner stream and never parks.
func (c *Conversation) Leave(s *Stream) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended || s.box != c.owner || c.here {
		return
	}
	c.dropCapture()
	c.cut(c.phase(), true, -1, -1, true)
	c.disarm()
	c.debug("parked")
	c.parked = time.AfterFunc(parkFor, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.parked != nil {
			c.finish(speechv1.EndReason_END_REASON_STOPPED, "", "")
		}
	})
}

// resume hands the conversation to a new stream of its client. The stream that held it ends with END_REASON_REPLACED.
func (c *Conversation) resume(o Options) (*Stream, error) {
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return nil, &Refusal{Text: "That conversation is no longer open. Start a new one."}
	}
	if c.here {
		c.mu.Unlock()
		return nil, &Refusal{Text: "Voice mode on this computer is followed with Watch, not taken over.", Invalid: true}
	}
	if c.parked != nil {
		c.parked.Stop()
		c.parked = nil
	}
	old := c.owner
	old.put(event(&speechv1.DuplexEvent_Ended{Ended: &speechv1.VoiceEnded{Reason: speechv1.EndReason_END_REASON_REPLACED}}))
	old.close()
	c.owner = newOutbox(false)
	if o.Caller != nil {
		c.caller = context.WithoutCancel(o.Caller)
	}
	c.acked = c.acked || o.Start.GetReportsPlayback()
	c.dropCapture()
	c.cut(c.phase(), true, -1, -1, true)
	rearm := c.start.GetTrigger() == speechv1.Trigger_TRIGGER_WAKE_SERVER && c.watch == nil
	c.mu.Unlock()
	if rearm {
		if err := c.arm(); err != nil {
			c.Fail(speechv1.EndReason_END_REASON_UNAVAILABLE, err.Error())
			return nil, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ready = c.readyEvent()
	c.ready.Resumed = true
	c.owner.put(event(&speechv1.DuplexEvent_Ready{Ready: c.ready}))
	c.owner.put(event(&speechv1.DuplexEvent_State{State: &speechv1.VoiceState{Stage: c.stage}}))
	c.debug("taken back")
	c.rest()
	return &Stream{c: c, box: c.owner}, nil
}

// finish ends the conversation once: it reports why and lets everything go. c.mu is held.
func (c *Conversation) finish(reason speechv1.EndReason, said, failure string) {
	if c.ended {
		return
	}
	c.ended = true
	if c.parked != nil {
		c.parked.Stop()
		c.parked = nil
	}
	c.dropCapture()
	c.stopReading(true)
	if c.settle != nil {
		c.settle.Stop()
	}
	if c.following != nil {
		c.following()
		c.following = nil
	}
	c.disarm()
	c.debug("ended (%s)", reason)
	c.emit(event(&speechv1.DuplexEvent_Ended{Ended: &speechv1.VoiceEnded{Reason: reason, Said: said, Error: failure}}))
	c.owner.close()
	for box := range c.watched {
		box.close()
	}
	close(c.turn)
	c.turn = make(chan struct{})
	if c.registry != nil {
		c.registry.remove(c)
	}
	if c.leased {
		c.leased = false
		job, id := c.speech.Job(c.cfg), "voice:"+c.id
		go c.speech.Drop(context.Background(), job, id)
	}
	c.end()
}

// lease keeps the voice loaded while the conversation may speak.
func (c *Conversation) lease() {
	c.mu.Lock()
	if !c.speak || c.ended {
		c.mu.Unlock()
		return
	}
	c.leased = true
	job, id := c.speech.Job(c.cfg), "voice:"+c.id
	c.mu.Unlock()
	go func() {
		outcome, _ := c.speech.Acquire(context.WithoutCancel(c.life), job, id)
		if outcome.Error != "" {
			log.Debug().Str("conversation", c.id).Msg("Voice: could not preload the voice: " + outcome.Error)
		}
	}()
}

// asking returns ctx with install consent routed to the conversation's session, and the install the user declined, if any.
func (c *Conversation) asking(ctx context.Context) (context.Context, *speechv1.Install) {
	c.mu.Lock()
	cfg, session, source := c.cfg, c.session, c.surface
	c.mu.Unlock()
	refused := &speechv1.Install{}
	var guard sync.Mutex
	return packages.WithConsent(ctx, func(ctx context.Context, program, about string) error {
		err := errors.New("Install " + program + " with /programs install " + program + ".")
		if session != "" && c.approvals != nil {
			err = c.approvals.Gate(ctx, approvals.Context{Session: session, Config: cfg, Source: source},
				tools.Gate{Key: "install:" + program, Description: "Install " + program, Target: about})
		}
		guard.Lock()
		if err != nil && refused.GetProgram() == "" {
			refused.Program, refused.About = program, about
		}
		guard.Unlock()
		return err
	}), refused
}

// refuse ends the conversation after the user declined an install it needs, and reports whether it did. c.mu is held.
func (c *Conversation) refuse(install *speechv1.Install) bool {
	if install.GetProgram() == "" {
		return false
	}
	c.emit(event(&speechv1.DuplexEvent_Install{Install: install}))
	c.finish(speechv1.EndReason_END_REASON_REFUSED, "", "")
	return true
}
