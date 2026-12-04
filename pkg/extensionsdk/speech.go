package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// A voice that reads text aloud beside icebath's own, picked as Speech under Voice and heard in voice mode, the text_to_speech tool and the
// voice messages of chat apps. It writes whole files with Speak. With Stream it hands a sentence over as 16 bit little endian mono PCM in
// pieces as it makes them, so speech starts before the sentence is made. With Voices it lists the voices it speaks with, which a person
// picks from on its page and, with Picks, the model picks from for each call. A whole extension:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.Voice{Name: "narrator", Title: "Narrator", Needs: []string{"NARRATOR_KEY"},
//				Formats: []string{"mp3"}, Rate: 24000, Picks: true,
//				Speak: func(ctx context.Context, request extensionsdk.SpeakRequest) ([]byte, string, error) {
//					audio, err := synthesize(ctx, host, request, "mp3")
//					return audio, "mp3", err
//				},
//				Stream: func(ctx context.Context, request extensionsdk.SpeakRequest, send func(pcm []byte) error) error {
//					response, err := host.Fetch(ctx, speechRequest(host, request, "pcm_24000"))
//					if err != nil {
//						return err
//					}
//					for audio := response.Body; len(audio) > 0; audio = audio[min(len(audio), 9600):] {
//						if err := send(audio[:min(len(audio), 9600)]); err != nil {
//							return err
//						}
//					}
//					return nil
//				},
//				Voices: func(ctx context.Context, search extensionsdk.VoiceSearch) (extensionsdk.VoicePage, error) {
//					return voicesOf(ctx, host, search)
//				}})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
//
// The manifest names the hosts it reaches (grants.net) and the variables it needs. A sentence icebath stops hearing, as the user cuts
// the speech, ends the context Stream is handed and fails send. A module goes on making pieces between icebath's asks for them, as a
// program does
type Voice struct {
	Name  string
	Title string
	About string
	Needs []string
	// Most characters one request takes, which longer text is split under. Icebath's own limit when zero
	Limit int
	// Formats of the files it writes, the first the one it writes when asked for one it does not. Any format it is asked for when none
	Formats []string
	// Models a user can pick, and the one it speaks with when none is picked
	Models  []SpeechModel
	Default string
	// Speech of the text as one file, in the format asked for or another it names
	Speak func(ctx context.Context, request SpeakRequest) (audio []byte, format string, err error)
	// Speaks a sentence as 16 bit little endian mono PCM at Rate, each piece handed to send as it is made. nil for a voice that writes
	// whole files only. send waits while icebath holds as much as it plays ahead, and fails once icebath stopped listening
	Stream func(ctx context.Context, request SpeakRequest, send func(pcm []byte) error) error
	Rate   int
	// One page of the voices it speaks with that a search finds, nil for a voice that lists none. With Picks the model may pick one of them
	// for each call
	Voices func(ctx context.Context, search VoiceSearch) (VoicePage, error)
	Picks  bool
	// Loads what it keeps between requests as speech turns on, and lets go of it once nothing holds speech. nil for a voice that keeps
	// nothing
	Warm, Release func(ctx context.Context) error
}

// Model of a voice or a recognizer: its id, the name a user knows it by, and what it is good at
type SpeechModel struct {
	ID    string
	Title string
	About string
}

// Text to speak and how
type SpeakRequest struct {
	Text string
	// Format asked for, such as mp3, ogg or wav. Empty for a stream, which is PCM
	Format string
	// From 0.25 to 4, the voice's own when zero
	Speed float64
	// How to speak, for a voice that takes directions. The voice the call picked, otherwise the one the user picked, the voice's own when
	// empty; the model the user picked, the voice's own when empty
	Instructions string
	Voice        string
	Model        string
}

// A search of the voices a voice speaks with: words of a name or description, a language as a BCP 47 code, a gender, the cursor of the
// page asked for, empty for the first, and the most voices the page holds
type VoiceSearch struct {
	Query, Language, Gender, Cursor string
	Size                            int
}

// One page of voices, the cursor of the next page, empty after the last, and how many voices the search finds in all, 0 when not known
type VoicePage struct {
	Voices []VoiceEntry
	Next   string
	Total  int
}

// One voice: the id a request names it by, the name a user knows it by, the languages it speaks, its gender, the styles it speaks in,
// the samples a second of its audio, what it is, and the address of a sample of it
type VoiceEntry struct {
	ID, Name  string
	Languages []string
	Gender    string
	Styles    []string
	Rate      int
	About     string
	Preview   string
}

func (v Voice) bind() (*binding, error) {
	name, err := named("voice", "a name", v.Name)
	if err != nil {
		return nil, err
	}
	switch {
	case v.Speak == nil:
		return nil, fmt.Errorf("voice %s has no speak function", name)
	case v.Stream != nil && v.Rate <= 0:
		return nil, fmt.Errorf("voice %s streams but has no PCM sample rate", name)
	case v.Picks && v.Voices == nil:
		return nil, fmt.Errorf("voice %s lets the model pick a voice but has an empty voice list", name)
	case (v.Warm == nil) != (v.Release == nil):
		return nil, fmt.Errorf("voice %s needs both a load and an unload function, or neither", name)
	}
	spec := &protocolv1.Voice{Name: name, Title: v.Title, About: v.About, Needs: variables(v.Needs), Limit: count(v.Limit), Formats: v.Formats,
		Streams: v.Stream != nil, Rate: count(v.Rate), Lists: v.Voices != nil, Picks: v.Picks, Models: speechModels(v.Models),
		DefaultModel: v.Default, Warms: v.Warm != nil}
	made := &speakings{running: map[string]*speaking{}}
	return &binding{noun: "voice", key: name, spec: spec, release: made.close,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			switch asked := request.(type) {
			case *protocolv1.Speak:
				audio, format, err := v.Speak(ctx, SpeakRequest{Text: asked.GetText(), Format: asked.GetFormat(), Speed: asked.GetSpeed(),
					Instructions: asked.GetInstructions(), Voice: asked.GetVoice(), Model: asked.GetModel()})
				if err != nil {
					return nil, err
				}
				if format == "" {
					format = asked.GetFormat()
				}
				return &protocolv1.Audio{Audio: audio, Format: format}, nil
			case *protocolv1.SpeechStart:
				if v.Stream == nil {
					break
				}
				handle, err := made.start(v.Stream, SpeakRequest{Text: asked.GetText(), Speed: asked.GetSpeed(), Instructions: asked.GetInstructions(),
					Voice: asked.GetVoice(), Model: asked.GetModel()})
				if err != nil {
					return nil, err
				}
				return &protocolv1.SpeechOpened{Handle: handle, Rate: count(v.Rate)}, nil
			case *protocolv1.SpeechPoll:
				return made.poll(ctx, asked.GetHandle(), asked.GetAfter())
			case *protocolv1.SpeechCancel:
				made.cancel(asked.GetHandle())
				return nil, nil
			case *protocolv1.VoiceFind:
				if v.Voices == nil {
					break
				}
				page, err := v.Voices(ctx, VoiceSearch{Query: asked.GetQuery(), Language: asked.GetLanguage(), Gender: asked.GetGender(),
					Cursor: asked.GetCursor(), Size: int(asked.GetSize())})
				if err != nil {
					return nil, err
				}
				found := &protocolv1.VoiceFound{Next: page.Next, Total: count(page.Total)}
				for _, entry := range page.Voices {
					found.Voices = append(found.Voices, &protocolv1.VoiceEntry{Id: entry.ID, Name: entry.Name, Languages: entry.Languages,
						Gender: entry.Gender, Styles: entry.Styles, Rate: count(entry.Rate), About: entry.About, Preview: entry.Preview})
				}
				return found, nil
			case *protocolv1.VoiceWarm:
				if v.Warm == nil {
					break
				}
				return nil, v.Warm(ctx)
			case *protocolv1.VoiceRelease:
				if v.Release == nil {
					break
				}
				return nil, v.Release(ctx)
			}
			return nil, unserved("voice", name, request)
		}}, nil
}

// Models as the protocol carries them
func speechModels(models []SpeechModel) []*protocolv1.SpeechModel {
	var out []*protocolv1.SpeechModel
	for _, model := range models {
		out = append(out, &protocolv1.SpeechModel{Id: model.ID, Title: model.Title, About: model.About})
	}
	return out
}

// Bytes of PCM a stream holds that icebath has not taken before its voice waits, the most one answer of a poll carries, and how long a
// poll waits for a piece before it answers with none, during which a module goes on making them
const (
	speechQueue = 512 << 10
	speechBatch = 256 << 10
	speechHold  = 2 * time.Second
)

// Why send fails once icebath stopped listening to a stream
var errUnheard = errors.New("icebath stopped listening to the speech")

// Streams a voice speaks now, by handle
type speakings struct {
	mu      sync.Mutex
	made    int
	running map[string]*speaking
	// The voice was disposed or the extension unloaded, so a stream asked for late is refused
	closed bool
}

// One stream: its pieces icebath has not let go of yet, numbered from first, the bytes they hold, and once it ended whether its voice failed
type speaking struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	// Closed and made again at each change, waking whoever waits
	changed chan struct{}
	first   int64
	pieces  [][]byte
	bytes   int
	done    bool
	err     error
}

// Wakes whoever waits on the stream. Its lock held
func (s *speaking) wake() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// Starts speaking on a context of its own, which icebath's cancel ends, and answers the stream's handle
func (m *speakings) start(stream func(context.Context, SpeakRequest, func([]byte) error) error, request SpeakRequest) (string, error) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &speaking{ctx: ctx, cancel: cancel, changed: make(chan struct{})}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		cancel()
		return "", errors.New("the voice was disposed or the extension unloaded")
	}
	m.made++
	handle := strconv.Itoa(m.made)
	m.running[handle] = s
	m.mu.Unlock()
	go func() {
		err := stream(ctx, request, s.send)
		s.mu.Lock()
		s.done, s.err = true, err
		s.wake()
		s.mu.Unlock()
	}()
	return handle, nil
}

// Hands icebath PCM as it is made, a piece of it at a time no larger than one answer of a poll carries. Failing once icebath stopped
// listening
func (s *speaking) send(pcm []byte) error {
	for len(pcm) > 0 {
		n := min(len(pcm), speechBatch)
		if err := s.put(pcm[:n]); err != nil {
			return err
		}
		pcm = pcm[n:]
	}
	return nil
}

// Keeps one piece for icebath, waiting while the pieces it has not taken hold the stream's limit
func (s *speaking) put(pcm []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.bytes > 0 && s.bytes+len(pcm) > speechQueue {
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-s.ctx.Done():
		}
		s.mu.Lock()
		if s.ctx.Err() != nil {
			return errUnheard
		}
	}
	if s.ctx.Err() != nil {
		return errUnheard
	}
	s.pieces = append(s.pieces, append([]byte(nil), pcm...))
	s.bytes += len(pcm)
	s.wake()
	return nil
}

// The pieces of the stream from the number after, letting go of those before it, once there is one or the stream ended or the hold ran
// out. An ended stream is let go of once its last piece was told
func (m *speakings) poll(ctx context.Context, handle string, after int64) (*protocolv1.SpeechPieces, error) {
	m.mu.Lock()
	s := m.running[handle]
	m.mu.Unlock()
	if s == nil {
		return nil, wire.Unknown("no speech is being made as %s", handle)
	}
	timer := time.NewTimer(speechHold)
	defer timer.Stop()
	s.mu.Lock()
	for after > s.first && len(s.pieces) > 0 {
		s.bytes -= len(s.pieces[0])
		s.pieces, s.first = s.pieces[1:], s.first+1
		s.wake()
	}
	for !s.done && s.first+int64(len(s.pieces)) <= after {
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
			s.mu.Lock()
			continue
		case <-timer.C:
		case <-ctx.Done():
		}
		s.mu.Lock()
		break
	}
	out := &protocolv1.SpeechPieces{}
	size := 0
	at := max(after, s.first)
	for i := at - s.first; i < int64(len(s.pieces)); i++ {
		piece := s.pieces[i]
		if len(out.Pieces) > 0 && size+len(piece) > speechBatch {
			break
		}
		out.Pieces = append(out.Pieces, &protocolv1.SpeechPiece{Number: s.first + i, Pcm: piece})
		size += len(piece)
	}
	told := at + int64(len(out.Pieces))
	if s.done && told == s.first+int64(len(s.pieces)) {
		out.Done = true
		if s.err != nil && !errors.Is(s.err, errUnheard) {
			out.Failure = strings.TrimSpace(s.err.Error())
		}
	}
	s.mu.Unlock()
	if out.Done {
		m.cancel(handle)
	}
	return out, nil
}

// Stops the stream of the handle and lets go of it
func (m *speakings) cancel(handle string) {
	m.mu.Lock()
	s := m.running[handle]
	delete(m.running, handle)
	m.mu.Unlock()
	if s != nil {
		s.cancel()
	}
}

// Stops every stream, as the voice is disposed or the extension unloads
func (m *speakings) close() {
	m.mu.Lock()
	running := m.running
	m.running, m.closed = map[string]*speaking{}, true
	m.mu.Unlock()
	for _, s := range running {
		s.cancel()
	}
}

// Service that turns speech into text beside icebath's own, picked as Speech to text under Voice and heard in voice mode and the voice
// messages of chat apps. It transcribes files whole with Transcribe. With Listen it hears speech as it is spoken, telling icebath the words
// as it hears them, interim ones replaced by final ones, and with Endpoints where the speaker stopped, which ends the recording there
// rather than at the silence the microphone hears. A whole extension:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.Recognizer{Name: "scribe", Title: "Scribe", Needs: []string{"SCRIBE_KEY"},
//				Languages: []string{"en", "de"}, Cloud: true, MaxBytes: 50 << 20, Endpoints: true,
//				Transcribe: func(ctx context.Context, speech extensionsdk.Speech) (extensionsdk.Transcript, error) {
//					return transcribe(ctx, host, speech)
//				},
//				Listen: func(ctx context.Context, listening extensionsdk.Listening, hearing *extensionsdk.Hearing) (extensionsdk.Listener, error) {
//					return &stream{model: load(listening.Language), hearing: hearing}, nil
//				}})
//			return err
//		})
//	}
//
//	// Each piece of 16 kHz PCM is heard as it comes: the words so far as interim ones, a pause ending them as final ones
//	func (s *stream) Push(pcm []byte) error {
//		words, paused := s.model.Accept(pcm)
//		if !paused {
//			s.hearing.Interim(words)
//			return nil
//		}
//		s.hearing.Final(words)
//		if s.model.Silent() {
//			s.hearing.Stopped()
//		}
//		return nil
//	}
//
//	func (s *stream) Finish(context.Context) (extensionsdk.Transcript, error) {
//		s.hearing.Final(s.model.Flush())
//		return extensionsdk.Transcript{}, nil
//	}
//
//	func (s *stream) Close() { s.model.Free() }
//
//	func main() { extensionsdk.Main() }
//
// A transcript of Finish with no text takes the final words told. icebath feeds the audio in order, one feed at a time, and gives a live
// transcription up by closing it. A module hears between icebath's feeds, as a program does
type Recognizer struct {
	Name  string
	Title string
	About string
	Needs []string
	// Languages it hears as BCP 47 codes, any when none, which a user picks from on its page
	Languages []string
	// Models a user can pick, and the one it hears with when none is picked
	Models  []SpeechModel
	Default string
	// It runs elsewhere, so silence is trimmed from a recording before it is sent
	Cloud bool
	// Most bytes and the longest audio one file it is sent holds, a longer recording cut at its pauses; 25 MB and any length when zero
	MaxBytes  int64
	MaxLength time.Duration
	// Text of one audio file
	Transcribe func(ctx context.Context, speech Speech) (Transcript, error)
	// Opens a live transcription of 16 kHz 16 bit little endian mono PCM, the words it hears told through hearing as they come. nil for a
	// recognizer that transcribes whole files only
	Listen func(ctx context.Context, listening Listening, hearing *Hearing) (Listener, error)
	// It hears where the speaker stopped and says so with Hearing.Stopped
	Endpoints bool
}

// What a recognizer transcribes: the bytes of an audio file in the format its extension names, and the model, language and hint text
// asked for
type Speech struct {
	Audio    []byte
	Format   string
	Model    string
	Language string
	Prompt   string
}

// Text heard, NoSpeech set when nothing was said
type Transcript struct {
	Text     string
	NoSpeech bool
}

// What a live transcription hears with: the language, hint text and model asked for, and the samples a second of its audio, 16000
type Listening struct {
	Language, Prompt, Model string
	Rate                    int
}

// One live transcription a recognizer holds
type Listener interface {
	// Takes the next piece of audio as it is spoken
	Push(pcm []byte) error
	// The audio ended: the whole transcript once it is heard, its text empty to take the final words told
	Finish(ctx context.Context) (Transcript, error)
	// Lets go of what it holds, icebath being done with it
	Close()
}

// Tells icebath what a live transcription hears as it hears it, from any goroutine
type Hearing struct {
	mu      sync.Mutex
	words   []*protocolv1.ListenWords
	ended   bool
	changed chan struct{}
}

// Words heard so far that may still change, replacing the interim words told before them
func (h *Hearing) Interim(text string) { h.tell(text, false) }

// Words heard that stand, kept as they are
func (h *Hearing) Final(text string) { h.tell(text, true) }

// The speaker stopped, which ends the recording there, for a recognizer with Endpoints
func (h *Hearing) Stopped() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ended = true
	h.wake()
}

func (h *Hearing) tell(text string, final bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.words = append(h.words, &protocolv1.ListenWords{Text: text, Final: final})
	h.wake()
}

// Wakes a feed waiting on what is heard. The lock held
func (h *Hearing) wake() {
	close(h.changed)
	h.changed = make(chan struct{})
}

// What was told since the last take, and whether the speaker stopped since
func (h *Hearing) take() ([]*protocolv1.ListenWords, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	words, ended := h.words, h.ended
	h.words, h.ended = nil, false
	return words, ended
}

// Closed once something is heard after the moment of asking
func (h *Hearing) next() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.changed
}

func (r Recognizer) bind() (*binding, error) {
	name, err := named("recognizer", "a name", r.Name)
	if err != nil {
		return nil, err
	}
	switch {
	case r.Transcribe == nil:
		return nil, fmt.Errorf("recognizer %s has no transcribe function", name)
	case r.Endpoints && r.Listen == nil:
		return nil, fmt.Errorf("recognizer %s hears where the speaker stops but does not listen live", name)
	case r.MaxBytes < 0 || r.MaxLength < 0:
		return nil, fmt.Errorf("recognizer %s takes files of less than nothing", name)
	}
	spec := &protocolv1.Recognizer{Name: name, Title: r.Title, About: r.About, Needs: variables(r.Needs), Live: r.Listen != nil,
		Endpoints: r.Endpoints, Languages: r.Languages, Models: speechModels(r.Models), DefaultModel: r.Default, Cloud: r.Cloud,
		MaxBytes: r.MaxBytes, MaxSeconds: r.MaxLength.Seconds()}
	made := &listenings{running: map[string]*listening{}}
	return &binding{noun: "recognizer", key: name, spec: spec, release: made.close,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			switch asked := request.(type) {
			case *protocolv1.Transcribe:
				heard, err := r.Transcribe(ctx, Speech{Audio: asked.GetAudio(), Format: asked.GetFormat(), Model: asked.GetModel(),
					Language: asked.GetLanguage(), Prompt: asked.GetPrompt()})
				return &protocolv1.Transcript{Text: heard.Text, NoSpeech: heard.NoSpeech}, err
			case *protocolv1.ListenStart:
				if r.Listen == nil {
					break
				}
				handle, err := made.start(r.Listen, Listening{Language: asked.GetLanguage(), Prompt: asked.GetPrompt(), Model: asked.GetModel(),
					Rate: int(asked.GetRate())})
				if err != nil {
					return nil, err
				}
				return &protocolv1.ListenOpened{Handle: handle}, nil
			case *protocolv1.ListenFeed:
				return made.feed(ctx, asked)
			case *protocolv1.ListenCancel:
				made.cancel(asked.GetHandle())
				return nil, nil
			}
			return nil, unserved("recognizer", name, request)
		}}, nil
}

// Live transcriptions a recognizer holds now, by handle
type listenings struct {
	mu      sync.Mutex
	made    int
	running map[string]*listening
	// The recognizer was disposed or the extension unloaded, so a transcription asked for late is refused
	closed bool
}

// One live transcription: what it hears with, the number of the feed due next, and once its audio ended its transcript or why it failed
type listening struct {
	ctx      context.Context
	cancel   context.CancelFunc
	listener Listener
	hearing  *Hearing
	// Held through a feed, so feeds are heard one at a time
	mu         sync.Mutex
	next       int64
	finishing  bool
	done       chan struct{}
	transcript Transcript
	err        error
}

// Opens a live transcription on a context of its own, which icebath's cancel ends, and answers its handle
func (m *listenings) start(listen func(context.Context, Listening, *Hearing) (Listener, error), asked Listening) (string, error) {
	ctx, cancel := context.WithCancel(context.Background())
	hearing := &Hearing{changed: make(chan struct{})}
	listener, err := listen(ctx, asked, hearing)
	switch {
	case err != nil:
		cancel()
		return "", err
	case listener == nil:
		cancel()
		return "", errors.New("the recognizer did not open a live transcription")
	}
	l := &listening{ctx: ctx, cancel: cancel, listener: listener, hearing: hearing, done: make(chan struct{})}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		cancel()
		listener.Close()
		return "", errors.New("the recognizer was disposed or the extension unloaded")
	}
	m.made++
	handle := strconv.Itoa(m.made)
	m.running[handle] = l
	m.mu.Unlock()
	return handle, nil
}

// Hears one feed: its audio pushed in order, the end of the audio finishing the transcription behind the feed, and what was heard since
// answered at once while audio comes, or after the end once more was heard, it finished or the hold ran out. A transcription that is done
// is let go of once that is told
func (m *listenings) feed(ctx context.Context, asked *protocolv1.ListenFeed) (*protocolv1.ListenHeard, error) {
	m.mu.Lock()
	l := m.running[asked.GetHandle()]
	m.mu.Unlock()
	if l == nil {
		return nil, wire.Unknown("no live transcription is open as %s", asked.GetHandle())
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if asked.GetNumber() != l.next {
		return nil, fmt.Errorf("the audio numbered %d came where %d was due", asked.GetNumber(), l.next)
	}
	l.next++
	if pcm := asked.GetPcm(); len(pcm) > 0 && !l.finishing {
		if err := l.listener.Push(pcm); err != nil {
			m.cancel(asked.GetHandle())
			return &protocolv1.ListenHeard{Done: true, Failure: strings.TrimSpace(err.Error())}, nil
		}
	}
	if asked.GetEnd() && !l.finishing {
		l.finishing = true
		go func() {
			transcript, err := l.listener.Finish(l.ctx)
			l.hearing.mu.Lock()
			l.transcript, l.err = transcript, err
			close(l.done)
			l.hearing.wake()
			l.hearing.mu.Unlock()
		}()
	}
	if asked.GetEnd() {
		timer := time.NewTimer(speechHold)
		defer timer.Stop()
		select {
		case <-l.done:
		case <-l.hearing.next():
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	words, ended := l.hearing.take()
	out := &protocolv1.ListenHeard{Words: words, Ended: ended}
	select {
	case <-l.done:
		// What the recognizer told as it finished goes with its transcript
		later, stopped := l.hearing.take()
		out.Words, out.Ended = append(out.Words, later...), out.Ended || stopped
		out.Done, out.Text, out.NoSpeech = true, l.transcript.Text, l.transcript.NoSpeech
		if l.err != nil {
			out.Failure = strings.TrimSpace(l.err.Error())
		}
		m.cancel(asked.GetHandle())
	default:
	}
	return out, nil
}

// Stops the live transcription of the handle and lets go of it
func (m *listenings) cancel(handle string) {
	m.mu.Lock()
	l := m.running[handle]
	delete(m.running, handle)
	m.mu.Unlock()
	if l != nil {
		l.cancel()
		l.listener.Close()
	}
}

// Stops every live transcription, as the recognizer is disposed or the extension unloads
func (m *listenings) close() {
	m.mu.Lock()
	running := m.running
	m.running, m.closed = map[string]*listening{}, true
	m.mu.Unlock()
	for _, l := range running {
		l.cancel()
		l.listener.Close()
	}
}
