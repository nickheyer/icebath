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

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Voice registers a text-to-speech provider selectable under Voice > Speech.
// Implementations provide full-file synthesis via Speak and optional 16-bit little-endian
// mono PCM streaming via Stream. Canceling Stream's context or failing send indicates playback stopped.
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
type Voice struct {
	Name    string
	Title   string
	About   string
	Needs   []string
	Limit   int
	Formats []string
	Models  []SpeechModel
	Default string
	Speak   func(ctx context.Context, request SpeakRequest) (audio []byte, format string, err error)
	// Stream emits 16-bit little-endian mono PCM at Rate. send blocks on backpressure and fails after playback stops.
	Stream  func(ctx context.Context, request SpeakRequest, send func(pcm []byte) error) error
	Rate    int
	Voices  func(ctx context.Context, search VoiceSearch) (VoicePage, error)
	Picks   bool
	Warm    func(ctx context.Context) error
	Release func(ctx context.Context) error
}

// SpeechModel describes a selectable voice synthesis or transcription model.
type SpeechModel struct {
	ID    string
	Title string
	About string
}

// SpeakRequest configures a Voice.Speak or Voice.Stream call.
type SpeakRequest struct {
	Text         string
	Format       string
	Speed        float64
	Instructions string
	Voice        string
	Model        string
}

// VoiceSearch specifies filters and pagination for Voice.Voices.
type VoiceSearch struct {
	Query, Language, Gender, Cursor string
	Size                            int
}

// VoicePage contains a paginated list of available voices.
type VoicePage struct {
	Voices []VoiceEntry
	Next   string
	Total  int
}

// VoiceEntry describes an individual voice offered by a Voice provider.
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
		return nil, fmt.Errorf("voice %s is missing a Speak function", name)
	case v.Stream != nil && v.Rate <= 0:
		return nil, fmt.Errorf("voice %s enables Stream without a positive sample Rate", name)
	case v.Picks && v.Voices == nil:
		return nil, fmt.Errorf("voice %s enables Picks without a Voices function", name)
	case (v.Warm == nil) != (v.Release == nil):
		return nil, fmt.Errorf("voice %s must provide both Warm and Release, or neither", name)
	}
	spec := &protocolv1.Voice{Name: name, Title: v.Title, About: v.About, Needs: variables(v.Needs), Limit: count(v.Limit), Formats: v.Formats,
		Streams: v.Stream != nil, Rate: count(v.Rate), Lists: v.Voices != nil, Picks: v.Picks, Models: speechModels(v.Models),
		DefaultModel: v.Default, Warms: v.Warm != nil}
	made := &speakings{running: map[string]*speaking{}}
	var (
		warmMu sync.Mutex
		warmed bool
	)
	releaseVoice := func() {
		made.close()
		if v.Release == nil {
			return
		}
		warmMu.Lock()
		shouldRelease := warmed
		warmed = false
		warmMu.Unlock()
		if shouldRelease {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = v.Release(ctx)
		}
	}
	return &binding{noun: "voice", key: name, spec: spec, release: releaseVoice,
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
				warmMu.Lock()
				err := v.Warm(ctx)
				if err == nil {
					warmed = true
				}
				warmMu.Unlock()
				return nil, err
			case *protocolv1.VoiceRelease:
				if v.Release == nil {
					break
				}
				warmMu.Lock()
				warmed = false
				err := v.Release(ctx)
				warmMu.Unlock()
				return nil, err
			}
			return nil, unserved("voice", name, request)
		}}, nil
}

func speechModels(models []SpeechModel) []*protocolv1.SpeechModel {
	var out []*protocolv1.SpeechModel
	for _, model := range models {
		out = append(out, &protocolv1.SpeechModel{Id: model.ID, Title: model.Title, About: model.About})
	}
	return out
}

const (
	speechQueue = 512 << 10
	speechBatch = 256 << 10
	speechHold  = 2 * time.Second
)

var errUnheard = errors.New("icebath stopped listening to speech stream")

type speakings struct {
	mu      sync.Mutex
	made    int
	running map[string]*speaking
	closed  bool
}

type speaking struct {
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	changed chan struct{}
	first   int64
	pieces  [][]byte
	bytes   int
	done    bool
	err     error
}

// wake broadcasts state changes under s.mu.
func (s *speaking) wake() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (m *speakings) start(stream func(context.Context, SpeakRequest, func([]byte) error) error, request SpeakRequest) (string, error) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &speaking{ctx: ctx, cancel: cancel, changed: make(chan struct{})}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		cancel()
		return "", errors.New("voice was disposed or extension unloaded")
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

func (m *speakings) poll(ctx context.Context, handle string, after int64) (*protocolv1.SpeechPieces, error) {
	m.mu.Lock()
	s := m.running[handle]
	m.mu.Unlock()
	if s == nil {
		return nil, wire.Unknown("speech stream %s is not active", handle)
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

func (m *speakings) cancel(handle string) {
	m.mu.Lock()
	s := m.running[handle]
	delete(m.running, handle)
	m.mu.Unlock()
	if s != nil {
		s.cancel()
	}
}

func (m *speakings) close() {
	m.mu.Lock()
	running := m.running
	m.running, m.closed = map[string]*speaking{}, true
	m.mu.Unlock()
	for _, s := range running {
		s.cancel()
	}
}

// Recognizer registers a speech-to-text backend selectable under Voice > Speech to text.
// Implementations provide full-file transcription via Transcribe and optional live streaming via Listen.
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
type Recognizer struct {
	Name       string
	Title      string
	About      string
	Needs      []string
	Languages  []string
	Models     []SpeechModel
	Default    string
	Cloud      bool
	MaxBytes   int64
	MaxLength  time.Duration
	Transcribe func(ctx context.Context, speech Speech) (Transcript, error)
	Listen     func(ctx context.Context, listening Listening, hearing *Hearing) (Listener, error)
	// Endpoints enables speech-endpoint signaling via Hearing.Stopped.
	Endpoints bool
}

// Speech contains audio bytes and hints for Recognizer.Transcribe.
type Speech struct {
	Audio    []byte
	Format   string
	Model    string
	Language string
	Prompt   string
}

// Transcript contains recognized text or indicates silence via NoSpeech.
type Transcript struct {
	Text     string
	NoSpeech bool
}

// Listening configures a live transcription session in Recognizer.Listen.
type Listening struct {
	Language, Prompt, Model string
	Rate                    int
}

// Listener consumes incremental 16 kHz PCM audio chunks during live transcription.
type Listener interface {
	Push(pcm []byte) error
	// Finish finalizes transcription after audio ends. An empty Text uses accumulated Final segments.
	Finish(ctx context.Context) (Transcript, error)
	Close()
}

// Hearing receives interim, final, and endpoint events from a live Listener.
type Hearing struct {
	mu      sync.Mutex
	words   []*protocolv1.ListenWords
	ended   bool
	changed chan struct{}
}

// Interim emits a replaceable partial transcription hypothesis.
func (h *Hearing) Interim(text string) { h.tell(text, false) }

// Final emits a finalized transcription segment.
func (h *Hearing) Final(text string) { h.tell(text, true) }

// Stopped signals an end-of-speech endpoint to stop recording when Endpoints is enabled.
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

// wake broadcasts updates under h.mu.
func (h *Hearing) wake() {
	close(h.changed)
	h.changed = make(chan struct{})
}

func (h *Hearing) take() ([]*protocolv1.ListenWords, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	words, ended := h.words, h.ended
	h.words, h.ended = nil, false
	return words, ended
}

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
		return nil, fmt.Errorf("recognizer %s is missing a Transcribe function", name)
	case r.Endpoints && r.Listen == nil:
		return nil, fmt.Errorf("recognizer %s enables Endpoints without a Listen function", name)
	case r.MaxBytes < 0 || r.MaxLength < 0:
		return nil, fmt.Errorf("recognizer %s cannot have negative MaxBytes or MaxLength", name)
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

type listenings struct {
	mu      sync.Mutex
	made    int
	running map[string]*listening
	closed  bool
}

type listening struct {
	ctx        context.Context
	cancel     context.CancelFunc
	listener   Listener
	hearing    *Hearing
	mu         sync.Mutex
	next       int64
	finishing  bool
	finished   bool
	closing    bool
	closed     bool
	done       chan struct{}
	transcript Transcript
	err        error
}

// stopLocked marks l as closing under l.mu and reports whether the caller owns calling l.listener.Close() after unlocking.
func (l *listening) stopLocked() bool {
	l.cancel()
	l.closing = true
	if (!l.finishing || l.finished) && !l.closed {
		l.closed = true
		return true
	}
	return false
}

// stop cancels l.ctx and closes l.listener once no Push or Finish call is active.
func (l *listening) stop(waitFinish bool) {
	l.cancel()
	l.mu.Lock()
	wasFinishing := l.finishing && !l.finished
	closeNow := l.stopLocked()
	l.mu.Unlock()
	if closeNow {
		l.listener.Close()
		return
	}
	if waitFinish && wasFinishing {
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-l.done:
		case <-timer.C:
		}
	}
}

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
		return "", errors.New("recognizer returned a nil Listener")
	}
	l := &listening{ctx: ctx, cancel: cancel, listener: listener, hearing: hearing, done: make(chan struct{})}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		cancel()
		listener.Close()
		return "", errors.New("recognizer was disposed or extension unloaded")
	}
	m.made++
	handle := strconv.Itoa(m.made)
	m.running[handle] = l
	m.mu.Unlock()
	return handle, nil
}

func (m *listenings) forget(handle string) {
	m.mu.Lock()
	delete(m.running, handle)
	m.mu.Unlock()
}

func (m *listenings) feed(ctx context.Context, asked *protocolv1.ListenFeed) (*protocolv1.ListenHeard, error) {
	m.mu.Lock()
	l := m.running[asked.GetHandle()]
	m.mu.Unlock()
	if l == nil {
		return nil, wire.Unknown("live transcription %s is not active", asked.GetHandle())
	}
	closeAfterUnlock := false
	defer func() {
		if closeAfterUnlock {
			l.listener.Close()
		}
	}()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closing || l.closed {
		return nil, wire.Unknown("live transcription %s is not active", asked.GetHandle())
	}
	if asked.GetNumber() != l.next {
		return nil, fmt.Errorf("received audio chunk %d, expected %d", asked.GetNumber(), l.next)
	}
	l.next++
	if pcm := asked.GetPcm(); len(pcm) > 0 && !l.finishing {
		if err := l.listener.Push(pcm); err != nil {
			m.forget(asked.GetHandle())
			closeAfterUnlock = l.stopLocked()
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

			l.mu.Lock()
			l.finished = true
			closeNow := l.closing && !l.closed
			if closeNow {
				l.closed = true
			}
			l.mu.Unlock()
			if closeNow {
				l.listener.Close()
			}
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
		later, stopped := l.hearing.take()
		l.hearing.mu.Lock()
		transcript, finishErr := l.transcript, l.err
		l.hearing.mu.Unlock()
		out.Words, out.Ended = append(out.Words, later...), out.Ended || stopped
		out.Done, out.Text, out.NoSpeech = true, transcript.Text, transcript.NoSpeech
		if finishErr != nil {
			out.Failure = strings.TrimSpace(finishErr.Error())
		}
		m.forget(asked.GetHandle())
		closeAfterUnlock = l.stopLocked()
	default:
	}
	return out, nil
}

func (m *listenings) cancel(handle string) {
	m.mu.Lock()
	l := m.running[handle]
	delete(m.running, handle)
	m.mu.Unlock()
	if l != nil {
		l.stop(false)
	}
}

func (m *listenings) close() {
	m.mu.Lock()
	running := m.running
	m.running, m.closed = map[string]*listening{}, true
	m.mu.Unlock()
	for _, l := range running {
		l.stop(true)
	}
}
