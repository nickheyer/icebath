package voice

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/speech"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
)

// Speech service client and callbacks for a single profile.
type backend struct {
	client  speechv1connect.SpeechServiceClient
	profile func() string
	// Returns the session ID used to prompt before installing a voice dependency
	session func() string
	// Called when a program installation is declined
	refused func(program string)
}

// sessionID returns the current session ID, or an empty string.
func (b *backend) sessionID() string {
	if b.session == nil {
		return ""
	}
	return b.session()
}

func (b *backend) voice(ctx context.Context) (*speechv1.VoiceReply, error) {
	return b.client.Voice(ctx, &speechv1.VoiceRequest{Profile: b.profile()})
}

// transcribe sends an audio file on disk to the speech service for transcription.
func (b *backend) transcribe(ctx context.Context, path string) (speech.Transcript, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return speech.Transcript{}, err
	}
	format := strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
	reply, err := b.client.Transcribe(ctx, &speechv1.TranscribeRequest{Profile: b.profile(), Audio: data, Format: format, Session: b.sessionID()})
	if err != nil {
		return speech.Transcript{}, err
	}
	if program := reply.GetInstall().GetProgram(); program != "" && b.refused != nil {
		b.refused(program)
	}
	return heard(reply), nil
}

func heard(t *speechv1.Transcript) speech.Transcript {
	return speech.Transcript{Success: t.GetSuccess(), Text: t.GetText(), Error: t.GetError(), Provider: t.GetProvider(), NoSpeech: t.GetNoSpeech(),
		Filtered: t.GetFiltered(), Segments: int(t.GetSegments()), Kind: t.GetKind()}
}

// Streamed audio clip returned by the speech service.
type clip struct {
	format string
	rate   int
	data   chan []byte
}

// Maximum wait for the player to consume the next live chunk before aborting playback.
const chunkWait = 30 * time.Second

// errFull reports that the player did not take the next live chunk within chunkWait.
var errFull error = queueFull{}

// queueFull is the type of errFull. Its message names chunkWait.
type queueFull struct{}

func (queueFull) Error() string { return "audio chunk queue stayed full for " + chunkWait.String() }

// speak synthesizes text using the given profile and passes each clip to each as streaming starts.
func (b *backend) speak(ctx context.Context, profile, text string, live bool, each func(c *clip)) error {
	stream, err := b.client.Speak(ctx, &speechv1.SpeakRequest{Profile: profile, Text: text, Live: live, Session: b.sessionID()})
	if err != nil {
		return err
	}
	defer stream.Close()
	var current *clip
	defer func() {
		if current != nil {
			close(current.data)
		}
	}()
	for {
		part, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch part := part.GetPart().(type) {
		case *speechv1.Audio_Install:
			if b.refused != nil {
				b.refused(part.Install.GetProgram())
			}
		case *speechv1.Audio_Clip:
			if current != nil {
				close(current.data)
			}
			current = &clip{format: part.Clip.GetFormat(), rate: int(part.Clip.GetRate()), data: make(chan []byte, 256)}
			each(current)
		case *speechv1.Audio_Data:
			if current == nil {
				return errors.New("server sent audio data before clip metadata")
			}
			var full <-chan time.Time
			if live {
				full = time.After(chunkWait)
			}
			select {
			case current.data <- part.Data:
			case <-full:
				return errFull
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// Active streaming transcription session fed while recording.
type liveSession struct {
	backend  *backend
	id       string
	provider string
	cancel   context.CancelFunc
	final    chan speech.Transcript
	mu       sync.Mutex
	// Queued PCM chunks awaiting upload and wake signal for the sender goroutine
	queue [][]byte
	wake  chan struct{}
	ended bool
	fed   chan struct{}
	// Closed when the recognizer detects end of speech
	stopped  chan struct{}
	stopOnce sync.Once
}

// heardEnd returns a channel closed when the recognizer detects end of speech, or open if endpointing is local.
func (s *liveSession) heardEnd() <-chan struct{} { return s.stopped }

// listen opens a streaming transcription session at rate, or returns nil if streaming is unsupported.
func (b *backend) listen(ctx context.Context, rate int, partial func(string)) (*liveSession, error) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stream, err := b.client.Listen(ctx, &speechv1.ListenRequest{Profile: b.profile(), Rate: int32(rate)})
	if err != nil {
		cancel()
		return nil, err
	}
	first, err := stream.Receive()
	if err != nil {
		cancel()
		stream.Close()
		return nil, err
	}
	opened := first.GetOpened()
	if opened.GetId() == "" {
		cancel()
		stream.Close()
		return nil, nil
	}
	s := &liveSession{backend: b, id: opened.GetId(), provider: opened.GetProvider(), cancel: cancel, final: make(chan speech.Transcript, 1),
		wake: make(chan struct{}, 1), fed: make(chan struct{}), stopped: make(chan struct{})}
	go func() {
		defer stream.Close()
		for {
			event, err := stream.Receive()
			if err != nil {
				switch {
				case ctx.Err() != nil:
					s.final <- speech.Transcript{Error: "cancelled", Provider: s.provider}
				case errors.Is(err, io.EOF):
					// Server sends final text before closing; EOF without one means the stream dropped
					s.final <- speech.Transcript{Error: "live transcription ended before receiving final text", Provider: s.provider}
				default:
					s.final <- speech.Transcript{Error: fmt.Sprintf("live transcription failed: %s", err), Provider: s.provider}
				}
				return
			}
			switch event := event.GetEvent().(type) {
			case *speechv1.Heard_Partial:
				if partial != nil {
					partial(event.Partial)
				}
			case *speechv1.Heard_Ended:
				s.stopOnce.Do(func() { close(s.stopped) })
			case *speechv1.Heard_Final:
				s.final <- heard(event.Final)
				return
			}
		}
	}()
	// Send audio sequentially on a background goroutine so the capture callback never blocks on network I/O
	go func() {
		defer close(s.fed)
		for {
			s.mu.Lock()
			batch, ended := s.queue, s.ended
			s.queue = nil
			s.mu.Unlock()
			for _, chunk := range batch {
				if _, err := b.client.Feed(ctx, &speechv1.FeedRequest{Id: s.id, Pcm: chunk}); err != nil &&
					(connect.CodeOf(err) == connect.CodeNotFound || ctx.Err() != nil) {
					return
				}
			}
			if ended && len(batch) == 0 {
				return
			}
			if !ended {
				select {
				case <-s.wake:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return s, nil
}

func (s *liveSession) nudge() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// push queues a PCM chunk for upload unless the session has already ended.
func (s *liveSession) push(pcm []byte) {
	s.mu.Lock()
	if !s.ended {
		s.queue = append(s.queue, append([]byte(nil), pcm...))
	}
	s.mu.Unlock()
	s.nudge()
}

// end marks the audio stream complete so the server can finalize the transcript.
func (s *liveSession) end() {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	s.mu.Unlock()
	s.nudge()
	go func() {
		<-s.fed
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.backend.client.Feed(ctx, &speechv1.FeedRequest{Id: s.id, End: true, Timeout: speech.FinishTimeout})
	}()
}

// finish ends the stream and waits up to timeout seconds for the final transcript.
func (s *liveSession) finish(timeout float64) speech.Transcript {
	s.end()
	select {
	case t := <-s.final:
		s.cancel()
		return t
	case <-time.After(time.Duration(timeout * float64(time.Second))):
		s.drop()
		return speech.Transcript{Error: "live transcription timed out", Provider: s.provider}
	}
}

// drop cancels the streaming session and discards queued audio.
func (s *liveSession) drop() {
	s.mu.Lock()
	s.ended, s.queue = true, nil
	s.mu.Unlock()
	s.nudge()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.backend.client.Feed(ctx, &speechv1.FeedRequest{Id: s.id, Cancel: true})
	s.cancel()
}
