package icebath

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	speechvoice "github.com/lotekrelay/icebath/v2/internal/speech/voice"
	"github.com/lotekrelay/icebath/v2/pkg/audio"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/vad"
)

// The waits of the voice helpers, which a program changes through their options.
const (
	// VoiceLinger is how long a conversation keeps the microphone open after it stopped needing audio, so the reply that follows an
	// utterance, or the next utterance, finds it open.
	VoiceLinger = 3 * time.Second
	// VoiceReopen is how long a conversation whose stream broke takes the same conversation back, which is how long the server keeps a
	// conversation whose client left. After that the helper starts a new conversation in the same session.
	VoiceReopen = 30 * time.Second
	// VoiceStopWait is how long a voice helper that ends waits for the server to end what it runs there.
	VoiceStopWait = 2 * time.Second
	// DictationFinalWait is how long the server waits for the final transcript of a recognizer that streams once the dictation's audio
	// ended, when DictationOptions.FinalWait is zero. The final transcript of a recognizer that transcribes the whole recording at the
	// end then takes as long as the transcription does.
	DictationFinalWait = 20 * time.Second
	// SpeechStall is how long ReadAloud waits for the speaker to take more audio before it gives up.
	SpeechStall = 30 * time.Second
)

// Pauses before a voice helper opens a broken stream again: the first, which doubles up to the most.
const (
	voicePause     = 250 * time.Millisecond
	voicePauseMost = 5 * time.Second
)

// audioMost is the most audio one message to the server carries: 2 seconds of 16 kHz 16-bit mono PCM, the most FeedWake takes.
const audioMost = 2 * vad.Rate * 2

// wakeKept is the most audio a wake listener holds for the server while its feeds lag: the newest 10 seconds.
const wakeKept = 5 * audioMost

// ErrVoiceEnded is what a control of a voice helper returns once the helper ended.
var ErrVoiceEnded = errors.New("This voice helper ended, so it takes no more controls. Start a new one.")

// errQuit stops a helper's attempts to open its stream again once the program asked it to end.
var errQuit = errors.New("The voice helper was asked to end.")

// errVoiceGone breaks a conversation's stream whose server no longer knows the conversation, so the helper opens it again there.
var errVoiceGone = errors.New("The icebath server no longer knows this voice conversation.")

// errWholeRecordings refuses a conversation that listens by itself on a source that delivers whole recordings only.
var errWholeRecordings = errors.New("This microphone delivers whole recordings only, so it serves push to talk and dictation, and not a " +
	"conversation that listens by itself.")

// errSourceEnded ends a helper whose microphone stopped delivering audio by itself without saying why.
var errSourceEnded = errors.New("The microphone stopped delivering audio.")

// errUnplayed ends a reading aloud a clip of which the speaker stopped short of its end.
var errUnplayed = errors.New("The speaker could not play all of the speech.")

// errStalled ends a reading aloud whose speaker took no audio for its stall wait.
var errStalled = errors.New("The speaker took no audio for too long, so reading aloud stopped.")

// VoiceSource is where a voice helper hears the user: a microphone of this computer, or the program's own audio path. Its methods are
// those of audio.Capture, so audio.Microphone and audio.TermuxMicrophone are sources. A helper starts it when it needs audio, stops it
// when it no longer does and when it ends, and may start it again.
type VoiceSource interface {
	// Start opens the source and returns what it hears: 16-bit mono samples at 16 kHz in blocks of any length. The channel closes when
	// Stop is called, when ctx ends, or when the source fails, which Err then tells.
	Start(ctx context.Context) (<-chan []int16, error)
	// Stop closes the source. The blocks it still holds are delivered before the channel closes.
	Stop() error
	// Live reports whether blocks arrive while the user speaks. A source that is not live delivers the whole recording when it stops,
	// and serves push to talk and dictation only.
	Live() bool
	// Err returns why the source ended by itself, or nil.
	Err() error
}

// VoiceSink is where a voice helper plays audio: a speaker of this computer, or the program's own audio path. The helper calls Clip,
// Write and End from one goroutine, in order, and Cut from any goroutine. What a sink tells about each clip is what the helper reports
// to the server as played, and the server tells the model from those reports which words of a spoken reply the user heard before
// talking over it, so a sink tells what sounded, not what it was given.
type VoiceSink interface {
	// Tells reports whether the sink tells what sounded through the sounded function of each clip. A conversation on a sink that cannot
	// tell reports no playback, so the server reckons it from the audio's length, and reading aloud ends once the speech arrived whole.
	Tells() bool
	// Clip starts a clip in format, one the program listed: PCM in its encoding, rate and channels, or a whole file in format.Container.
	// sounded is told, without blocking, how much of the clip has sounded: as often as the sink knows while the clip plays, and once
	// more with finished set when the clip ended, with short set when it stopped before its end other than by Cut, such as when
	// nothing could play it. A sentence with a clip that stopped short is not reported played to its end. The clip before it ends there
	// if End was not called for it.
	Clip(format *speechv1.AudioFormat, sounded func(played time.Duration, finished, short bool)) error
	// Write passes the next bytes of the current clip. It may wait while the clip is far ahead of the speaker, and fails once Cut dropped
	// the clip.
	Write(data []byte) error
	// End marks the current clip complete.
	End()
	// Cut stops what plays at once and drops every clip started before it.
	Cut()
}

// AudioDevice is a microphone or a speaker of this computer.
type AudioDevice struct {
	// Name is the device's name, and Host the audio system it belongs to, such as ALSA
	Name, Host string
	// Default is set for the device the system uses when nothing is chosen
	Default bool
	// Value selects the device in the Microphone and Speaker options of the voice helpers: its name, with its audio system when
	// several devices share the name
	Value string
}

// Microphones returns the microphones of this computer in system order, which the voice helpers record from. SpeechService.Microphones
// lists those of the server's computer.
func Microphones() ([]AudioDevice, error) {
	return devices(speechvoice.Microphones())
}

// Speakers returns the speakers of this computer in system order, which the voice helpers play on. SpeechService.Speakers lists those
// of the server's computer.
func Speakers() ([]AudioDevice, error) {
	return devices(speechvoice.Speakers())
}

// devices converts listed audio devices to their public form.
func devices(found []speechvoice.AudioDevice, err error) ([]AudioDevice, error) {
	if err != nil {
		return nil, err
	}
	out := make([]AudioDevice, 0, len(found))
	for _, d := range found {
		out = append(out, AudioDevice{Name: d.Name, Host: d.Host, Default: d.Default, Value: d.Value})
	}
	return out, nil
}

// selector turns a device choice into what pkg/audio takes: nil for the system default, an index, or words of the device's name.
func selector(choice string) any {
	choice = strings.TrimSpace(choice)
	if choice == "" {
		return nil
	}
	if index, err := strconv.Atoi(choice); err == nil {
		return index
	}
	return choice
}

// voiceSource returns the source a helper hears: the program's own, or the microphone of this computer that choice selects.
func voiceSource(given VoiceSource, choice string) (VoiceSource, error) {
	if given != nil {
		return given, nil
	}
	capture, err := audio.OpenMicrophone(selector(choice))
	if err != nil {
		return nil, err
	}
	return capture, nil
}

// poke wakes whoever waits on ch without waiting for it.
func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// lasting reports whether err is one that opening a stream again cannot mend.
func lasting(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeNotFound, connect.CodePermissionDenied,
		connect.CodeUnauthenticated, connect.CodeUnimplemented, connect.CodeOutOfRange:
		return true
	}
	return errors.Is(err, ErrClosed)
}

// relay hands a helper's events to the program's receiver in order, one at a time, from one goroutine, so a slow receiver never holds
// the helper up.
type relay[T any] struct {
	to      func(T)
	mu      sync.Mutex
	waiting []T
	shut    bool
	wake    chan struct{}
	// done is closed once every event was delivered after end
	done chan struct{}
}

// newRelay returns a relay to the receiver to. Without a receiver it delivers nothing and starts nothing.
func newRelay[T any](to func(T)) *relay[T] {
	r := &relay[T]{to: to, wake: make(chan struct{}, 1), done: make(chan struct{})}
	if to == nil {
		r.shut = true
		close(r.done)
		return r
	}
	go r.deliver()
	return r
}

// post queues item for the receiver.
func (r *relay[T]) post(item T) {
	r.mu.Lock()
	if r.shut {
		r.mu.Unlock()
		return
	}
	r.waiting = append(r.waiting, item)
	r.mu.Unlock()
	poke(r.wake)
}

// end refuses every later event. The delivering goroutine delivers what waits, then ends and closes done.
func (r *relay[T]) end() {
	r.mu.Lock()
	r.shut = true
	r.mu.Unlock()
	poke(r.wake)
}

// deliver gives the waiting events to the receiver, oldest first, until the relay ended and nothing waits.
func (r *relay[T]) deliver() {
	defer close(r.done)
	for {
		r.mu.Lock()
		if len(r.waiting) == 0 {
			shut := r.shut
			r.mu.Unlock()
			if shut {
				return
			}
			<-r.wake
			continue
		}
		item := r.waiting[0]
		var zero T
		r.waiting[0] = zero
		r.waiting = r.waiting[1:]
		r.mu.Unlock()
		r.to(item)
	}
}

// speaker plays on a speaker of this computer through pkg/audio, whose player tells what sounded of PCM and of 16-bit WAV files to
// the sample, and of other files as long as a player program played them.
type speaker struct {
	player *audio.Player
	mu     sync.Mutex
	// sounded tells about the clip open in the speaker
	sounded func(time.Duration, bool, bool)
	// cuts counts the cuts, and at is the count when the open clip started, so a clip the player ended cut while no cut came stopped
	// short
	cuts, at int
}

// newSpeaker returns a speaker on the speaker of this computer that choice selects.
func newSpeaker(choice string) *speaker {
	return &speaker{player: audio.NewPlayer(selector(choice), nil)}
}

// speakerOutput is what a speaker of this computer plays: 16-bit mono PCM at the voice's own rate, and WAV files. The server turns
// speech it has as other files into PCM.
func speakerOutput() []*speechv1.AudioFormat {
	return []*speechv1.AudioFormat{{Encoding: speechv1.Encoding_ENCODING_PCM_S16LE, Channels: 1},
		{Encoding: speechv1.Encoding_ENCODING_FILE, Container: "wav"}}
}

// Tells reports that the player tells what sounded.
func (s *speaker) Tells() bool { return true }

func (s *speaker) Clip(format *speechv1.AudioFormat, sounded func(time.Duration, bool, bool)) error {
	container, rate := "pcm", int(format.GetSampleRate())
	if format.GetEncoding() == speechv1.Encoding_ENCODING_FILE {
		container, rate = strings.TrimPrefix(format.GetContainer(), "."), 0
	}
	// The player is called without the lock, so a finish it tells at once never waits for it.
	s.mu.Lock()
	at := s.cuts
	s.mu.Unlock()
	if err := s.player.Clip(container, rate); err != nil {
		return err
	}
	s.mu.Lock()
	s.sounded, s.at = sounded, at
	s.mu.Unlock()
	s.player.Follow(func(played time.Duration) { sounded(played, false, false) })
	return nil
}

func (s *speaker) Write(data []byte) error {
	return s.player.Write(data)
}

// End marks the clip complete. The player tells its end once its last samples sounded, cut when it stopped before its end, which is
// short unless a cut of the speaker stopped it.
func (s *speaker) End() {
	s.mu.Lock()
	sounded, at := s.sounded, s.at
	s.mu.Unlock()
	if sounded == nil {
		return
	}
	s.player.End(func(played time.Duration, cut bool) {
		s.mu.Lock()
		short := cut && at == s.cuts
		s.mu.Unlock()
		sounded(played, true, short)
	})
}

func (s *speaker) Cut() {
	s.mu.Lock()
	s.cuts++
	s.mu.Unlock()
	s.player.Cut()
}

// close stops the speaker's player.
func (s *speaker) close() {
	s.player.Close()
}

// VoiceTransport says how a conversation's stream reaches the server.
type VoiceTransport int

const (
	// VoiceAuto runs a conversation over VoiceService.Duplex, and over VoiceService.Open with ordered Push calls when the connection
	// cannot stream requests, which a server that answers over HTTP/1 shows. A client that moves to another server finds out again.
	VoiceAuto VoiceTransport = iota
	// VoiceDuplex runs a conversation over VoiceService.Duplex only.
	VoiceDuplex
	// VoicePush runs a conversation over VoiceService.Open with ordered Push calls, for a path that passes no request stream although it
	// speaks HTTP/2, such as a proxy that holds request bodies back.
	VoicePush
)

// VoiceOptions say how a conversation hears, plays and talks to the server. A field left at its zero value follows the profile's
// voice settings or the default the field names.
type VoiceOptions struct {
	// Profile is the profile whose settings, voices and sessions the conversation uses. Empty takes the window's profile
	Profile string
	// Session is the session the conversation talks in. Empty starts a new session with the first message
	Session string
	// Surface is what the conversation names itself on the sessions it writes and on approval prompts. Empty takes the kind of client
	// the window declared
	Surface string
	// Microphone selects the microphone of this computer the conversation hears when Source is nil: empty for the system default, an
	// index, or words of the device's name, such as an AudioDevice's Value
	Microphone string
	// Speaker selects the speaker of this computer the conversation plays on when Sink is nil, as Microphone does
	Speaker string
	// Source is the program's own audio path to hear instead of a microphone of this computer
	Source VoiceSource
	// Sink is the program's own audio path to play on instead of a speaker of this computer
	Sink VoiceSink
	// Output lists the formats Sink plays, the preferred first: PCM in any encoding, rate and channel count, where a rate of 0 takes the
	// voice's own, and whole files in a container, where an empty container takes any. Empty takes 16-bit mono PCM at the voice's own
	// rate. A speaker of this computer plays 16-bit mono PCM and WAV files, and Output is not used for it
	Output []*speechv1.AudioFormat
	// Speak reads replies aloud. Nil follows voice.speak_replies
	Speak *bool
	// Continuous listens again after each reply until the user goes quiet or says a stop phrase. Nil follows voice.hands_free. HandsFree
	// always listens again
	Continuous *bool
	// Fresh makes a wake phrase start a new session. Nil follows wake_word.start_new_session
	Fresh *bool
	// SpeakScope says which replies are read aloud: "all", every reply in the session while the conversation is open, or "voice_only",
	// only replies to what the conversation said. Empty follows voice.speak_scope
	SpeakScope string
	// ClientVAD has the program mark where speech starts and ends with Press and Release, and the server finds no ends of its own
	ClientVAD bool
	// Endpointing overrides the values the server finds where an utterance ends with
	Endpointing *speechv1.Endpointing
	// Barging overrides the values the server tells with that the user talks over a reply
	Barging *speechv1.Barging
	// Hotword is the program's own wake-word detector for WakeWord: it hears each 30 ms frame of 16 kHz audio while the conversation
	// waits for the wake phrase or replies, and tells the phrase it heard and the profile it belongs to, empty for the conversation's
	// own. Nil lets the server listen for the phrase
	Hotword func(frame []int16) (phrase, profile string, heard bool)
	// OwnWake has WakeWord wait for the program to call Woke, for a program that hears the wake phrase by itself without Hotword
	OwnWake bool
	// Transport says how the conversation's stream reaches the server. Zero is VoiceAuto
	Transport VoiceTransport
	// Progress is how much more of a sentence must have sounded before the conversation tells the server again while it plays. Zero
	// tells it each detector frame, VoiceReady.frame_ms, and a negative step tells only when each sentence ended
	Progress time.Duration
	// Linger is how long the microphone stays open after the conversation stopped needing audio. Zero takes VoiceLinger, and a negative
	// linger keeps it open from the first time the conversation needs it until the conversation ends
	Linger time.Duration
	// Reopen is how long the conversation takes the same conversation back after its stream broke. Zero takes VoiceReopen, and a
	// negative wait starts a new conversation in the same session at once
	Reopen time.Duration
	// StopWait is how long the conversation waits for the server to end it when it ends. Zero takes VoiceStopWait
	StopWait time.Duration
	// Events receives the conversation's events in order, one at a time, from one goroutine, and must return quickly: every event the
	// server sends, reply audio included, and a notice of the helper's own each time the stream broke and the helper takes the
	// conversation back
	Events func(*speechv1.DuplexEvent)
}

// Conversation is a spoken conversation with a session that runs on the server while this client hears the user and plays the replies.
// The server finds where speech starts and ends, transcribes it, sends it to the session, reads the reply aloud sentence by sentence,
// lets the user talk over it and drops the speaker's echo. The conversation streams the microphone while the stage the server reports
// needs it, plays each sentence's audio in order, tells the server as each sentence sounds and when it sounded to its end or stopped
// short, as the sink tells it (VoiceSink.Tells), and stops playing at once when the server cuts the reply. A broken stream is taken
// back within the time the server keeps the conversation, on whatever server a client made with Connect moved to, and a new
// conversation starts in the same session after that. A Conversation is safe for use by several goroutines.
type Conversation struct {
	client  *Client
	opts    VoiceOptions
	trigger speechv1.Trigger
	source  VoiceSource
	live    bool
	sink    VoiceSink
	// tells is set when the sink tells what sounded, so the conversation reports playback, which the server then takes at its word
	tells bool
	// speaker is the speaker of this computer the conversation opened, nil when it plays on the program's sink
	speaker *speaker
	output  []*speechv1.AudioFormat
	box     *relay[*speechv1.DuplexEvent]
	// life lasts until the conversation ends, and work counts the goroutines that run until then
	life context.Context
	end  context.CancelFunc
	work sync.WaitGroup
	// quit asks the conversation to end, over is closed once no stream runs it, gone once every goroutine of the helper ended, and done
	// once the program was told every event as well
	quit     chan struct{}
	quitOnce sync.Once
	over     chan struct{}
	gone     chan struct{}
	done     chan struct{}
	// sinkMu orders a clip's start against a cut, so no clip of a cut reply starts after the cut, and sinkShut is set under it once the
	// conversation let the sink go, after which nothing reaches the sink
	sinkMu   sync.Mutex
	sinkShut bool
	// feedKick wakes the goroutine that feeds the microphone and the controls, outKick the sender, and cueKick the player
	feedKick, outKick, cueKick chan struct{}

	mu sync.Mutex
	// id is the conversation on the server, and ready, stage and session what the server told of it
	id      string
	ready   *speechv1.VoiceReady
	stage   speechv1.VoiceStage
	session string
	ended   *speechv1.VoiceEnded
	cause   error
	closed  bool
	// linked is set while a stream runs the conversation, and transport is how it runs
	linked    bool
	transport VoiceTransport
	// half is the server, as Reach names it, that answered a request stream over HTTP/1, so the conversation pushes there
	half      string
	halfKnown bool
	// sequence numbers the pushes into the conversation
	sequence int64
	// pressed is set from a press or a wake detection until the stage the server reports next, or until the release for a source that is
	// not live, and has the microphone stream meanwhile
	pressed bool
	// asks are the program's controls, out the parts waiting for the stream, and cues the reply waiting for the sink
	asks []voiceAsk
	out  []*speechv1.DuplexRequest
	cues []voiceCue
	// epoch counts the cuts: the cues, clips and reports of a reply that was cut carry an older epoch and go no further
	epoch int
	// voiced are the sentences of the reply that did not sound to their end yet, in order
	voiced map[int32]*voiced
	order  []int32
}

// voiceAsk is a control of the program on its way to the server, in order with the microphone's audio.
type voiceAsk struct {
	part *speechv1.DuplexRequest
	// press opens the microphone to the server until the next stage, and release sends what the microphone heard before it first
	press, release bool
}

// voiceCue is a part of the reply on its way to the sink.
type voiceCue struct {
	epoch    int
	sentence *speechv1.ReplySentence
	audio    *speechv1.ReplyAudio
}

// voiced is a sentence of the reply as it sounds.
type voiced struct {
	index int32
	// clips counts the clips started and not ended, sounded how long the ended ones sounded, and playing how much of the one playing
	// sounded
	clips   int
	sounded time.Duration
	playing time.Duration
	// complete is set once the sentence's last audio arrived, short once a clip of it stopped before its end, and reported is how much
	// of it the server was told
	complete, short bool
	reported        time.Duration
}

// voiceOpening is the outcome of opening a source.
type voiceOpening struct {
	blocks <-chan []int16
	err    error
}

// controlPart returns the request that carries a control of kind.
func controlPart(kind speechv1.ControlKind, on bool) *speechv1.DuplexRequest {
	return &speechv1.DuplexRequest{Part: &speechv1.DuplexRequest_Control{Control: &speechv1.Control{Kind: kind, On: on}}}
}

// audioPart returns the request that carries block as 16-bit little-endian PCM.
func audioPart(block []int16) *speechv1.DuplexRequest {
	return &speechv1.DuplexRequest{Part: &speechv1.DuplexRequest_Audio{Audio: vad.Bytes(block)}}
}

// PushToTalk starts a conversation the user talks in by pressing: Press starts listening, and the server ends the utterance where the
// user stops talking, or Release ends it. It returns once the server opened the conversation and told its values (Ready). ctx bounds
// the conversation: when it ends, the conversation ends with its cause.
func (c *Client) PushToTalk(ctx context.Context, opts VoiceOptions) (*Conversation, error) {
	return c.converse(ctx, opts, speechv1.Trigger_TRIGGER_PUSH)
}

// HandsFree starts a conversation that always listens: the server hears the user from the start and again after each reply, and the
// user talks over a reply to cut it. It returns once the server opened the conversation. ctx bounds the conversation.
func (c *Client) HandsFree(ctx context.Context, opts VoiceOptions) (*Conversation, error) {
	return c.converse(ctx, opts, speechv1.Trigger_TRIGGER_OPEN)
}

// WakeWord starts a conversation that waits for the wake phrase. The server listens for it on this client's microphone or on its own,
// as wake_word.capture decides (VoiceReady.wake_capture), unless the program hears the phrase itself with Hotword, or with OwnWake and
// Woke. After the phrase it listens, and waits for the phrase again after the exchange. It returns once the server opened the
// conversation. ctx bounds the conversation.
func (c *Client) WakeWord(ctx context.Context, opts VoiceOptions) (*Conversation, error) {
	trigger := speechv1.Trigger_TRIGGER_WAKE_SERVER
	if opts.Hotword != nil || opts.OwnWake {
		trigger = speechv1.Trigger_TRIGGER_WAKE_CLIENT
	}
	return c.converse(ctx, opts, trigger)
}

// converse opens a conversation that trigger starts listening in.
func (c *Client) converse(ctx context.Context, opts VoiceOptions, trigger speechv1.Trigger) (*Conversation, error) {
	source, err := voiceSource(opts.Source, opts.Microphone)
	if err != nil {
		return nil, err
	}
	if !source.Live() && trigger != speechv1.Trigger_TRIGGER_PUSH {
		return nil, errWholeRecordings
	}
	v := &Conversation{client: c, opts: opts, trigger: trigger, source: source, live: source.Live(), sink: opts.Sink, output: opts.Output,
		quit: make(chan struct{}), over: make(chan struct{}), gone: make(chan struct{}), done: make(chan struct{}),
		feedKick: make(chan struct{}, 1), outKick: make(chan struct{}, 1), cueKick: make(chan struct{}, 1), voiced: map[int32]*voiced{}}
	switch {
	case v.sink == nil:
		v.speaker = newSpeaker(opts.Speaker)
		v.sink, v.output = v.speaker, speakerOutput()
	case len(v.output) == 0:
		v.output = []*speechv1.AudioFormat{{Encoding: speechv1.Encoding_ENCODING_PCM_S16LE, Channels: 1}}
	}
	v.tells = v.sink.Tells()
	v.box = newRelay(opts.Events)
	v.life, v.end = context.WithCancel(context.WithoutCancel(ctx))
	l, first, err := v.dial(ctx, v.start("", opts.Session))
	if err != nil {
		v.end()
		if v.speaker != nil {
			v.speaker.close()
		}
		v.box.end()
		return nil, err
	}
	v.take(first)
	v.work.Add(2)
	go v.feed()
	go v.play()
	go v.run(l)
	go v.supervise(ctx)
	return v, nil
}

// start returns the request that opens the conversation in session, or takes the conversation resume back. It says the conversation
// reports playback when its sink tells what sounded, so the server takes the reports at their word from the first reply on.
func (v *Conversation) start(resume, session string) *speechv1.VoiceStart {
	o := v.opts
	return &speechv1.VoiceStart{Profile: o.Profile, SessionId: session, Surface: o.Surface,
		Input:  &speechv1.AudioFormat{Encoding: speechv1.Encoding_ENCODING_PCM_S16LE, SampleRate: vad.Rate, Channels: 1},
		Output: v.output, Trigger: v.trigger, Continuous: o.Continuous, Endpointing: o.Endpointing, Barging: o.Barging, Speak: o.Speak,
		ClientVad: o.ClientVAD, Resume: resume, Fresh: o.Fresh, SpeakScope: o.SpeakScope, ReportsPlayback: v.tells}
}

// voiceLine is one stream of a conversation: a Duplex stream, or an Open stream with the pushes that go with it.
type voiceLine struct {
	ctx    context.Context
	cancel context.CancelFunc
	voices speechv1connect.VoiceServiceClient
	push   bool
	duplex speechv1connect.VoiceServiceDuplexClientStream
	open   speechv1connect.VoiceServiceOpenClientStream
	// sent is closed once the line's sender ended, nil while none runs
	sent chan struct{}
}

// receive returns the next event of the line.
func (l *voiceLine) receive() (*speechv1.DuplexEvent, error) {
	if l.push {
		return l.open.Receive()
	}
	return l.duplex.Receive()
}

// close ends the line's stream.
func (l *voiceLine) close() {
	l.cancel()
	if l.push {
		l.open.Close()
	} else {
		l.duplex.Close()
	}
}

// drop ends the line once its sender ended.
func (l *voiceLine) drop() {
	l.cancel()
	if l.sent != nil {
		<-l.sent
	}
	l.close()
}

// halfDuplex reports whether the answer to a call came over HTTP/1, which carries no request stream: the server refused the stream for
// it, or a path in between answered it over HTTP/1 anyway.
func halfDuplex(info *connect.CallInfo) bool {
	answer, ok := info.TransportInfo.(*connecthttp.ClientInfo)
	if !ok {
		return false
	}
	return answer.ResponseStatus() == http.StatusHTTPVersionNotSupported ||
		answer.ResponseStatus() == http.StatusOK && strings.HasPrefix(answer.ResponseProto(), "HTTP/1")
}

// failure returns why opening a line failed: parent's cause when parent ended, else err.
func failure(parent context.Context, err error) error {
	if parent.Err() != nil {
		return context.Cause(parent)
	}
	return err
}

// dial opens a stream of the conversation with start and returns it with its first event, the ready event. It runs over Duplex unless
// the options or the server the client reaches say otherwise, and over Open when the connection turns out to carry no request stream.
// parent bounds the opening only.
func (v *Conversation) dial(parent context.Context, start *speechv1.VoiceStart) (*voiceLine, *speechv1.DuplexEvent, error) {
	voices := speechv1connect.NewVoiceServiceClient(v.client.conn)
	reach := v.client.Reach().Server
	v.mu.Lock()
	push := v.opts.Transport == VoicePush || v.opts.Transport == VoiceAuto && v.halfKnown && v.half == reach
	v.mu.Unlock()
	if !push {
		l, first, half, err := v.duplex(parent, voices, start)
		switch {
		case err == nil:
			return v.established(l, first, VoiceDuplex)
		case !half || v.opts.Transport == VoiceDuplex:
			return nil, nil, err
		}
		v.mu.Lock()
		v.half, v.halfKnown = reach, true
		v.mu.Unlock()
	}
	ctx, cancel := context.WithCancel(v.life)
	stop := context.AfterFunc(parent, cancel)
	defer stop()
	stream, err := voices.Open(ctx, start)
	if err != nil {
		cancel()
		return nil, nil, failure(parent, err)
	}
	l := &voiceLine{ctx: ctx, cancel: cancel, voices: voices, push: true, open: stream}
	first, err := stream.Receive()
	if err != nil {
		l.close()
		return nil, nil, failure(parent, err)
	}
	return v.established(l, first, VoicePush)
}

// duplex opens a Duplex stream with start and returns it with its first event. half reports a failure because the connection carries no
// request stream.
func (v *Conversation) duplex(parent context.Context, voices speechv1connect.VoiceServiceClient,
	start *speechv1.VoiceStart) (l *voiceLine, first *speechv1.DuplexEvent, half bool, err error) {
	ctx, cancel := context.WithCancel(v.life)
	stop := context.AfterFunc(parent, cancel)
	defer stop()
	called, info := connect.NewClientContext(ctx)
	stream, err := voices.Duplex(called)
	if err != nil {
		cancel()
		return nil, nil, false, failure(parent, err)
	}
	l = &voiceLine{ctx: ctx, cancel: cancel, voices: voices, duplex: stream}
	// A send that fails because the stream ended leaves the reason to the receive.
	opening := &speechv1.DuplexRequest{Part: &speechv1.DuplexRequest_Start{Start: start}}
	if err := stream.Send(opening); err != nil && !errors.Is(err, io.EOF) {
		l.close()
		return nil, nil, halfDuplex(info), failure(parent, err)
	}
	if first, err = stream.Receive(); err != nil {
		l.close()
		return nil, nil, halfDuplex(info), failure(parent, err)
	}
	return l, first, false, nil
}

// established checks that a line opened with the ready event and records how it runs.
func (v *Conversation) established(l *voiceLine, first *speechv1.DuplexEvent, transport VoiceTransport) (*voiceLine,
	*speechv1.DuplexEvent, error) {
	if first.GetReady() == nil {
		l.close()
		return nil, nil, errors.New("The icebath server opened the voice conversation without telling its values first.")
	}
	v.mu.Lock()
	v.transport = transport
	v.mu.Unlock()
	return l, first, nil
}

// run drives the conversation over its streams: it reads each stream's events and opens the conversation again when a stream broke,
// until the server ended the conversation, the conversation was asked to end, or it cannot go on.
func (v *Conversation) run(l *voiceLine) {
	defer close(v.over)
	for {
		err := v.pump(l)
		l.drop()
		v.mu.Lock()
		v.linked = false
		ended := v.ended != nil
		v.mu.Unlock()
		if ended || v.quitting() {
			return
		}
		broke := time.Now()
		v.broken(err)
		next, first, err := v.redial(broke)
		if err != nil {
			if !errors.Is(err, errQuit) {
				v.failWith(err)
			}
			return
		}
		v.take(first)
		l = next
	}
}

// pump reads the events of l until the server ended the conversation, which it returns nil for, or until the stream broke, which it
// returns the error of. A sender sends the conversation's parts on l meanwhile.
func (v *Conversation) pump(l *voiceLine) error {
	l.sent = make(chan struct{})
	go v.sender(l)
	for {
		e, err := l.receive()
		if err != nil {
			return err
		}
		if v.take(e) {
			return nil
		}
	}
}

// broken lets the speaker go quiet and drops the audio and the playback reports a broken stream left, since the server cut the reply
// and dropped what it heard when the stream left, and tells the program.
func (v *Conversation) broken(err error) {
	v.cutPlayback()
	v.mu.Lock()
	v.out = slices.DeleteFunc(v.out, func(part *speechv1.DuplexRequest) bool {
		_, audio := part.GetPart().(*speechv1.DuplexRequest_Audio)
		return audio || part.GetPlayed() != nil
	})
	v.pressed, v.stage = false, speechv1.VoiceStage_VOICE_STAGE_UNSPECIFIED
	v.mu.Unlock()
	poke(v.feedKick)
	said := "Voice mode lost its stream to the icebath server and takes the conversation back."
	if errors.Is(err, ErrMoved) {
		said = "This client moved to another icebath server, and voice mode takes the conversation up there."
	}
	v.box.post(&speechv1.DuplexEvent{Event: &speechv1.DuplexEvent_Notice{Notice: said}})
}

// redial opens the conversation again after its stream broke: the same conversation while the server may keep it, and a new one in
// the same session after that, or once the server no longer has it, as on a server a client made with Connect moved to. It tries again
// after a pause that doubles from 250 milliseconds up to 5 seconds, at once after such a move, and gives up on an error that trying
// again cannot mend or when the conversation is asked to end.
func (v *Conversation) redial(broke time.Time) (*voiceLine, *speechv1.DuplexEvent, error) {
	pause := voicePause
	for {
		if v.quitting() {
			return nil, nil, errQuit
		}
		v.mu.Lock()
		id, session := v.id, v.session
		v.mu.Unlock()
		resume := ""
		if id != "" && time.Since(broke) < v.reopen() {
			resume = id
		} else {
			session = v.held(session)
		}
		l, first, err := v.dial(v.life, v.start(resume, session))
		switch {
		case err == nil:
			return l, first, nil
		case v.quitting():
			return nil, nil, errQuit
		case resume != "" && connect.CodeOf(err) == connect.CodeFailedPrecondition:
			// The server keeps the conversation no longer, so a new one starts at once.
			v.mu.Lock()
			v.id = ""
			v.mu.Unlock()
			continue
		case lasting(err):
			return nil, nil, err
		case errors.Is(err, ErrMoved):
			// The client reaches another server, where the stream opens at once.
			pause = voicePause
			continue
		}
		timer := time.NewTimer(pause)
		select {
		case <-v.quit:
			timer.Stop()
			return nil, nil, errQuit
		case <-v.life.Done():
			timer.Stop()
			return nil, nil, errQuit
		case <-timer.C:
		}
		pause = min(2*pause, voicePauseMost)
	}
}

// held returns session when the server the client reaches has it, and empty when that server has no such session, so a new
// conversation there starts a new session.
func (v *Conversation) held(session string) string {
	if session == "" {
		return ""
	}
	v.mu.Lock()
	profile := v.ready.GetProfile()
	v.mu.Unlock()
	_, err := sessionsv1connect.NewSessionServiceClient(v.client.conn).Get(v.life, &sessionsv1.GetRequest{Id: session, Profile: profile})
	if connect.CodeOf(err) == connect.CodeNotFound {
		return ""
	}
	return session
}

// take applies an event of the server to the conversation and passes it to the program. It reports whether the event ended the
// conversation.
func (v *Conversation) take(e *speechv1.DuplexEvent) bool {
	over := false
	switch part := e.GetEvent().(type) {
	case *speechv1.DuplexEvent_Ready:
		v.mu.Lock()
		if part.Ready.GetConversation() != v.id {
			// A new conversation numbers its pushes from the start.
			v.sequence = 0
		}
		v.id, v.ready, v.linked = part.Ready.GetConversation(), part.Ready, true
		v.session = cmp.Or(part.Ready.GetSessionId(), v.session)
		v.mu.Unlock()
		poke(v.feedKick)
	case *speechv1.DuplexEvent_State:
		v.mu.Lock()
		v.stage = part.State.GetStage()
		if v.live {
			v.pressed = false
		}
		v.mu.Unlock()
		poke(v.feedKick)
	case *speechv1.DuplexEvent_Submitted:
		v.mu.Lock()
		v.session = cmp.Or(part.Submitted.GetSessionId(), v.session)
		v.mu.Unlock()
	case *speechv1.DuplexEvent_Sentence:
		v.cue(voiceCue{sentence: part.Sentence})
	case *speechv1.DuplexEvent_Audio:
		v.cue(voiceCue{audio: part.Audio})
	case *speechv1.DuplexEvent_Cut:
		v.cutPlayback()
	case *speechv1.DuplexEvent_Ended:
		v.mu.Lock()
		v.ended = part.Ended
		v.mu.Unlock()
		v.cutPlayback()
		over = true
	}
	v.box.post(e)
	return over
}

// post queues a part for the server. v.mu is held.
func (v *Conversation) post(part *speechv1.DuplexRequest) {
	v.out = append(v.out, part)
	poke(v.outKick)
}

// report queues a playback report while a stream runs the conversation. v.mu is held.
func (v *Conversation) report(played *speechv1.Played) {
	if v.linked {
		v.post(&speechv1.DuplexRequest{Part: &speechv1.DuplexRequest_Played{Played: played}})
	}
}

// next returns the next part to send on l, with the audio that waits behind audio joined up to audioMost, or nil once l ended.
func (v *Conversation) next(l *voiceLine) *speechv1.DuplexRequest {
	for {
		v.mu.Lock()
		if len(v.out) > 0 {
			part, n := v.out[0], 1
			if first, ok := part.GetPart().(*speechv1.DuplexRequest_Audio); ok {
				joined := slices.Clone(first.Audio)
				for n < len(v.out) && len(joined) < audioMost {
					more, ok := v.out[n].GetPart().(*speechv1.DuplexRequest_Audio)
					if !ok {
						break
					}
					joined = append(joined, more.Audio...)
					n++
				}
				part = &speechv1.DuplexRequest{Part: &speechv1.DuplexRequest_Audio{Audio: joined}}
			}
			clear(v.out[:n])
			v.out = v.out[n:]
			v.mu.Unlock()
			return part
		}
		v.mu.Unlock()
		select {
		case <-v.outKick:
		case <-l.ctx.Done():
			return nil
		}
	}
}

// sender sends the conversation's parts on l in order until l ended. A control that a broken stream did not take goes first on the
// next stream.
func (v *Conversation) sender(l *voiceLine) {
	defer close(l.sent)
	for {
		part := v.next(l)
		if part == nil {
			return
		}
		err := v.send(l, part)
		if err == nil {
			continue
		}
		switch part.GetPart().(type) {
		case *speechv1.DuplexRequest_Audio, *speechv1.DuplexRequest_Played:
		default:
			v.mu.Lock()
			v.out = slices.Insert(v.out, 0, part)
			v.mu.Unlock()
		}
		if !errors.Is(err, io.EOF) {
			// The stream broke, so its reading ends too and the conversation opens again.
			l.cancel()
		}
		return
	}
}

// send sends one part on l: on the Duplex stream, or as the next numbered push, sent again with its number after a failure that may
// pass until the push is taken, and taken as sent when the server took that number before.
func (v *Conversation) send(l *voiceLine, part *speechv1.DuplexRequest) error {
	if !l.push {
		return l.duplex.Send(part)
	}
	v.mu.Lock()
	v.sequence++
	sequence, id := v.sequence, v.id
	v.mu.Unlock()
	pause := voicePause
	for {
		reply, err := l.voices.Push(l.ctx, &speechv1.PushRequest{Conversation: id, Request: part, Sequence: sequence})
		switch {
		case err == nil && reply.GetRefusal() == speechv1.PushRefusal_PUSH_REFUSAL_UNKNOWN:
			return errVoiceGone
		case err == nil:
			// Taken, or refused for good: an ended conversation tells its end on the stream, and a part out of order was taken before.
			return nil
		case l.ctx.Err() != nil:
			return io.EOF
		case lasting(err):
			return err
		}
		timer := time.NewTimer(pause)
		select {
		case <-l.ctx.Done():
			timer.Stop()
			return io.EOF
		case <-timer.C:
		}
		pause = min(2*pause, voicePauseMost)
	}
}

// wants returns whether the conversation needs the microphone, and whether what the microphone hears goes to the server: while the
// server listens, while it replies and lets the user talk over the reply, while it waits for a wake phrase it hears on this client's
// audio, while the program's hotword detector listens, and from a press until the stage the server reports next. v.mu is held.
func (v *Conversation) wants() (open, send bool) {
	if v.ready == nil {
		return false, false
	}
	if !v.live {
		return v.pressed, v.pressed
	}
	if v.pressed {
		return true, true
	}
	switch v.stage {
	case speechv1.VoiceStage_VOICE_STAGE_LISTENING, speechv1.VoiceStage_VOICE_STAGE_HEARING:
		return true, true
	case speechv1.VoiceStage_VOICE_STAGE_THINKING, speechv1.VoiceStage_VOICE_STAGE_SPEAKING:
		barge := v.ready.GetBarging().GetEnabled()
		return barge || v.hearsWake(), barge
	case speechv1.VoiceStage_VOICE_STAGE_WAITING_WAKE:
		if v.ready.GetTrigger() == speechv1.Trigger_TRIGGER_WAKE_SERVER {
			client := v.ready.GetWakeCapture() == speechconfig.CaptureClient
			return client, client
		}
		return v.hearsWake(), false
	}
	return false, false
}

// wanted is wants for a caller that does not hold v.mu.
func (v *Conversation) wanted() (open, send bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.wants()
}

// hearsWake reports whether the program's hotword detector listens in this conversation. v.mu is held.
func (v *Conversation) hearsWake() bool {
	return v.opts.Hotword != nil && v.ready.GetTrigger() == speechv1.Trigger_TRIGGER_WAKE_CLIENT
}

// detects reports whether the program's hotword detector hears the microphone at this stage: while the conversation waits for the
// wake phrase, and while it replies, so the phrase cuts the reply. v.mu is held.
func (v *Conversation) detects() bool {
	if !v.hearsWake() {
		return false
	}
	switch v.stage {
	case speechv1.VoiceStage_VOICE_STAGE_WAITING_WAKE, speechv1.VoiceStage_VOICE_STAGE_THINKING, speechv1.VoiceStage_VOICE_STAGE_SPEAKING:
		return true
	}
	return false
}

// linger returns how long the microphone stays open after the conversation stopped needing audio, negative to keep it open.
func (v *Conversation) linger() time.Duration {
	if v.opts.Linger == 0 {
		return VoiceLinger
	}
	return v.opts.Linger
}

// reopen returns how long the conversation takes the same conversation back after its stream broke.
func (v *Conversation) reopen() time.Duration {
	if v.opts.Reopen == 0 {
		return VoiceReopen
	}
	return v.opts.Reopen
}

// stopWait returns how long the conversation waits for the server to end it.
func (v *Conversation) stopWait() time.Duration {
	if v.opts.StopWait <= 0 {
		return VoiceStopWait
	}
	return v.opts.StopWait
}

// step returns how much more of a sentence must have sounded before the server is told again while it plays, 0 to tell only its end.
// v.mu is held.
func (v *Conversation) step() time.Duration {
	switch {
	case v.opts.Progress < 0:
		return 0
	case v.opts.Progress > 0:
		return v.opts.Progress
	}
	return time.Duration(cmp.Or(v.ready.GetFrameMs(), vad.FrameMS)) * time.Millisecond
}

// feed opens the microphone while the conversation needs audio and closes it once the conversation needed none for its linger, sends
// what it hears while the server needs it, lets the program's hotword detector hear it, and passes the program's controls on in order
// with the audio. It closes the microphone when the conversation ends.
func (v *Conversation) feed() {
	defer v.work.Done()
	var (
		blocks   <-chan []int16
		opening  chan voiceOpening
		linger   *time.Timer
		lingered <-chan time.Time
	)
	framer := audio.NewBlocks(vad.Frame)
	shut := func() {
		if blocks == nil {
			return
		}
		v.source.Stop()
		for range blocks {
		}
		blocks = nil
	}
	defer func() {
		if linger != nil {
			linger.Stop()
		}
		if opening != nil {
			if o := <-opening; o.err == nil {
				blocks = o.blocks
			}
		}
		shut()
	}()
	for {
		v.mu.Lock()
		asks := v.asks
		v.asks = nil
		v.mu.Unlock()
		for _, a := range asks {
			blocks = v.apply(a, blocks)
		}
		open, _ := v.wanted()
		switch {
		case open && blocks == nil && opening == nil:
			opening = make(chan voiceOpening, 1)
			go func(started chan<- voiceOpening) {
				got, err := v.source.Start(v.life)
				started <- voiceOpening{blocks: got, err: err}
			}(opening)
		case open && linger != nil:
			linger.Stop()
			linger, lingered = nil, nil
		case !open && blocks != nil && linger == nil && v.linger() >= 0:
			linger = time.NewTimer(v.linger())
			lingered = linger.C
		}
		select {
		case <-v.life.Done():
			return
		case <-v.feedKick:
		case o := <-opening:
			opening = nil
			if o.err != nil {
				if v.life.Err() == nil {
					v.failWith(o.err)
				}
				return
			}
			blocks = o.blocks
			if open, _ := v.wanted(); !open && !v.live {
				// The press was released while the recorder opened, so the recording it started is no one's.
				shut()
			}
		case block, ok := <-blocks:
			if !ok {
				// The microphone ended by itself: a failure, unless the conversation ends.
				blocks = nil
				if v.life.Err() == nil {
					v.failWith(cmp.Or(v.source.Err(), errSourceEnded))
				}
				return
			}
			v.heard(block, framer)
		case <-lingered:
			linger, lingered = nil, nil
			if open, _ := v.wanted(); !open {
				shut()
			}
		}
	}
}

// apply passes a control of the program on, in order with what the microphone heard. A release sends what the microphone delivered
// before it first, and closes a source that is not live, whose whole recording goes before it. It returns the microphone's blocks.
func (v *Conversation) apply(a voiceAsk, blocks <-chan []int16) <-chan []int16 {
	if a.release && blocks != nil {
		if v.live {
			blocks = v.drain(blocks)
		} else {
			v.source.Stop()
			for block := range blocks {
				v.mu.Lock()
				if v.linked {
					v.post(audioPart(block))
				}
				v.mu.Unlock()
			}
			blocks = nil
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	switch {
	case a.press:
		v.pressed = true
	case a.release:
		v.pressed = false
	}
	v.post(a.part)
	return blocks
}

// drain sends what the microphone delivered so far and returns its blocks, nil once they closed.
func (v *Conversation) drain(blocks <-chan []int16) <-chan []int16 {
	for {
		select {
		case block, ok := <-blocks:
			if !ok {
				return nil
			}
			v.heard(block, nil)
		default:
			return blocks
		}
	}
}

// heard takes a block the microphone heard: the server gets it while the conversation needs it, and the program's hotword detector,
// given a framer, hears it in 30 ms frames while it listens.
func (v *Conversation) heard(block []int16, framer *audio.Blocks) {
	v.mu.Lock()
	if _, send := v.wants(); send && v.linked {
		v.post(audioPart(block))
	}
	detect := v.detects()
	v.mu.Unlock()
	if framer == nil {
		return
	}
	if !detect {
		framer.Flush()
		return
	}
	for _, frame := range framer.Push(block) {
		if phrase, profile, ok := v.opts.Hotword(frame); ok {
			framer.Flush()
			v.woken(phrase, profile, true)
			return
		}
	}
}

// woken tells the server the wake phrase was heard, after the speaker went quiet when a reply played. From the feed it goes in order
// with the audio, and from the program in order with its other controls.
func (v *Conversation) woken(phrase, profile string, fed bool) error {
	v.mu.Lock()
	replying := v.stage == speechv1.VoiceStage_VOICE_STAGE_THINKING || v.stage == speechv1.VoiceStage_VOICE_STAGE_SPEAKING
	v.mu.Unlock()
	if replying {
		v.cutPlayback()
	}
	part := &speechv1.DuplexRequest{Part: &speechv1.DuplexRequest_Woke{Woke: &speechv1.ClientWoke{Phrase: phrase, Profile: profile}}}
	if !fed {
		return v.ask(voiceAsk{part: part, press: true})
	}
	v.mu.Lock()
	v.pressed = true
	v.post(part)
	v.mu.Unlock()
	return nil
}

// cue queues a part of the reply for the sink.
func (v *Conversation) cue(c voiceCue) {
	v.mu.Lock()
	c.epoch = v.epoch
	v.cues = append(v.cues, c)
	v.mu.Unlock()
	poke(v.cueKick)
}

// nextCue returns the next part of the reply, waiting for one, or false once the conversation ended.
func (v *Conversation) nextCue() (voiceCue, bool) {
	for {
		v.mu.Lock()
		if len(v.cues) > 0 {
			c := v.cues[0]
			v.cues[0] = voiceCue{}
			v.cues = v.cues[1:]
			v.mu.Unlock()
			return c, true
		}
		v.mu.Unlock()
		select {
		case <-v.cueKick:
		case <-v.life.Done():
			return voiceCue{}, false
		}
	}
}

// play plays the reply on the sink in sentence order, a clip at a time, until the conversation ends.
func (v *Conversation) play() {
	defer v.work.Done()
	// open is set while a clip of the reply of epoch at is open in the sink
	open, at := false, 0
	for {
		c, ok := v.nextCue()
		if !ok {
			return
		}
		v.mu.Lock()
		epoch := v.epoch
		if c.epoch == epoch && c.sentence != nil {
			v.expect(c.sentence.GetIndex())
		}
		v.mu.Unlock()
		if open && at != epoch {
			// The clip open in the sink belongs to a reply that was cut, which dropped it.
			open = false
		}
		a := c.audio
		if c.epoch != epoch || a == nil {
			continue
		}
		if a.GetFormat() != nil {
			if open {
				v.sink.End()
			}
			open, at = v.clip(c.epoch, a), c.epoch
		}
		if open && len(a.GetData()) > 0 {
			if err := v.sink.Write(a.GetData()); err != nil {
				// What the sink did not take never sounds, so the sentence did not play to its end.
				v.shorten(c.epoch, a.GetSentence())
				v.sink.End()
				open = false
			}
		}
		if a.GetLast() {
			// The sentence is whole before its last clip ends, so the clip's end reports it done however soon the sink tells it.
			v.mu.Lock()
			if s := v.voiced[a.GetSentence()]; s != nil && c.epoch == v.epoch {
				s.complete = true
				v.flush()
			}
			v.mu.Unlock()
			if open {
				v.sink.End()
				open = false
			}
		}
	}
}

// expect starts following a sentence of the reply, on a sink that tells what sounded. v.mu is held.
func (v *Conversation) expect(index int32) {
	if v.tells && v.voiced[index] == nil {
		v.voiced[index] = &voiced{index: index}
		v.order = append(v.order, index)
	}
}

// shorten marks a sentence of the reply of epoch as stopped before its end.
func (v *Conversation) shorten(epoch int, index int32) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if s := v.voiced[index]; s != nil && epoch == v.epoch {
		s.short = true
	}
}

// clip starts a clip of the sentence a belongs to in the sink, unless its reply was cut meanwhile, and reports whether it started. A
// clip that cannot start leaves its sentence short of its end.
func (v *Conversation) clip(epoch int, a *speechv1.ReplyAudio) bool {
	v.sinkMu.Lock()
	defer v.sinkMu.Unlock()
	v.mu.Lock()
	s := v.voiced[a.GetSentence()]
	if epoch != v.epoch || v.tells && s == nil || v.sinkShut {
		v.mu.Unlock()
		return false
	}
	if s != nil {
		s.clips++
	}
	v.mu.Unlock()
	if err := v.sink.Clip(a.GetFormat(), v.sounded(epoch, a.GetSentence())); err != nil {
		v.mu.Lock()
		if s != nil && epoch == v.epoch {
			s.clips--
			s.short = true
		}
		v.mu.Unlock()
		return false
	}
	return true
}

// sounded returns what a clip of the sentence index tells as it sounds: how much of the sentence sounded, which the server hears each
// step, and the clip's end, after which every sentence whose clips all ended is reported, in order: done when every clip sounded to its
// end, and not done when one stopped short.
func (v *Conversation) sounded(epoch int, index int32) func(time.Duration, bool, bool) {
	return func(played time.Duration, finished, short bool) {
		v.mu.Lock()
		defer v.mu.Unlock()
		s := v.voiced[index]
		if epoch != v.epoch || s == nil {
			return
		}
		played = max(0, played)
		if finished {
			s.clips--
			s.sounded += played
			s.playing = 0
			s.short = s.short || short
			v.flush()
			return
		}
		s.playing = played
		step := v.step()
		if at := s.sounded + s.playing; step > 0 && at-s.reported >= step {
			s.reported = at
			v.report(&speechv1.Played{Sentence: index, Ms: at.Milliseconds()})
		}
	}
}

// flush reports, in playback order, each sentence whose audio arrived whole and whose clips all ended: done when it sounded to its end,
// and with what sounded of it but not done when a clip of it stopped short, so it never counts as heard whole. v.mu is held.
func (v *Conversation) flush() {
	for len(v.order) > 0 {
		s := v.voiced[v.order[0]]
		if !s.complete || s.clips > 0 {
			return
		}
		v.report(&speechv1.Played{Sentence: s.index, Ms: s.sounded.Milliseconds(), Done: !s.short})
		delete(v.voiced, s.index)
		v.order = v.order[1:]
	}
}

// position returns the sentence that plays and how much of it sounded: the first sentence of the reply that did not sound to its end,
// or -1 when there is none. v.mu is held.
func (v *Conversation) position() (int32, time.Duration) {
	if len(v.order) == 0 {
		return -1, 0
	}
	s := v.voiced[v.order[0]]
	return s.index, s.sounded + s.playing
}

// cutPlayback silences the sink at once and forgets the reply it played, whose clips and reports go no further, and returns the sentence
// that played at the cut and how much of it sounded.
func (v *Conversation) cutPlayback() (int32, time.Duration) {
	v.sinkMu.Lock()
	defer v.sinkMu.Unlock()
	v.mu.Lock()
	index, played := v.position()
	v.epoch++
	clear(v.cues)
	v.cues = nil
	clear(v.voiced)
	v.order = nil
	v.mu.Unlock()
	if !v.sinkShut {
		v.sink.Cut()
	}
	return index, played
}

// supervise ends the conversation once the server ended it, ctx ended, the program closed it or the helper failed: it asks the server to
// stop a conversation that still runs, waits up to the stop wait for the server to end it, stops every goroutine, closes the microphone
// and the speaker the conversation opened, and tells the program its last events.
func (v *Conversation) supervise(ctx context.Context) {
	select {
	case <-v.over:
	case <-ctx.Done():
		v.failWith(context.Cause(ctx))
	case <-v.quit:
	}
	select {
	case <-v.over:
	default:
		// The server stops the conversation at once rather than keep it for a client that does not come back.
		v.mu.Lock()
		if v.linked {
			v.post(controlPart(speechv1.ControlKind_CONTROL_KIND_STOP, false))
		}
		v.mu.Unlock()
		wait := time.NewTimer(v.stopWait())
		select {
		case <-v.over:
		case <-wait.C:
		}
		wait.Stop()
	}
	v.mu.Lock()
	v.closed = true
	v.mu.Unlock()
	v.end()
	// The speaker goes quiet first, which also ends a write of the player that waits for it.
	v.cutPlayback()
	<-v.over
	v.work.Wait()
	v.sinkMu.Lock()
	v.sinkShut = true
	v.sink.Cut()
	v.sinkMu.Unlock()
	if v.speaker != nil {
		v.speaker.close()
	}
	close(v.gone)
	v.box.end()
	<-v.box.done
	close(v.done)
}

// failWith ends the conversation because of err, the first such reason being the one Err returns.
func (v *Conversation) failWith(err error) {
	v.mu.Lock()
	if v.cause == nil {
		v.cause = err
	}
	v.mu.Unlock()
	v.quitOnce.Do(func() { close(v.quit) })
}

// quitting reports whether the conversation was asked to end.
func (v *Conversation) quitting() bool {
	select {
	case <-v.quit:
		return true
	default:
		return false
	}
}

// ask queues a control of the program, in order with the audio and the other controls.
func (v *Conversation) ask(a voiceAsk) error {
	v.mu.Lock()
	if v.closed || v.ended != nil {
		v.mu.Unlock()
		return ErrVoiceEnded
	}
	v.asks = append(v.asks, a)
	v.mu.Unlock()
	poke(v.feedKick)
	return nil
}

// ID returns the conversation's ID on the server, which a new conversation the helper starts after a break changes.
func (v *Conversation) ID() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.id
}

// Ready returns what the server told of the conversation when its stream opened last: the values in force.
func (v *Conversation) Ready() *speechv1.VoiceReady {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.ready
}

// Stage returns the stage the server reported last, unspecified while the stream is broken.
func (v *Conversation) Stage() speechv1.VoiceStage {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.stage
}

// Session returns the session the conversation talks in, empty until its first message started one.
func (v *Conversation) Session() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.session
}

// Transport returns how the stream that runs the conversation reaches the server: VoiceDuplex or VoicePush.
func (v *Conversation) Transport() VoiceTransport {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.transport
}

// Press starts listening: a push-to-talk press, listening without the wake phrase, or with ClientVAD where speech starts. During a reply
// it cuts the reply. The microphone streams from the press on.
func (v *Conversation) Press() error {
	return v.ask(voiceAsk{part: controlPart(speechv1.ControlKind_CONTROL_KIND_BEGIN, false), press: true})
}

// Release ends the utterance, which the server transcribes: a push-to-talk release, or with ClientVAD where speech ends. What the
// microphone heard before the release goes first, and a source that delivers whole recordings stops and sends its recording.
func (v *Conversation) Release() error {
	return v.ask(voiceAsk{part: controlPart(speechv1.ControlKind_CONTROL_KIND_END, false), release: true})
}

// Cancel drops what the server hears and goes back to waiting.
func (v *Conversation) Cancel() error {
	return v.ask(voiceAsk{part: controlPart(speechv1.ControlKind_CONTROL_KIND_CANCEL, false)})
}

// Hush stops the spoken reply at once without counting it as an interruption. The server tells the cut with the words the user heard.
func (v *Conversation) Hush() error {
	v.cutPlayback()
	return v.ask(voiceAsk{part: controlPart(speechv1.ControlKind_CONTROL_KIND_HUSH, false)})
}

// Interrupt stops the spoken reply at once because the program's own detector heard the user talk over it, and tells the server which
// sentence played and how much of it sounded, so the server listens to the user and tells the model what the user heard.
func (v *Conversation) Interrupt() error {
	index, played := v.cutPlayback()
	return v.ask(voiceAsk{part: &speechv1.DuplexRequest{Part: &speechv1.DuplexRequest_Interrupt{Interrupt: &speechv1.Interrupt{
		PlayedMs: played.Milliseconds(), Sentence: index}}}})
}

// Pause stops listening and speaking until Resume, keeping the conversation.
func (v *Conversation) Pause() error {
	return v.ask(voiceAsk{part: controlPart(speechv1.ControlKind_CONTROL_KIND_PAUSE, false)})
}

// Resume goes on with a paused conversation.
func (v *Conversation) Resume() error {
	return v.ask(voiceAsk{part: controlPart(speechv1.ControlKind_CONTROL_KIND_RESUME, false)})
}

// Playing tells the server whether this client's speaker plays sound of the program's own, so the user's voice must be louder to
// interrupt a reply.
func (v *Conversation) Playing(on bool) error {
	return v.ask(voiceAsk{part: controlPart(speechv1.ControlKind_CONTROL_KIND_PLAYING, on)})
}

// Woke tells the server the program heard the wake phrase of profile, empty for the conversation's own, in a conversation WakeWord
// started with OwnWake or Hotword. During a reply it cuts the reply. The microphone streams from then on.
func (v *Conversation) Woke(phrase, profile string) error {
	return v.woken(phrase, profile, false)
}

// Stop ends the conversation. The server ends it with END_REASON_STOPPED, which the program hears before Done is closed.
func (v *Conversation) Stop() error {
	return v.ask(voiceAsk{part: controlPart(speechv1.ControlKind_CONTROL_KIND_STOP, false)})
}

// StopPhrase tells whether text the user typed is one of the profile's stop phrases, and when it is, stops the conversation as a spoken
// stop phrase does. stopped is set when the conversation stopped.
func (v *Conversation) StopPhrase(ctx context.Context, text string) (stop, stopped bool, err error) {
	v.mu.Lock()
	id := v.id
	v.mu.Unlock()
	reply, err := speechv1connect.NewVoiceServiceClient(v.client.conn).StopPhrase(ctx, &speechv1.StopPhraseRequest{Text: text,
		Conversation: id})
	if err != nil {
		return false, false, err
	}
	return reply.GetStop(), reply.GetStopped(), nil
}

// Ended returns why the server ended the conversation, nil while it runs and when it ended without telling.
func (v *Conversation) Ended() *speechv1.VoiceEnded {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.ended
}

// Done is closed once the conversation ended, every goroutine of the helper ended, the microphone and the speaker it opened are closed,
// and the program was told every event.
func (v *Conversation) Done() <-chan struct{} {
	return v.done
}

// Err returns why the conversation ended other than by the server or by Close: the cause of the context it was started with, a
// microphone that failed, or an error that opening its stream again could not mend. It is nil while the conversation runs.
func (v *Conversation) Err() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.cause
}

// Close ends the conversation: the server stops it, and Close returns once every goroutine of the helper ended and the microphone and
// the speaker it opened are closed, with what Err returns. Events still on their way reach the program after that, before Done closes,
// so an Events receiver may call Close. It is safe to call more than once.
func (v *Conversation) Close() error {
	v.quitOnce.Do(func() { close(v.quit) })
	<-v.gone
	return v.Err()
}

// DictationOptions say what Dictate hears and how it tells the program.
type DictationOptions struct {
	// Profile is the profile whose speech to text transcribes. Empty takes the window's profile
	Profile string
	// Session is the session an approval to install what the recognizer needs asks in
	Session string
	// Surface is what the approval prompts of such an install name the client. Empty takes the kind of client the window declared
	Surface string
	// Microphone selects the microphone of this computer when Source is nil, as VoiceOptions.Microphone does
	Microphone string
	// Source is the program's own audio path to hear instead of a microphone of this computer
	Source VoiceSource
	// Endpoint has the server end the audio once the user stopped talking, by the profile's voice.silence_threshold,
	// voice.silence_duration and voice.max_recording_seconds. Without it the dictation goes on until End
	Endpoint bool
	// Speaking is the text the program plays aloud while the user dictates, so a transcript of the speaker's own words is dropped as its
	// echo. Dictation.Speaking adds to it
	Speaking string
	// FinalWait bounds how long the server waits for the final transcript once the audio ended. Zero lets the server decide:
	// DictationFinalWait for a recognizer that streams, and as long as the transcription takes for one that transcribes the whole
	// recording at the end
	FinalWait time.Duration
	// StopWait is how long Close and the end of ctx wait for the server to drop the dictation. Zero takes VoiceStopWait
	StopWait time.Duration
	// Events receives what the server tells, in order, one at a time, from one goroutine, and must return quickly: the opened event,
	// partial words while the recognizer streams them, ended once the server heard the user stop, and the final transcript
	Events func(*speechv1.Heard)
}

// Dictation is live dictation: the server transcribes what this client hears, without a session, over SpeechService.Listen and Feed.
// The microphone streams until the program calls End or, with Endpoint, until the server heard the user stop, and the final transcript
// arrives after that. A dictation lives on one server: a broken stream ends it with the stream's error, and the program starts
// another. A Dictation is safe for use by several goroutines.
type Dictation struct {
	opts     DictationOptions
	speech   speechv1connect.SpeechServiceClient
	source   VoiceSource
	id       string
	provider string
	stream   speechv1connect.SpeechServiceListenClientStream
	box      *relay[*speechv1.Heard]
	life     context.Context
	end      context.CancelFunc
	work     sync.WaitGroup
	quit     chan struct{}
	quitOnce sync.Once
	// over is closed once the stream ended, gone once every goroutine ended, done once the program was told every event as well
	over, gone, done chan struct{}
	// capKick wakes the capture, sendKick the sender
	capKick, sendKick chan struct{}

	mu sync.Mutex
	// queue holds the feeds waiting for the server
	queue []dictated
	// finishing is set once the audio is to end, keep while what the microphone still holds goes to the server, cancelled once the
	// dictation is to be dropped, and captured once the capture ended and queued the last feed
	finishing, keep, cancelled, captured bool
	closed                               bool
	final                                *speechv1.Transcript
	cause                                error
}

// dictated is one feed of a dictation.
type dictated struct {
	pcm         []byte
	speaking    string
	end, cancel bool
}

// Dictate starts live dictation on the server the client reaches. It returns once the server opened it and the microphone is open.
// ctx bounds the dictation: when it ends, the dictation is dropped and ends with its cause.
func (c *Client) Dictate(ctx context.Context, opts DictationOptions) (*Dictation, error) {
	source, err := voiceSource(opts.Source, opts.Microphone)
	if err != nil {
		return nil, err
	}
	d := &Dictation{opts: opts, speech: speechv1connect.NewSpeechServiceClient(c.conn), source: source, box: newRelay(opts.Events),
		quit: make(chan struct{}), over: make(chan struct{}), gone: make(chan struct{}), done: make(chan struct{}),
		capKick: make(chan struct{}, 1), sendKick: make(chan struct{}, 1)}
	d.life, d.end = context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, d.end)
	stream, err := d.speech.Listen(d.life, &speechv1.ListenRequest{Profile: opts.Profile, Rate: vad.Rate, Speaking: opts.Speaking,
		Endpoint: opts.Endpoint, Session: opts.Session, Surface: opts.Surface})
	listening := err == nil
	var first *speechv1.Heard
	if listening {
		d.stream = stream
		if first, err = stream.Receive(); err == nil && first.GetOpened().GetId() == "" {
			err = errors.New("The icebath server opened no live transcription for this profile.")
		}
	}
	var blocks <-chan []int16
	if err == nil {
		blocks, err = source.Start(d.life)
	}
	stop()
	if err != nil {
		if id := first.GetOpened().GetId(); id != "" {
			dropped, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.stopWait())
			d.speech.Feed(dropped, &speechv1.FeedRequest{Id: id, Cancel: true})
			cancel()
		}
		d.end()
		if listening {
			stream.Close()
		}
		d.box.end()
		return nil, failure(ctx, err)
	}
	d.id, d.provider = first.GetOpened().GetId(), first.GetOpened().GetProvider()
	d.box.post(first)
	d.work.Add(2)
	go d.capture(blocks)
	go d.sender()
	go d.receive()
	go d.supervise(ctx)
	return d, nil
}

// stopWait returns how long the dictation waits for the server to drop it.
func (d *Dictation) stopWait() time.Duration {
	if d.opts.StopWait <= 0 {
		return VoiceStopWait
	}
	return d.opts.StopWait
}

// feed queues a feed for the server. d.mu is held.
func (d *Dictation) feed(part dictated) {
	d.queue = append(d.queue, part)
	poke(d.sendKick)
}

// stopAudio ends the audio: what the microphone still holds goes first when keep is set, and the last feed ends the audio, or drops the
// dictation when cancel is set. d.mu is held.
func (d *Dictation) stopAudio(keep, cancel bool) {
	if cancel {
		d.cancelled = true
	}
	if !keep || cancel {
		d.queue = slices.DeleteFunc(d.queue, func(part dictated) bool { return part.pcm != nil })
	}
	if d.captured {
		if cancel {
			d.feed(dictated{cancel: true})
		}
		return
	}
	if !d.finishing {
		d.finishing, d.keep = true, keep
	}
	poke(d.capKick)
}

// capture streams what the microphone hears until the audio is to end, then closes the microphone, sends what it still held when the
// end keeps it, and queues the feed that ends or drops the dictation.
func (d *Dictation) capture(blocks <-chan []int16) {
	defer d.work.Done()
	defer func() {
		if blocks != nil {
			d.source.Stop()
			for range blocks {
			}
		}
	}()
	for {
		select {
		case <-d.life.Done():
			return
		case <-d.capKick:
			d.mu.Lock()
			finishing := d.finishing
			d.mu.Unlock()
			if !finishing {
				continue
			}
			d.source.Stop()
			for block := range blocks {
				d.mu.Lock()
				if d.keep && !d.cancelled {
					d.feed(dictated{pcm: vad.Bytes(block)})
				}
				d.mu.Unlock()
			}
			blocks = nil
			d.mu.Lock()
			d.captured = true
			d.feed(dictated{end: !d.cancelled, cancel: d.cancelled})
			d.mu.Unlock()
			return
		case block, ok := <-blocks:
			if !ok {
				blocks = nil
				if err := d.source.Err(); err != nil {
					d.failWith(err)
					return
				}
				// A source that ended by itself ended the audio.
				d.mu.Lock()
				d.captured = true
				d.feed(dictated{end: !d.cancelled, cancel: d.cancelled})
				d.mu.Unlock()
				return
			}
			d.mu.Lock()
			if !d.finishing {
				d.feed(dictated{pcm: vad.Bytes(block)})
			}
			d.mu.Unlock()
		}
	}
}

// sender sends the feeds in order, one at a time, with the audio that waits behind audio joined up to audioMost, until the feed that
// ends or drops the dictation went out.
func (d *Dictation) sender() {
	defer d.work.Done()
	for {
		d.mu.Lock()
		if len(d.queue) == 0 {
			d.mu.Unlock()
			select {
			case <-d.sendKick:
				continue
			case <-d.life.Done():
				return
			}
		}
		part, n := d.queue[0], 1
		if part.pcm != nil {
			part.pcm = slices.Clone(part.pcm)
			for n < len(d.queue) && d.queue[n].pcm != nil && len(part.pcm) < audioMost {
				part.pcm = append(part.pcm, d.queue[n].pcm...)
				n++
			}
		}
		clear(d.queue[:n])
		d.queue = d.queue[n:]
		d.mu.Unlock()
		request := &speechv1.FeedRequest{Id: d.id, Pcm: part.pcm, Speaking: part.speaking, End: part.end, Cancel: part.cancel}
		if part.end {
			// Zero lets the server wait as its recognizer needs, which for a whole recording is as long as the transcription takes.
			request.Timeout = max(0, d.opts.FinalWait).Seconds()
		}
		if _, err := d.speech.Feed(d.life, request); err != nil {
			if d.life.Err() == nil && connect.CodeOf(err) != connect.CodeNotFound {
				d.failWith(err)
			}
			return
		}
		if part.end || part.cancel {
			return
		}
	}
}

// receive reads what the server tells until the final transcript: the end of speech the server heard ends the audio.
func (d *Dictation) receive() {
	defer close(d.over)
	for {
		heard, err := d.stream.Receive()
		if err != nil {
			d.mu.Lock()
			ended := d.life.Err() != nil || d.closed
			d.mu.Unlock()
			if !ended {
				if errors.Is(err, io.EOF) {
					err = errors.New("The live transcription ended without its final transcript.")
				}
				d.failWith(err)
			}
			return
		}
		d.box.post(heard)
		switch event := heard.GetEvent().(type) {
		case *speechv1.Heard_Ended:
			// The server heard the user stop, so nothing more goes to it but the end.
			d.mu.Lock()
			d.stopAudio(false, false)
			d.mu.Unlock()
		case *speechv1.Heard_Final:
			d.mu.Lock()
			d.final = event.Final
			d.mu.Unlock()
			return
		}
	}
}

// supervise ends the dictation once the final transcript arrived, ctx ended, the program closed it or the helper failed: it drops a
// dictation that still runs on the server, waits up to the stop wait for the server to end it, stops every goroutine and closes the
// microphone.
func (d *Dictation) supervise(ctx context.Context) {
	select {
	case <-d.over:
	case <-ctx.Done():
		d.failWith(context.Cause(ctx))
	case <-d.quit:
	}
	select {
	case <-d.over:
	default:
		d.mu.Lock()
		d.stopAudio(false, true)
		d.mu.Unlock()
		wait := time.NewTimer(d.stopWait())
		select {
		case <-d.over:
		case <-wait.C:
		}
		wait.Stop()
	}
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	d.end()
	<-d.over
	d.work.Wait()
	d.stream.Close()
	close(d.gone)
	d.box.end()
	<-d.box.done
	close(d.done)
}

// failWith ends the dictation because of err, the first such reason being the one Err returns.
func (d *Dictation) failWith(err error) {
	d.mu.Lock()
	if d.cause == nil {
		d.cause = err
	}
	d.mu.Unlock()
	d.quitOnce.Do(func() { close(d.quit) })
}

// Provider returns the recognizer that transcribes.
func (d *Dictation) Provider() string {
	return d.provider
}

// Speaking tells the server more text the program plays aloud, which a transcript of the speaker's own words is checked against.
func (d *Dictation) Speaking(text string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.captured || d.cancelled {
		return ErrVoiceEnded
	}
	d.feed(dictated{speaking: text})
	return nil
}

// End ends the audio: what the microphone heard so far goes to the server, the microphone closes, and the final transcript follows.
func (d *Dictation) End() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.finishing || d.cancelled {
		return ErrVoiceEnded
	}
	d.stopAudio(true, false)
	return nil
}

// Cancel drops the dictation: the microphone closes and the server ends it with a final transcript that says it was cancelled.
func (d *Dictation) Cancel() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.cancelled {
		return ErrVoiceEnded
	}
	d.stopAudio(false, true)
	return nil
}

// Transcript returns the final transcript, nil until it arrived.
func (d *Dictation) Transcript() *speechv1.Transcript {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.final
}

// Done is closed once the dictation ended, every goroutine of the helper ended, the microphone it opened is closed, and the program was
// told every event.
func (d *Dictation) Done() <-chan struct{} {
	return d.done
}

// Err returns why the dictation ended without its final transcript: the cause of the context it was started with, a microphone that
// failed, or the stream's error. It is nil while the dictation runs.
func (d *Dictation) Err() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cause
}

// Close drops the dictation when no final transcript arrived yet, and returns once every goroutine of the helper ended and the
// microphone is closed, with what Err returns. It is safe to call more than once.
func (d *Dictation) Close() error {
	d.quitOnce.Do(func() { close(d.quit) })
	<-d.gone
	return d.Err()
}

// SpeechOptions say how ReadAloud reads a text aloud.
type SpeechOptions struct {
	// Profile is the profile whose voice reads. Empty takes the window's profile
	Profile string
	// Session is the session an approval to install what the voice needs asks in
	Session string
	// Surface is what the approval prompts of an install name the client. Empty takes the kind of client the window declared
	Surface string
	// Speaker selects the speaker of this computer when Sink is nil, as VoiceOptions.Speaker does
	Speaker string
	// Sink is the program's own audio path to play on instead of a speaker of this computer. It is given 16-bit mono PCM at the voice's
	// rate, or whole files in the voice's container
	Sink VoiceSink
	// Whole asks for the speech as whole files instead of PCM streamed while the voice speaks
	Whole bool
	// Stall is how long the sink may take no audio before reading aloud stops. Zero takes SpeechStall
	Stall time.Duration
}

// Speech is a text read aloud on this computer: the server synthesizes it with the profile's voice (SpeechService.Speak) and this
// client plays it as it comes. A Speech is safe for use by several goroutines.
type Speech struct {
	opts    SpeechOptions
	sink    VoiceSink
	speaker *speaker
	stream  speechv1connect.SpeechServiceSpeakClientStream
	life    context.Context
	end     context.CancelFunc
	work    sync.WaitGroup
	quit    chan struct{}
	once    sync.Once
	// played is closed once the speech arrived whole and every clip of it sounded to its end, done once the helper ended
	played chan struct{}
	done   chan struct{}

	mu sync.Mutex
	// clips counts the clips started and not ended, sounded how long the ended ones sounded and playing how much of the one playing
	// sounded, and arrived is set once the speech arrived whole
	clips   int
	sounded time.Duration
	playing time.Duration
	arrived bool
	cause   error
	settled bool
}

// DeclinedError says the user declined to install a program the voice needs, which an approval in the session asked about.
type DeclinedError struct {
	// Program is what PackageService.Install installs, and About what it is and how large its download is
	Program, About string
}

// Error says what is missing and how to install it.
func (d *DeclinedError) Error() string {
	return "Reading aloud needs " + d.Program + ", which was not installed. Install it with /programs install " + d.Program + "."
}

// ReadAloud reads text aloud with the voice of the profile on the speaker of this computer, or on the program's sink, as the server
// synthesizes it. It returns once the server took the request. ctx bounds the reading: when it ends, the speaker goes quiet and the
// reading ends with its cause.
func (c *Client) ReadAloud(ctx context.Context, text string, opts SpeechOptions) (*Speech, error) {
	s := &Speech{opts: opts, sink: opts.Sink, quit: make(chan struct{}), played: make(chan struct{}), done: make(chan struct{})}
	if s.sink == nil {
		s.speaker = newSpeaker(opts.Speaker)
		s.sink = s.speaker
	}
	s.life, s.end = context.WithCancel(context.WithoutCancel(ctx))
	stream, err := speechv1connect.NewSpeechServiceClient(c.conn).Speak(s.life, &speechv1.SpeakRequest{Profile: opts.Profile, Text: text,
		Live: !opts.Whole, Session: opts.Session, Surface: opts.Surface})
	if err != nil {
		s.end()
		if s.speaker != nil {
			s.speaker.close()
		}
		return nil, err
	}
	s.stream = stream
	s.work.Add(1)
	go s.read()
	go s.supervise(ctx)
	return s, nil
}

// clipFormat returns the format of a clip of synthesized speech: 16-bit mono PCM at its rate, or a whole file of its container.
func clipFormat(clip *speechv1.Clip) *speechv1.AudioFormat {
	if strings.EqualFold(clip.GetFormat(), "pcm") {
		return &speechv1.AudioFormat{Encoding: speechv1.Encoding_ENCODING_PCM_S16LE, SampleRate: clip.GetRate(), Channels: 1}
	}
	return &speechv1.AudioFormat{Encoding: speechv1.Encoding_ENCODING_FILE, Container: clip.GetFormat()}
}

// read plays the speech's clips as they arrive, until the speech arrived whole or failed.
func (s *Speech) read() {
	defer s.work.Done()
	open := false
	defer func() {
		if open {
			s.sink.End()
		}
		s.mu.Lock()
		s.arrived = true
		s.settle()
		s.mu.Unlock()
	}()
	for {
		part, err := s.stream.Receive()
		switch {
		case errors.Is(err, io.EOF):
			return
		case err != nil:
			if s.life.Err() == nil {
				s.failWith(err)
			}
			return
		}
		switch p := part.GetPart().(type) {
		case *speechv1.Audio_Clip:
			if open {
				s.sink.End()
				open = false
			}
			s.mu.Lock()
			s.clips++
			s.mu.Unlock()
			if err := s.sink.Clip(clipFormat(p.Clip), s.sound); err != nil {
				s.mu.Lock()
				s.clips--
				s.mu.Unlock()
				s.failWith(err)
				return
			}
			open = true
		case *speechv1.Audio_Data:
			if !open {
				continue
			}
			if err := s.write(p.Data); err != nil {
				s.failWith(err)
				return
			}
		case *speechv1.Audio_Install:
			s.failWith(&DeclinedError{Program: p.Install.GetProgram(), About: p.Install.GetAbout()})
			return
		}
	}
}

// write passes data to the sink, cutting the sink when it takes nothing for the stall wait.
func (s *Speech) write(data []byte) error {
	stall := s.opts.Stall
	if stall <= 0 {
		stall = SpeechStall
	}
	var stalled atomic.Bool
	timer := time.AfterFunc(stall, func() {
		stalled.Store(true)
		s.sink.Cut()
	})
	err := s.sink.Write(data)
	timer.Stop()
	if stalled.Load() {
		return errStalled
	}
	return err
}

// sound takes what a clip tells as it sounds. A clip that stopped short of its end leaves errUnplayed as why the reading did not
// sound to its end.
func (s *Speech) sound(played time.Duration, finished, short bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	played = max(0, played)
	if !finished {
		s.playing = played
		return
	}
	s.clips--
	s.sounded += played
	s.playing = 0
	if short && s.cause == nil {
		s.cause = errUnplayed
	}
	s.settle()
}

// settle closes played once the speech arrived whole and sounded to its end, or arrived whole on a sink that cannot tell what
// sounded. s.mu is held.
func (s *Speech) settle() {
	if s.arrived && (s.clips <= 0 || !s.sink.Tells()) && !s.settled {
		s.settled = true
		close(s.played)
	}
}

// supervise ends the reading once it sounded to its end, ctx ended, the program closed it or the helper failed: it stops the stream, cuts
// what still plays, and closes the speaker the reading opened.
func (s *Speech) supervise(ctx context.Context) {
	select {
	case <-s.played:
	case <-ctx.Done():
		s.failWith(context.Cause(ctx))
	case <-s.quit:
	}
	s.end()
	s.mu.Lock()
	settled := s.settled
	s.mu.Unlock()
	if !settled {
		// The speaker goes quiet first, which also ends a write that waits for it.
		s.sink.Cut()
	}
	s.work.Wait()
	s.stream.Close()
	if s.speaker != nil {
		s.speaker.close()
	}
	close(s.done)
}

// failWith ends the reading because of err, the first such reason being the one Err returns.
func (s *Speech) failWith(err error) {
	s.mu.Lock()
	if s.cause == nil {
		s.cause = err
	}
	s.mu.Unlock()
	s.once.Do(func() { close(s.quit) })
}

// Played returns how much of the speech has sounded, as the sink tells it, and 0 on a sink that cannot tell.
func (s *Speech) Played() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sounded + s.playing
}

// Done is closed once the speech sounded to its end or the reading stopped, the stream is closed and the speaker the reading opened is
// closed.
func (s *Speech) Done() <-chan struct{} {
	return s.done
}

// Err returns why the speech did not sound to its end: the cause of the context it was started with, the stream's error, a sink that
// stalled, a clip the sink stopped short of its end, or *DeclinedError. It is nil while the reading runs.
func (s *Speech) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cause
}

// Close stops the reading at once and returns once the speaker is quiet and closed, with what Err returns. It is safe to call more than
// once.
func (s *Speech) Close() error {
	s.once.Do(func() { close(s.quit) })
	<-s.done
	return s.Err()
}

// WakeOptions say how ListenForWake listens for the wake phrase.
type WakeOptions struct {
	// Profile is the profile whose wake word listens. Empty takes the window's profile
	Profile string
	// Session is the session the detections are told for
	Session string
	// Surface is the kind of client that asks to hold the listener. Empty takes the kind the window declared
	Surface string
	// Persist turns wake_word.enabled on when it is off, for a gesture of the user
	Persist bool
	// ServerMicrophone prefers the microphone of the server's computer when wake_word.capture leaves the choice open. Without it the
	// server prefers this client's microphone when it has none of its own
	ServerMicrophone bool
	// Microphone selects the microphone of this computer when Source is nil, as VoiceOptions.Microphone does
	Microphone string
	// Source is the program's own audio path to hear instead of a microphone of this computer
	Source VoiceSource
	// StopWait is how long Close waits for the server to let the listener go. Zero takes VoiceStopWait
	StopWait time.Duration
	// Events receives what the server tells, in order, one at a time, from one goroutine, and must return quickly: the start of each
	// stream, each detection, and why the listener ended
	Events func(*speechv1.Armed)
}

// WakeRefusal says the server did not arm the wake-word listener for this client.
type WakeRefusal struct {
	// Arming is the server's answer: its Reason, Hint and Readiness
	Arming *speechv1.Arming
}

// Error says why in a sentence.
func (w *WakeRefusal) Error() string {
	if hint := strings.TrimSpace(w.Arming.GetHint()); hint != "" {
		return hint
	}
	switch w.Arming.GetReason() {
	case "disabled":
		return "The wake word is off for this profile. Turn it on with /wake on, or listen with WakeOptions.Persist."
	case "disabled_for_surface":
		return "The wake word listens on another kind of client, as wake_word.surface says."
	case "owned":
		return "Another client holds the wake-word listener."
	}
	return "The wake word cannot listen with the settings and devices as they are."
}

// WakeListener holds the server's wake-word listener for this client (SpeechService.Arm) and, when the server listens on this client's
// audio, feeds it the microphone (FeedWake). After each detection the server pauses the listener until Resume. A broken stream is taken
// back with the listener's holder ID, on whatever server a client made with Connect moved to. A WakeListener is safe for use by several
// goroutines.
type WakeListener struct {
	opts     WakeOptions
	speech   speechv1connect.SpeechServiceClient
	box      *relay[*speechv1.Armed]
	life     context.Context
	end      context.CancelFunc
	work     sync.WaitGroup
	quit     chan struct{}
	quitOnce sync.Once
	// over is closed once no stream holds the listener, gone once every goroutine ended, done once the program was told every event too
	over, gone, done chan struct{}
	// capKick wakes the capture, sendKick the sender
	capKick, sendKick chan struct{}

	mu sync.Mutex
	// source is what the listener hears, opened the first time the server listens on this client's audio
	source  VoiceSource
	arming  *speechv1.Arming
	stopped *speechv1.Unarmed
	// linked is set while a stream holds the listener, and paused while the server waits for Resume
	linked, paused bool
	// pcm is the audio waiting for the server
	pcm    []byte
	closed bool
	cause  error
}

// ListenForWake arms the server's wake-word listener for this client. It returns once the server started it, or *WakeRefusal when the
// server did not. ctx bounds the listener: when it ends, the listener lets go and ends with its cause.
func (c *Client) ListenForWake(ctx context.Context, opts WakeOptions) (*WakeListener, error) {
	w := &WakeListener{opts: opts, speech: speechv1connect.NewSpeechServiceClient(c.conn), box: newRelay(opts.Events),
		quit: make(chan struct{}), over: make(chan struct{}), gone: make(chan struct{}), done: make(chan struct{}),
		capKick: make(chan struct{}, 1), sendKick: make(chan struct{}, 1)}
	w.life, w.end = context.WithCancel(context.WithoutCancel(ctx))
	stream, cancel, armed, err := w.arm(ctx, "")
	if err == nil && armed.GetStarted().GetCapture() == speechconfig.CaptureClient {
		if _, err = w.microphone(); err != nil {
			stream.Close()
			cancel()
			w.disarm(context.WithoutCancel(ctx), armed.GetStarted().GetHolder(), false)
		}
	}
	if err != nil {
		w.end()
		w.box.end()
		return nil, err
	}
	w.held(armed)
	w.work.Add(2)
	go w.capture()
	go w.sender()
	go w.run(stream, cancel)
	go w.supervise(ctx)
	return w, nil
}

// arm opens a stream that holds the listener, taking over holder's when it is not empty, and returns it with its first event. A
// listener the server did not start is *WakeRefusal. parent bounds the opening only.
func (w *WakeListener) arm(parent context.Context, holder string) (speechv1connect.SpeechServiceArmClientStream, context.CancelFunc,
	*speechv1.Armed, error) {
	ctx, cancel := context.WithCancel(w.life)
	stop := context.AfterFunc(parent, cancel)
	defer stop()
	o := w.opts
	stream, err := w.speech.Arm(ctx, &speechv1.ArmRequest{Profile: o.Profile, Surface: o.Surface, Persist: o.Persist,
		ClientCapture: !o.ServerMicrophone, Session: o.Session, Holder: holder})
	if err != nil {
		cancel()
		return speechv1connect.SpeechServiceArmClientStream{}, nil, nil, failure(parent, err)
	}
	first, err := stream.Receive()
	if err == nil && first.GetStarted() == nil {
		err = errors.New("The icebath server answered the wake-word listener without telling whether it started.")
	}
	if err == nil && !first.GetStarted().GetStarted() {
		err = &WakeRefusal{Arming: first.GetStarted()}
	}
	if err != nil {
		stream.Close()
		cancel()
		return speechv1connect.SpeechServiceArmClientStream{}, nil, nil, failure(parent, err)
	}
	return stream, cancel, first, nil
}

// held records the start a stream told and passes it to the program.
func (w *WakeListener) held(armed *speechv1.Armed) {
	w.mu.Lock()
	w.arming, w.linked, w.paused = armed.GetStarted(), true, false
	w.mu.Unlock()
	poke(w.capKick)
	w.box.post(armed)
}

// microphone returns what the listener hears, opening the source the options give, or the microphone of this computer they select, the
// first time.
func (w *WakeListener) microphone() (VoiceSource, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.source == nil {
		source, err := voiceSource(w.opts.Source, w.opts.Microphone)
		if err != nil {
			return nil, err
		}
		w.source = source
	}
	return w.source, nil
}

// feeds reports whether the server listens on this client's audio and waits for it. w.mu is held.
func (w *WakeListener) feeds() bool {
	return w.linked && !w.paused && w.arming.GetCapture() == speechconfig.CaptureClient
}

// run reads the detections of each stream that holds the listener, and arms it again with its holder ID when a stream broke, until the
// listener ended, the program let it go, or it cannot go on.
func (w *WakeListener) run(stream speechv1connect.SpeechServiceArmClientStream, cancel context.CancelFunc) {
	defer close(w.over)
	for {
		w.listen(stream)
		cancel()
		stream.Close()
		w.mu.Lock()
		w.linked = false
		ended := w.stopped != nil
		holder := w.arming.GetHolder()
		w.mu.Unlock()
		poke(w.capKick)
		if ended || w.quitting() {
			return
		}
		pause := voicePause
		for {
			var armed *speechv1.Armed
			var err error
			stream, cancel, armed, err = w.arm(w.life, holder)
			if err == nil {
				w.held(armed)
				break
			}
			if w.quitting() {
				return
			}
			if _, refused := errors.AsType[*WakeRefusal](err); refused || lasting(err) {
				w.failWith(err)
				return
			}
			if errors.Is(err, ErrMoved) {
				pause = voicePause
				continue
			}
			timer := time.NewTimer(pause)
			select {
			case <-w.quit:
				timer.Stop()
				return
			case <-timer.C:
			}
			pause = min(2*pause, voicePauseMost)
		}
	}
}

// listen reads the events of stream until the listener ended or the stream broke.
func (w *WakeListener) listen(stream speechv1connect.SpeechServiceArmClientStream) {
	for {
		armed, err := stream.Receive()
		if err != nil {
			return
		}
		switch event := armed.GetEvent().(type) {
		case *speechv1.Armed_Detected:
			// The server pauses the listener after a detection until Resume.
			w.mu.Lock()
			w.paused, w.pcm = true, nil
			w.mu.Unlock()
			poke(w.capKick)
		case *speechv1.Armed_Stopped:
			w.mu.Lock()
			w.stopped = event.Stopped
			w.mu.Unlock()
			w.box.post(armed)
			return
		}
		w.box.post(armed)
	}
}

// capture opens the microphone while the server listens on this client's audio, and closes it while the listener is paused or no
// stream holds it, and when the listener ends.
func (w *WakeListener) capture() {
	defer w.work.Done()
	var (
		source VoiceSource
		blocks <-chan []int16
	)
	shut := func() {
		if blocks == nil {
			return
		}
		source.Stop()
		for range blocks {
		}
		blocks = nil
	}
	defer shut()
	for {
		w.mu.Lock()
		want := w.feeds()
		w.mu.Unlock()
		switch {
		case want && blocks == nil:
			var err error
			if source, err = w.microphone(); err == nil {
				blocks, err = source.Start(w.life)
			}
			if err != nil {
				if w.life.Err() == nil {
					w.failWith(err)
				}
				return
			}
		case !want:
			shut()
		}
		select {
		case <-w.life.Done():
			return
		case <-w.capKick:
		case block, ok := <-blocks:
			if !ok {
				// The microphone ended by itself: a failure, unless the listener ends.
				blocks = nil
				if w.life.Err() == nil {
					w.failWith(cmp.Or(source.Err(), errSourceEnded))
				}
				return
			}
			w.mu.Lock()
			if w.feeds() {
				w.pcm = append(w.pcm, vad.Bytes(block)...)
				if over := len(w.pcm) - wakeKept; over > 0 {
					// Feeds that lag keep the newest audio, which the phrase is in.
					w.pcm = w.pcm[over+over%2:]
				}
			}
			w.mu.Unlock()
			poke(w.sendKick)
		}
	}
}

// sender feeds the server the audio that waits, in pieces of at most 2 seconds, one at a time.
func (w *WakeListener) sender() {
	defer w.work.Done()
	for {
		w.mu.Lock()
		n := min(len(w.pcm), audioMost)
		pcm, holder := w.pcm[:n:n], w.arming.GetHolder()
		w.pcm = w.pcm[n:]
		w.mu.Unlock()
		if n == 0 {
			select {
			case <-w.sendKick:
				continue
			case <-w.life.Done():
				return
			}
		}
		// A feed the server refuses or does not take is audio lost to the listener: the stream tells when the listener ended.
		w.speech.FeedWake(w.life, &speechv1.FeedWakeRequest{Holder: holder, Pcm: pcm, SampleRate: vad.Rate})
	}
}

// disarm lets the listener of holder go, and also turns the wake word off in settings when persist is set.
func (w *WakeListener) disarm(ctx context.Context, holder string, persist bool) error {
	ctx, cancel := context.WithTimeout(ctx, w.stopWait())
	defer cancel()
	reply, err := w.speech.Disarm(ctx, &speechv1.DisarmRequest{Holder: holder, Profile: w.opts.Profile, Persist: persist})
	if err != nil {
		return err
	}
	if !reply.GetOk() {
		return errors.New("This client no longer holds the wake-word listener.")
	}
	return nil
}

// stopWait returns how long the listener waits for the server to let it go.
func (w *WakeListener) stopWait() time.Duration {
	if w.opts.StopWait <= 0 {
		return VoiceStopWait
	}
	return w.opts.StopWait
}

// supervise ends the listener once the server ended it, ctx ended, the program closed it or the helper failed: it lets a listener that
// still runs go, waits up to the stop wait for its stream to end, stops every goroutine and closes the microphone.
func (w *WakeListener) supervise(ctx context.Context) {
	select {
	case <-w.over:
	case <-ctx.Done():
		w.failWith(context.Cause(ctx))
	case <-w.quit:
	}
	select {
	case <-w.over:
	default:
		w.mu.Lock()
		holder := w.arming.GetHolder()
		w.mu.Unlock()
		w.disarm(w.life, holder, false)
		wait := time.NewTimer(w.stopWait())
		select {
		case <-w.over:
		case <-wait.C:
		}
		wait.Stop()
	}
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.end()
	<-w.over
	w.work.Wait()
	close(w.gone)
	w.box.end()
	<-w.box.done
	close(w.done)
}

// failWith ends the listener because of err, the first such reason being the one Err returns.
func (w *WakeListener) failWith(err error) {
	w.mu.Lock()
	if w.cause == nil {
		w.cause = err
	}
	w.mu.Unlock()
	w.quitOnce.Do(func() { close(w.quit) })
}

// quitting reports whether the listener was asked to end.
func (w *WakeListener) quitting() bool {
	select {
	case <-w.quit:
		return true
	default:
		return false
	}
}

// holding returns the holder ID of the listener, or ErrVoiceEnded once the listener ended.
func (w *WakeListener) holding() (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.stopped != nil {
		return "", ErrVoiceEnded
	}
	return w.arming.GetHolder(), nil
}

// Holder returns the holder ID of the listener on the server.
func (w *WakeListener) Holder() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.arming.GetHolder()
}

// Arming returns what the server told when the listener's stream opened last: the phrase, the engine, the audio source and readiness.
func (w *WakeListener) Arming() *speechv1.Arming {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.arming
}

// Resume listens again after a detection or a pause, and feeds the server the microphone again when it listens on this client's audio.
func (w *WakeListener) Resume(ctx context.Context) error {
	holder, err := w.holding()
	if err != nil {
		return err
	}
	reply, err := w.speech.ResumeWake(ctx, &speechv1.WakeHolder{Holder: holder})
	if err != nil {
		return err
	}
	if !reply.GetOk() {
		return errors.New("This client no longer holds the wake-word listener.")
	}
	w.mu.Lock()
	w.paused = false
	w.mu.Unlock()
	poke(w.capKick)
	return nil
}

// Pause stops listening and closes the microphone the listener uses, keeping the listener and its engine, until Resume.
func (w *WakeListener) Pause(ctx context.Context) error {
	holder, err := w.holding()
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.paused, w.pcm = true, nil
	w.mu.Unlock()
	poke(w.capKick)
	reply, err := w.speech.PauseWake(ctx, &speechv1.WakeHolder{Holder: holder})
	if err != nil {
		return err
	}
	if !reply.GetOk() {
		return errors.New("This client no longer holds the wake-word listener.")
	}
	return nil
}

// Disarm lets the listener go, and also turns the wake word off in settings when persist is set. The listener then ends.
func (w *WakeListener) Disarm(ctx context.Context, persist bool) error {
	holder, err := w.holding()
	if err != nil {
		return err
	}
	return w.disarm(ctx, holder, persist)
}

// Stopped returns why the server ended the listener, nil while it runs.
func (w *WakeListener) Stopped() *speechv1.Unarmed {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stopped
}

// Done is closed once the listener ended, every goroutine of the helper ended, the microphone it opened is closed, and the program was
// told every event.
func (w *WakeListener) Done() <-chan struct{} {
	return w.done
}

// Err returns why the listener ended other than by the server or by Close: the cause of the context it was started with, a microphone
// that failed, *WakeRefusal when arming it again was refused, or an error that arming it again could not mend. It is nil while the
// listener runs.
func (w *WakeListener) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cause
}

// Close lets the listener go and returns once every goroutine of the helper ended and the microphone is closed, with what Err returns.
// It is safe to call more than once.
func (w *WakeListener) Close() error {
	w.quitOnce.Do(func() { close(w.quit) })
	<-w.gone
	return w.Err()
}
