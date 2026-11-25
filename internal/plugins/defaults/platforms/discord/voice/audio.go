package voice

import (
	"encoding/binary"
	"math"
	"sync"
)

// Turns 16 bit mono sound at some rate into the 48 kHz stereo a call plays, a piece at a time: what one piece leaves over, half a
// sample or the place between two samples, the next piece goes on from
type Upsampler struct {
	// Samples of the sound for each one that goes out
	step float64
	// Where between the sample before and the next one the next that goes out lies, and the sample before
	at   float64
	last int16
	any  bool
	// The first byte of a sample cut in two by the end of a piece
	half []byte
}

// An upsampler for sound at the rate, 48 kHz when the rate is not told
func NewUpsampler(from int) *Upsampler {
	if from <= 0 {
		from = rate
	}
	return &Upsampler{step: float64(from) / rate}
}

// The next piece as 48 kHz stereo, each sample that goes out drawn on the line between the two it lies between
func (u *Upsampler) Write(pcm []byte) []byte {
	if len(u.half) > 0 {
		pcm = append(u.half, pcm...)
		u.half = nil
	}
	if len(pcm)%2 == 1 {
		u.half = []byte{pcm[len(pcm)-1]}
		pcm = pcm[:len(pcm)-1]
	}
	out := make([]byte, 0, int(float64(len(pcm)/2)/u.step+2)*channels*2)
	for i := 0; i+1 < len(pcm); i += 2 {
		next := int16(binary.LittleEndian.Uint16(pcm[i:]))
		if !u.any {
			u.last, u.any = next, true
		}
		for ; u.at < 1; u.at += u.step {
			sample := uint16(int16(math.Round(float64(u.last) + (float64(next)-float64(u.last))*u.at)))
			for range channels {
				out = binary.LittleEndian.AppendUint16(out, sample)
			}
		}
		u.at--
		u.last = next
	}
	return out
}

// How the low pass that goes before taking every third sample is made: 63 taps, passing what lies under 7 kHz
const (
	speechRate = 16000
	taps       = 63
	passes     = 7000.0
)

var (
	lowpassOnce sync.Once
	lowpass     [taps]float64
)

// The weights of the low pass, a windowed sinc that sums to one
func weights() *[taps]float64 {
	lowpassOnce.Do(func() {
		sum := 0.0
		for i := range lowpass {
			x := float64(i - taps/2)
			sinc := 2 * passes / rate
			if x != 0 {
				sinc = math.Sin(2*math.Pi*passes/rate*x) / (math.Pi * x)
			}
			lowpass[i] = sinc * (0.54 - 0.46*math.Cos(2*math.Pi*float64(i)/(taps-1)))
			sum += lowpass[i]
		}
		for i := range lowpass {
			lowpass[i] /= sum
		}
	})
	return &lowpass
}

// What a person said in a call as recognizers take it best: 16 kHz mono, the two sides of the 48 kHz stereo sound put together, what
// 16 kHz can't hold filtered out, and every third sample kept
func Speech(pcm []byte) []byte {
	frames := len(pcm) / (channels * 2)
	mono := make([]float64, frames)
	for i := range mono {
		left := int16(binary.LittleEndian.Uint16(pcm[i*4:]))
		right := int16(binary.LittleEndian.Uint16(pcm[i*4+2:]))
		mono[i] = (float64(left) + float64(right)) / 2
	}
	weight := weights()
	const every = rate / speechRate
	out := make([]byte, 0, (frames/every+1)*2)
	for at := 0; at < frames; at += every {
		sum := 0.0
		for tap, w := range weight {
			if i := at + tap - taps/2; i >= 0 && i < frames {
				sum += mono[i] * w
			}
		}
		out = binary.LittleEndian.AppendUint16(out, uint16(int16(min(max(math.Round(sum), -32768), 32767))))
	}
	return out
}

// How long 48 kHz stereo sound lasts
func seconds(pcm []byte) float64 {
	return float64(len(pcm)) / (rate * channels * 2)
}
