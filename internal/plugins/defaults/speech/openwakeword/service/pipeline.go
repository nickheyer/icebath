package service

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// openWakeWord's audio contract, which no model file states: it hears 16 kHz audio in chunks of 80 ms, the mel model reads each chunk
// with the 30 ms of audio before it, and the mel values are scaled by v/10 + 2 before the embedding model reads them. The buffers hold
// the latest ten seconds, eight of them counted as heard when the pipeline starts.
const (
	sampleRate = 16000
	chunk      = 1280
	overlap    = 480
	melSamples = chunk + overlap
	maxSeconds = 10
	autofill   = 8
)

// Input tensor ranks tell the package's models apart: the mel model reads audio samples, the embedding model reads a mel frame grid by band
// with one channel, and a wake model reads a run of embeddings.
const (
	audioRank     = 2
	melGridRank   = 4
	embeddingRank = 3
)

// bundle is the package's model files, sorted by what their tensors show each one is.
type bundle struct {
	mel, embedding string
	// wake are the wake models, each trained for one phrase, in name order
	wake []string
}

// bundles saves each models folder's sorting by the folder and its files' times, because sorting loads every model.
var bundles struct {
	sync.Mutex
	sorted map[string]bundle
}

// classify sorts a models folder's .tflite files by their tensor shapes. Where two models share a kind, the first in name order is taken.
func classify(t *tflite, dir string) (bundle, error) {
	paths, _ := filepath.Glob(filepath.Join(dir, "*.tflite"))
	slices.Sort(paths)
	key := dir
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil {
			key += "|" + filepath.Base(path) + "@" + info.ModTime().UTC().Format(time.RFC3339Nano)
		}
	}
	bundles.Lock()
	defer bundles.Unlock()
	if found, ok := bundles.sorted[key]; ok {
		return found, nil
	}
	var found bundle
	for _, path := range paths {
		rank, values, err := probe(t, path)
		if err != nil {
			log.Debug().Err(err).Str("file", path).Msg("An openWakeWord model file could not be loaded, so it was left out")
			continue
		}
		switch {
		case rank == audioRank && found.mel == "":
			found.mel = path
		case rank == melGridRank && found.embedding == "":
			found.embedding = path
		case rank == embeddingRank && values == 1:
			found.wake = append(found.wake, path)
		}
	}
	if found.mel == "" || found.embedding == "" {
		return bundle{}, fmt.Errorf("%s does not have the mel and embedding models in the shapes that openWakeWord runs. Install openWakeWord again in %s.", dir,
			place)
	}
	if bundles.sorted == nil {
		bundles.sorted = map[string]bundle{}
	}
	bundles.sorted[key] = found
	return found, nil
}

// features runs the mel spectrogram and embedding models over a rolling audio buffer, sized by the two models' tensors
type features struct {
	mel, emb     *stage
	audio        []float32
	pendingAudio int
	frames       []float32
	pendingMels  int
	// mels is the mel bands per frame, embFrames the frames one embedding reads, embStep the frames one chunk adds, embValues the values of
	// one embedding, and maxMels the buffer's frame capacity
	mels, embFrames, embStep, embValues, maxMels int
}

func newFeatures(t *tflite, melPath, embPath string) (*features, error) {
	emb, err := newStage(t, embPath, nil)
	if err != nil {
		return nil, err
	}
	if dims := emb.t.numDims(emb.in); dims != melGridRank {
		emb.release()
		return nil, emb.shape(fmt.Sprintf("embedding input has %d dimensions, want %d", dims, melGridRank))
	}
	f := &features{emb: emb, embFrames: int(emb.t.dim(emb.in, 1)), mels: int(emb.t.dim(emb.in, 2)), embValues: emb.outputs()}
	if f.embFrames < 1 || f.mels < 1 || f.embValues < 1 {
		emb.release()
		return nil, emb.shape(fmt.Sprintf("embedding model reads %d frames of %d bands into %d values", f.embFrames, f.mels, f.embValues))
	}
	if f.mel, err = newStage(t, melPath, []int32{1, melSamples}); err != nil {
		emb.release()
		return nil, err
	}
	if err := f.mel.expect(melSamples); err != nil {
		f.close()
		return nil, err
	}
	values := f.mel.outputs()
	if values == 0 || values%f.mels != 0 {
		f.close()
		return nil, f.mel.shape(fmt.Sprintf("mel spectrogram output of %d values is not whole %d-band frames", values, f.mels))
	}
	f.embStep = values / f.mels
	f.maxMels = max(f.embFrames, maxSeconds*sampleRate/chunk*f.embStep)
	f.audio, f.pendingAudio = make([]float32, maxSeconds*sampleRate), autofill*sampleRate
	f.frames = make([]float32, f.maxMels*f.mels)
	return f, nil
}

// Feeds samples, yielding each embedding window they complete
func (f *features) process(samples []int16, yield func([]float32) error) error {
	if !f.mel.open() || !f.emb.open() {
		return nil
	}
	values := make([]float32, len(samples))
	for i, v := range samples {
		values[i] = float32(v)
	}
	shift(f.audio, values)
	f.pendingAudio = min(len(f.audio), f.pendingAudio+len(samples))
	for f.pendingAudio >= melSamples {
		start := len(f.audio) - f.pendingAudio
		f.pendingAudio = max(0, f.pendingAudio-chunk)
		frames, err := f.mel.run(f.audio[start : start+melSamples])
		if err != nil {
			return err
		}
		if len(frames)%f.mels != 0 {
			return f.mel.shape(fmt.Sprintf("mel spectrogram output of %d values is not whole %d-band frames", len(frames), f.mels))
		}
		for i, v := range frames {
			frames[i] = v/10 + 2
		}
		shift(f.frames, frames)
		f.pendingMels = min(f.maxMels, f.pendingMels+len(frames)/f.mels)
		for f.pendingMels >= f.embFrames {
			start := f.maxMels - f.pendingMels
			f.pendingMels = max(0, f.pendingMels-f.embStep)
			embedding, err := f.emb.run(f.frames[start*f.mels : (start+f.embFrames)*f.mels])
			if err != nil {
				return err
			}
			if len(embedding)%f.embValues != 0 {
				return f.emb.shape(fmt.Sprintf("embedding output of %d values is not whole %d-value windows", len(embedding), f.embValues))
			}
			if err := yield(embedding); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *features) reset() {
	clear(f.audio)
	f.pendingAudio = autofill * sampleRate
	clear(f.frames)
	f.pendingMels = 0
}

func (f *features) close() {
	f.mel.release()
	f.emb.release()
}

// classifier scores one wake phrase over the latest embedding windows
type classifier struct {
	stage      *stage
	windows    int
	values     int
	embeddings []float32
	pending    int
}

// newClassifier loads a wake model that reads embedding windows with the given number of values each.
func newClassifier(t *tflite, path string, values int) (*classifier, error) {
	s, err := newStage(t, path, nil)
	if err != nil {
		return nil, err
	}
	dims := s.t.numDims(s.in)
	if dims < 2 {
		s.release()
		return nil, s.shape(fmt.Sprintf("classifier input has %d dimensions, want at least 2", dims))
	}
	windows := int(s.t.dim(s.in, 1))
	if windows < 1 {
		s.release()
		return nil, s.shape(fmt.Sprintf("classifier input takes %d embedding windows", windows))
	}
	if err := s.expect(windows * values); err != nil {
		s.release()
		return nil, err
	}
	most := max(maxSeconds*sampleRate/chunk, windows)
	return &classifier{stage: s, windows: windows, values: values, embeddings: make([]float32, most*values)}, nil
}

// process feeds embedding windows and yields the score for each full window run
func (c *classifier) process(embedding []float32, yield func(float32)) error {
	if !c.stage.open() {
		return nil
	}
	rows := len(c.embeddings) / c.values
	shift(c.embeddings, embedding)
	c.pending = min(rows, c.pending+len(embedding)/c.values)
	for c.pending >= c.windows {
		start := rows - c.pending
		c.pending = max(0, c.pending-1)
		scores, err := c.stage.run(c.embeddings[start*c.values : (start+c.windows)*c.values])
		if err != nil {
			return err
		}
		if len(scores) != 1 {
			return c.stage.shape(fmt.Sprintf("classifier output has %d values, want 1", len(scores)))
		}
		yield(scores[0])
	}
	return nil
}

func (c *classifier) reset() {
	clear(c.embeddings)
	c.pending = 0
}

func (c *classifier) close() { c.stage.release() }

// stem returns a model file's name without its extension. A bundled model is offered under this name.
func stem(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}
