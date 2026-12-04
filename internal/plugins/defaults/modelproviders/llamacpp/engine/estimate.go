package engine

import (
	"fmt"
	"math"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/gguf"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Bytes of one element of the key and value cache, quantized to q8_0 and in f16
const (
	q8PerElem  = 34.0 / 32.0
	f16PerElem = 2.0
)

// Share of the layers that keep a sliding window, for architectures whose pattern is known without the file naming it
var swaShare = map[string]float64{"gemma3": 5.0 / 6.0, "gemma2": 1.0 / 2.0}

// Architectures whose loader opens each period of sliding window layers with the full attention one
var swaDenseFirst = map[string]bool{"cohere2moe": true, "modern-bert": true, "smallthinker": true, "laguna": true}

// Bytes of state each recurrent layer keeps for one sequence, whatever the window
const recurrentPerLayer = int64(4) << 20

// Bytes of compute buffer per token of a microbatch and per token of the window, for architectures that score the whole window at once
var windowCompute = map[string]int64{"qwen4exp": 46}

// How a layer attends: to the whole window, to a sliding part of it, or through a state of its own
type LayerKind int

const (
	Full LayerKind = iota
	Sliding
	Recurrent
)

// One layer of a model: how it attends and the f16 key and value bytes it keeps for each token
type Layer struct {
	Kind     LayerKind
	PerToken int64
}

// What the context policy needs to know of one model
type Profile struct {
	Name string
	// Bytes of its weights, of its token embedding table, and of those it reads on demand where the computer lets it
	Weights, Embedding, Lazy int64
	// Window it was trained for
	Trained int
	Layers  []Layer
	// Tokens a sliding layer looks back over
	SlidingWindow int
	MoE           bool
	Architecture  string
	Vocab         int64
	// Factor over the cache it keeps, raised for a model that drafts tokens of its own
	Scale float64
	// Bytes of the feed forward weights of each block
	FFN map[int]int64
	// Compute buffer bytes per window token at the launch posture, and the recurrent state of one sequence
	ComputePerToken, RecurrentState int64
}

// What one computer has to hold models in
type Budget struct {
	// Bytes of the graphics' memory a model may plan with, all of the device, and of the computer's memory besides
	Usable, Device, RAM int64
	// The graphics work in the computer's memory, which Usable already is
	Shared bool
	// Graphics processor it plans for, empty for none
	GPU string
	// The engine reads on demand the tensors a model marks so, rather than loading them
	Lazy bool
	// Bytes Windows lets the server commit now, nil off Windows' shared memory
	Commit *int64
}

// Profile of a model as the computer loads it: what it reads on demand counted as weights where the engine loads them up front
func Loaded(p Profile, b Budget) Profile {
	if p.Lazy != 0 && !b.Lazy {
		p.Weights += p.Lazy
		p.Lazy = 0
	}
	return p
}

// Profile of a model from its header: its layers by the sliding window pattern the file gives, otherwise the share known of its
// architecture, else all of them full attention
func ProfileOf(h *gguf.Header) Profile {
	heads := h.KVHeads()
	dk, dv := h.KeyLength(), h.ValueLength()
	dkSliding, dvSliding := h.KeyLengthSWA(), h.ValueLengthSWA()
	if dkSliding == 0 {
		dkSliding = dk
	}
	if dvSliding == 0 {
		dvSliding = dv
	}
	pattern, arch := h.SlidingWindowPattern(), h.Architecture()
	if pattern == nil && h.SlidingWindowPeriod() > 0 {
		pattern = expandPeriod(h.SlidingWindowPeriod(), h.Layers(), swaDenseFirst[arch])
	}
	window := h.SlidingWindow()
	hasPattern := pattern != nil && window > 0 && len(pattern) == len(heads)
	share := swaShare[arch]
	hasShare := !hasPattern && window > 0 && share > 0
	attending := 0
	for _, n := range heads {
		if n > 0 {
			attending++
		}
	}
	sliding := 0
	if hasShare {
		sliding = int(math.RoundToEven(float64(attending) * share))
	}
	layers := make([]Layer, 0, len(heads))
	seen := 0
	for i, n := range heads {
		if n == 0 {
			layers = append(layers, Layer{Kind: Recurrent})
			continue
		}
		slides := seen < sliding
		if hasPattern {
			slides = pattern[i] != 0
		}
		k, v, kind := dk, dv, Full
		if slides {
			k, v, kind = dkSliding, dvSliding, Sliding
		}
		layers = append(layers, Layer{Kind: kind, PerToken: int64(math.RoundToEven(float64(n) * float64(k+v) * f16PerElem))})
		seen++
	}
	ffn := make(map[int]int64, len(h.FFN))
	for block, n := range h.FFN {
		ffn[block] = n
	}
	lazy := h.LazyBytes()
	return Profile{Name: gguf.ModelOf(h.Path), Weights: h.TensorBytes - lazy, Embedding: h.EmbeddingBytes, Lazy: lazy, Trained: int(h.Trained()),
		Layers: layers, SlidingWindow: int(window), MoE: h.Experts() > 0, Architecture: arch, Vocab: h.Vocab(), Scale: 1.0, FFN: ffn,
		RecurrentState: h.RecurrentStateBytes()}
}

// Sliding flags of each layer from a period, one full attention layer to each, as llama.cpp lays them out
func expandPeriod(period, layers int64, denseFirst bool) []int64 {
	out := make([]int64, max(0, layers))
	for i := range out {
		at := int64(i) % period
		if denseFirst && at != 0 || !denseFirst && at < period-1 {
			out[i] = 1
		}
	}
	return out
}

// Factor of the cache's bytes over f16: q8_0 with flash attention, f16 without
func KVFactor(flash bool) float64 {
	if flash {
		return q8PerElem / f16PerElem
	}
	return 1.0
}

// Bytes that grow with the window: the cache of full and sliding layers, the state of recurrent ones, and the window's compute buffers
func ContextBytes(p Profile, window int, flash bool) int64 {
	factor, total := KVFactor(flash), 0.0
	for _, l := range p.Layers {
		switch l.Kind {
		case Recurrent:
			total += float64(recurrentPerLayer)
		case Sliding:
			total += float64(l.PerToken) * factor * float64(min(window, p.SlidingWindow))
		default:
			total += float64(l.PerToken) * factor * float64(window)
		}
	}
	return int64(total*p.Scale) + p.ComputePerToken*int64(window)
}

// The only true refusal: the model at the floor window holds more than the graphics' memory and the computer's together
type Refusal struct {
	Needed, Available int64
	Message           string
}

// Bytes the model holds at the window: its weights, what the window holds and the runtime's own
func Footprint(p Profile, window int, flash bool, overhead int64) int64 {
	return p.Weights + ContextBytes(p, window, flash) + max(0, overhead)
}

// Refusal when the model at the floor window holds more than the computer has, nil when it fits
func Physics(p Profile, b Budget, floor int, flash bool, overhead int64) *Refusal {
	window := floor
	if p.Trained != 0 {
		window = min(floor, p.Trained)
	}
	needed := Footprint(p, window, flash, overhead)
	available := b.Usable + b.RAM
	if needed <= available {
		return nil
	}
	return &Refusal{Needed: needed, Available: available, Message: fmt.Sprintf("%s needs about %s at a window of %dK, and this computer has "+
		"about %s for models. A smaller model, or a smaller build of this one, fits.", p.Name, Size(needed), window/1024, Size(available))}
}

// Bytes as a user reads them, in the largest unit that fits as every screen of icebath says them
func Size(n int64) string {
	return strs.Size(float64(max(n, 0)))
}
