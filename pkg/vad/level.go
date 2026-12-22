package vad

import (
	"encoding/binary"
	"math"
)

// RMS returns the root mean square level of a block, 0 for an empty block.
func RMS(frame []int16) float64 {
	if len(frame) == 0 {
		return 0
	}
	sum := 0.0
	for _, v := range frame {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum / float64(len(frame)))
}

// Peak returns the largest absolute sample value of a block.
func Peak(frame []int16) int {
	peak := 0
	for _, v := range frame {
		peak = max(peak, abs(int(v)))
	}
	return peak
}

// abs returns the absolute value of v.
func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// Samples decodes 16-bit little-endian bytes into samples, ignoring a trailing odd byte.
func Samples(pcm []byte) []int16 {
	out := make([]int16, len(pcm)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(pcm[2*i:]))
	}
	return out
}

// Bytes encodes samples as 16-bit little-endian bytes.
func Bytes(samples []int16) []byte {
	out := make([]byte, 2*len(samples))
	for i, v := range samples {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(v))
	}
	return out
}
