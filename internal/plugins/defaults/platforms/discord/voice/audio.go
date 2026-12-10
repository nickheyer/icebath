package voice

import (
	"encoding/binary"
	"math"
	"sync"
)

// Upsampler converts 16-bit mono PCM at an arbitrary sample rate into 48 kHz stereo PCM incrementally.
type Upsampler struct {
	// Input-to-output sample step ratio.
	step float64
	// Fractional interpolation position and previous sample across Write calls.
	at   float64
	last int16
	any  bool
	// Leftover trailing byte when a Write call splits a 16-bit sample.
	half []byte
}

// NewUpsampler creates a linear upsampler from the given sample rate to 48 kHz.
func NewUpsampler(from int) *Upsampler {
	if from <= 0 {
		from = rate
	}
	return &Upsampler{step: float64(from) / rate}
}

// Write resamples a chunk of 16-bit mono PCM into 48 kHz stereo PCM via linear interpolation.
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

// Low-pass FIR filter parameters for 48 kHz to 16 kHz downsampling (63-tap windowed sinc, 7 kHz cutoff).
const (
	speechRate = 16000
	taps       = 63
	passes     = 7000.0
)

var (
	lowpassOnce sync.Once
	lowpass     [taps]float64
)

// weights returns normalized Hamming-windowed sinc filter coefficients for 48-to-16 kHz decimation.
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

// Speech downsamples 48 kHz stereo PCM to 16 kHz mono PCM for speech recognition.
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

// seconds returns the duration of 48 kHz stereo 16-bit PCM audio in seconds.
func seconds(pcm []byte) float64 {
	return float64(len(pcm)) / (rate * channels * 2)
}
