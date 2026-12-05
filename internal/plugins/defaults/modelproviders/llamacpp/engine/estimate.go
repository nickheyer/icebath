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

// Bytes of state each recurrent layer keeps for one sequence, whatever the window
const recurrentPerLayer = int64(4) << 20

// How a layer attends: to the whole window, to a sliding part of it, or through a state of its own
type LayerKind int

const (
	Full LayerKind = iota
	Sliding
	Recurrent
)

// Layer is one layer of a model: how it attends and the f16 key and value bytes it keeps for each token. Other is the bytes for each token
// the layer keeps as the other kind of attention, sliding for a full layer and full for a sliding one, for a model with a sliding window.
type Layer struct {
	Kind     LayerKind `json:"kind"`
	PerToken int64     `json:"per_token"`
	Other    int64     `json:"other,omitempty"`
}

// Profile is what the context policy needs to know of one model.
type Profile struct {
	Name string `json:"name"`
	// Weights, Embedding and Lazy are the bytes of its weights, of its token embedding table, and of those it reads on demand where the
	// computer lets it.
	Weights   int64 `json:"weights"`
	Embedding int64 `json:"embedding,omitempty"`
	Lazy      int64 `json:"lazy,omitempty"`
	// Trained is the window it was trained for.
	Trained int     `json:"trained,omitempty"`
	Layers  []Layer `json:"layers,omitempty"`
	// SlidingWindow is the tokens a sliding layer looks back over. SlidingUnstated reports that the file states a sliding window but not
	// which layers keep it, so the layers count as full attention until a server's log shows the split.
	SlidingWindow   int  `json:"sliding_window,omitempty"`
	SlidingUnstated bool `json:"sliding_unstated,omitempty"`
	// SlidingPeriod reports that the file gives the sliding layers as a period, laid out as llama.cpp lays out most architectures, which a
	// server's log can correct.
	SlidingPeriod bool `json:"sliding_period,omitempty"`
	MoE           bool `json:"moe,omitempty"`
	// Decode is the share of its weights each token reads: all of them, or for a mixture of experts the experts it uses.
	Decode       float64 `json:"decode,omitempty"`
	Architecture string  `json:"architecture,omitempty"`
	Vocab        int64   `json:"vocab,omitempty"`
	// Scale is the factor over the cache it keeps, raised for a model that drafts tokens of its own.
	Scale float64 `json:"scale,omitempty"`
	// FFN has the bytes of the feed forward weights of each block.
	FFN map[int]int64 `json:"ffn,omitempty"`
	// ComputeRate is the compute buffer bytes for each token of a microbatch and each token of the window, as loads of its architecture
	// measured it. ComputeMeasured is false while no load measured it, and the estimate leaves the window's compute buffers out.
	ComputeRate     int64 `json:"compute_rate,omitempty"`
	ComputeMeasured bool  `json:"compute_measured,omitempty"`
	// ComputePerToken is the compute buffer bytes for each window token at the launch posture, and RecurrentState the recurrent state of
	// one sequence.
	ComputePerToken int64 `json:"-"`
	RecurrentState  int64 `json:"recurrent_state,omitempty"`
}

// attending returns the layers of the profile that attend, to the whole window or to a sliding part of it.
func (p Profile) attending() int {
	n := 0
	for _, l := range p.Layers {
		if l.Kind != Recurrent {
			n++
		}
	}
	return n
}

// slid returns the profile with its first attending layers sliding, as many as the count, and the rest full attention. A layer without
// a sliding size stays full.
func (p Profile) slid(count int) Profile {
	layers := make([]Layer, len(p.Layers))
	seen := 0
	for i, l := range p.Layers {
		if l.Kind == Recurrent {
			layers[i] = l
			continue
		}
		full, sliding := l.PerToken, l.Other
		if l.Kind == Sliding {
			full, sliding = l.Other, l.PerToken
		}
		layers[i] = Layer{Kind: Full, PerToken: full, Other: sliding}
		if seen < count && sliding > 0 {
			layers[i] = Layer{Kind: Sliding, PerToken: sliding, Other: full}
		}
		seen++
	}
	p.Layers = layers
	return p
}

// sliding returns the count of the profile's sliding layers.
func (p Profile) sliding() int {
	n := 0
	for _, l := range p.Layers {
		if l.Kind == Sliding {
			n++
		}
	}
	return n
}

// What one computer has to hold models in
type Budget struct {
	// Bytes of the graphics' memory a model may plan with, all of the device, and of the computer's memory besides
	Usable, Device, RAM int64
	// The graphics work in the computer's memory, which Usable already is
	Shared bool
	// Graphics processor it plans for, empty for none
	GPU string
	// Lazy reports that the engine in use reads the lazy tensor on demand rather than loading it.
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

// ProfileOf returns the profile of a model from its header: its layers by the sliding window pattern or period the file gives, otherwise
// all of them full attention, marked as unstated when the file gives a sliding window, so what a server's log shows of the architecture can
// set them.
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
	pattern := h.SlidingWindowPattern()
	periodic := pattern == nil && h.SlidingWindowPeriod() > 0
	if periodic {
		pattern = expandPeriod(h.SlidingWindowPeriod(), h.Layers())
	}
	window := h.SlidingWindow()
	hasPattern := pattern != nil && window > 0 && len(pattern) == len(heads)
	layers := make([]Layer, 0, len(heads))
	for i, n := range heads {
		if n == 0 {
			layers = append(layers, Layer{Kind: Recurrent})
			continue
		}
		full := int64(math.RoundToEven(float64(n) * float64(dk+dv) * f16PerElem))
		sliding := int64(math.RoundToEven(float64(n) * float64(dkSliding+dvSliding) * f16PerElem))
		layer := Layer{Kind: Full, PerToken: full}
		if window > 0 {
			layer.Other = sliding
		}
		if hasPattern && pattern[i] != 0 {
			layer = Layer{Kind: Sliding, PerToken: sliding, Other: full}
		}
		layers = append(layers, layer)
	}
	ffn := make(map[int]int64, len(h.FFN))
	for block, n := range h.FFN {
		ffn[block] = n
	}
	lazy := h.LazyBytes()
	decode := 1.0
	if experts, used := h.Experts(), h.ExpertsUsed(); experts > 0 && used > 0 && h.TensorBytes > 0 && h.ExpertBytes > 0 {
		read := float64(h.TensorBytes-h.ExpertBytes) + float64(h.ExpertBytes)*float64(min(used, experts))/float64(experts)
		decode = read / float64(h.TensorBytes)
	}
	return Profile{Name: gguf.ModelOf(h.Path), Weights: h.TensorBytes - lazy, Embedding: h.EmbeddingBytes, Lazy: lazy, Trained: int(h.Trained()),
		Layers: layers, SlidingWindow: int(window), SlidingUnstated: window > 0 && !hasPattern, SlidingPeriod: periodic && hasPattern, MoE: h.Experts() > 0, Decode: decode,
		Architecture: h.Architecture(), Vocab: h.Vocab(), Scale: 1.0, FFN: ffn, RecurrentState: h.RecurrentStateBytes()}
}

// expandPeriod returns the sliding flags of each layer from a period with one full attention layer in each, last in the period as
// llama.cpp lays them out unless a server's log shows another split.
func expandPeriod(period, layers int64) []int64 {
	out := make([]int64, max(0, layers))
	for i := range out {
		if int64(i)%period < period-1 {
			out[i] = 1
		}
	}
	return out
}

// Scaled returns the profile of another build of the same network: its weights, embedding table, lazy tensor and feed forward bytes in
// proportion to the build's size.
func (p Profile) Scaled(size, from int64) Profile {
	if from <= 0 || size <= 0 || size == from {
		return p
	}
	ratio := float64(size) / float64(from)
	scale := func(n int64) int64 { return int64(float64(n) * ratio) }
	p.Weights, p.Embedding, p.Lazy = scale(p.Weights), scale(p.Embedding), scale(p.Lazy)
	ffn := make(map[int]int64, len(p.FFN))
	for block, n := range p.FFN {
		ffn[block] = scale(n)
	}
	p.FFN = ffn
	return p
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
