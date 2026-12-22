package audio

import (
	"math"
	mrand "math/rand/v2"
	"time"
)

// toneRate is the sample rate of a tone function given a rate of 0 or less.
const toneRate = 16000

// Linspace returns n evenly spaced values from start to stop, including stop when end is true.
func Linspace(start, stop float64, n int, end bool) []float64 {
	out := make([]float64, max(n, 0))
	div := n
	if end {
		div = n - 1
	}
	if div <= 0 {
		if n > 0 {
			out[0] = start
		}
		return out
	}
	delta := stop - start
	step := delta / float64(div)
	for i := range out {
		if step == 0 && delta != 0 {
			out[i] = start + float64(i)/float64(div)*delta
		} else {
			out[i] = start + float64(i)*step
		}
	}
	if end {
		out[n-1] = stop
	}
	return out
}

// clamp keeps volume between 0 and 1 and resolves a rate of 0 or less to toneRate.
func clamp(volume float64, rate int) (float64, float64) {
	if rate <= 0 {
		rate = toneRate
	}
	return min(1, max(0, volume)), float64(rate)
}

// Beep synthesizes count sine tones of frequency, each duration seconds long with 10 ms fades, 60 ms apart, at volume (0 to 1) and
// rate samples per second.
func Beep(frequency, duration float64, count int, volume float64, rate int) []int16 {
	volume, r := clamp(volume, rate)
	n := int(r * duration)
	gap := make([]int16, int(r*0.06))
	var out []int16
	for i := range count {
		t := Linspace(0, duration, n, false)
		tone := make([]float64, len(t))
		for j, v := range t {
			tone[j] = math.Sin(2 * math.Pi * frequency * v)
		}
		fade := min(int(r*0.01), n/4)
		up, down := Linspace(0, 1, fade, true), Linspace(1, 0, fade, true)
		for j := range min(len(tone), len(up)) {
			tone[j] *= up[j]
		}
		tail := tone[len(tone)-fade:]
		for j := range min(len(tail), len(down)) {
			tail[j] *= down[j]
		}
		for _, v := range tone {
			out = append(out, int16(v*volume*32767))
		}
		if i < count-1 {
			out = append(out, gap...)
		}
	}
	return out
}

// Blip synthesizes a soft descending glide of 0.16 seconds from frequency, with a 20 ms attack and a fast decay, at half of volume.
func Blip(frequency, volume float64, rate int) []int16 {
	volume, r := clamp(volume, rate)
	duration := 0.16
	n := int(r * duration)
	t := Linspace(0, duration, n, false)
	glide := Linspace(1.0, 0.72, n, true)
	cumulative := 0.0
	tone := make([]float64, n)
	for i := range tone {
		cumulative += frequency * glide[i]
		phase := 2 * math.Pi * cumulative / r
		tone[i] = 0.8*math.Sin(phase) + 0.2*math.Sin(phase/2.0)
	}
	attack := int(0.02 * r)
	ramp := Linspace(0, 1, attack, true)
	volume *= 0.5
	out := make([]int16, n)
	for i := range out {
		env := 1.0
		if i < len(ramp) {
			env = ramp[i]
		}
		env *= math.Exp(-t[i] * 14.0)
		out[i] = int16(tone[i] * env * volume * 32767)
	}
	return out
}

// StartCue is the tone played when listening starts: 880 Hz once for 0.12 seconds.
func StartCue(volume float64, rate int) []int16 {
	return Beep(880, 0.12, 1, volume, rate)
}

// StopCue is the tone played when listening ends: 660 Hz twice for 0.12 seconds each.
func StopCue(volume float64, rate int) []int16 {
	return Beep(660, 0.12, 2, volume, rate)
}

// ThinkingCues returns the two glides played in turn while a reply is prepared: 392 Hz, then 329.6 Hz.
func ThinkingCues(volume float64, rate int) [][]int16 {
	return [][]int16{Blip(392.0, volume, rate), Blip(329.6, volume, rate)}
}

// ThinkingPause returns the pause before the next thinking glide: 800 ms plus up to 400 ms at random.
func ThinkingPause() time.Duration {
	return 800*time.Millisecond + mrand.N(400*time.Millisecond)
}
