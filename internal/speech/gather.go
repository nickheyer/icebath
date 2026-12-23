package speech

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// gatherLimit is the most audio a gathered live transcription keeps. Audio past it is not transcribed.
const gatherLimit = 2 * time.Hour

// gatherBytes is gatherLimit in bytes of 16-bit mono PCM at LiveRate.
const gatherBytes = int(gatherLimit/time.Second) * LiveRate * 2

// gathered is a live transcription for a recognizer that does not stream: it writes the audio it is fed to a WAV file and transcribes
// the whole recording once the audio ends.
type gathered struct {
	job    *Job
	life   context.Context
	cancel context.CancelFunc
	file   *os.File
	mu     sync.Mutex
	// size counts the bytes of PCM written, failed is why the file took no more, and ended is set once the audio ended or was cancelled
	size   int
	failed error
	ended  bool
	gone   sync.Once
}

// Gather returns a live transcription of 16-bit mono PCM at LiveRate that tells no partial words and, once Finish is called,
// transcribes the whole recording with the profile's recognizer, for a recognizer that does not stream or a live session that could not
// open. It keeps up to two hours of audio in a file under the profile's scratch folder. It fails at once, saying why and what fixes it,
// when the profile cannot transcribe. ctx bounds the transcription. It also returns the name of the recognizer that transcribes.
func (j *Job) Gather(ctx context.Context) (Live, string, error) {
	recognition := j.Recognition(ctx)
	if h := recognition.Hindrance; h != nil {
		return nil, recognition.Name, errors.New(h.failure().Error)
	}
	file, err := os.CreateTemp(j.Scratch(), "icebath-dictation-*.wav")
	if err != nil {
		return nil, recognition.Name, err
	}
	if _, err := file.Write(WAV(nil, LiveRate, 1, 2)); err != nil {
		file.Close()
		os.Remove(file.Name())
		return nil, recognition.Name, err
	}
	life, cancel := context.WithCancel(ctx)
	return &gathered{job: j, life: life, cancel: cancel, file: file}, recognition.Name, nil
}

// Push keeps pcm for the transcription.
func (g *gathered) Push(pcm []byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ended || g.failed != nil {
		return
	}
	pcm = pcm[:min(len(pcm), gatherBytes-g.size)]
	if len(pcm) == 0 {
		return
	}
	if _, err := g.file.Write(pcm); err != nil {
		g.failed = err
		return
	}
	g.size += len(pcm)
}

// Finish transcribes the recording, waiting at most timeout seconds for the recognizer, or as long as it takes when timeout is 0.
func (g *gathered) Finish(timeout float64) Transcript {
	g.mu.Lock()
	if g.ended {
		g.mu.Unlock()
		return Failure("cancelled")
	}
	g.ended = true
	size, failed := g.size-g.size%2, g.failed
	g.mu.Unlock()
	defer g.cancel()
	defer g.discard()
	if failed == nil && size > 0 {
		failed = g.seal(size)
	}
	switch {
	case failed != nil:
		return Failure("Could not keep the recording to transcribe it: " + strs.Full(failed.Error()))
	case size == 0:
		return Transcript{Success: true, NoSpeech: true}
	}
	ctx := g.life
	if timeout > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(g.life, time.Duration(timeout*float64(time.Second)))
		defer stop()
	}
	return g.job.Transcribe(ctx, g.file.Name(), "", "dictation")
}

// seal writes the WAV header for size bytes of PCM, drops a trailing half sample and closes the file.
func (g *gathered) seal(size int) error {
	header := WAV(nil, LiveRate, 1, 2)
	binary.LittleEndian.PutUint32(header[4:], uint32(36+size))
	binary.LittleEndian.PutUint32(header[40:], uint32(size))
	_, err := g.file.WriteAt(header, 0)
	if err == nil {
		err = g.file.Truncate(int64(len(header) + size))
	}
	if cerr := g.file.Close(); err == nil {
		err = cerr
	}
	return err
}

// Cancel drops the recording. A transcription already running stops.
func (g *gathered) Cancel() {
	g.mu.Lock()
	first := !g.ended
	g.ended = true
	g.mu.Unlock()
	g.cancel()
	if first {
		g.discard()
	}
}

// discard closes and removes the recording's file, once.
func (g *gathered) discard() {
	g.gone.Do(func() {
		g.file.Close()
		os.Remove(g.file.Name())
	})
}
