package engine

import (
	"fmt"
	"math"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/gguf"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// KV cache bytes per element for q8_0 and f16.
const (
	q8PerElem  = 34.0 / 32.0
	f16PerElem = 2.0
)

// Recurrent state bytes per layer per sequence, independent of context size.
const recurrentPerLayer = int64(4) << 20

// LayerKind classifies how a layer stores context state.
type LayerKind int

const (
	Full LayerKind = iota
	Sliding
	Recurrent
)

// Layer describes a single model layer's attention type and f16 KV bytes per token.
// Other stores the alternate attention size for hybrid models.
type Layer struct {
	Kind     LayerKind `json:"kind"`
	PerToken int64     `json:"per_token"`
	Other    int64     `json:"other,omitempty"`
}

// Profile stores the memory-sizing parameters extracted from a model's GGUF header.
type Profile struct {
	Name string `json:"name"`
	// Weights, Embedding, and Lazy are byte sizes for loaded weights, token embeddings, and on-demand tensors.
	Weights   int64 `json:"weights"`
	Embedding int64 `json:"embedding,omitempty"`
	Lazy      int64 `json:"lazy,omitempty"`
	// Trained is the model's native training context length.
	Trained int     `json:"trained,omitempty"`
	Layers  []Layer `json:"layers,omitempty"`
	// SlidingWindow is the lookback window in tokens. SlidingUnstated is true when the file specifies a window without indicating which layers use it.
	SlidingWindow   int  `json:"sliding_window,omitempty"`
	SlidingUnstated bool `json:"sliding_unstated,omitempty"`
	// SlidingPeriod is true when sliding layers follow a periodic pattern that server logs may refine.
	SlidingPeriod bool `json:"sliding_period,omitempty"`
	MoE           bool `json:"moe,omitempty"`
	// Decode is the fraction of weights read per token (1.0 for dense models, active expert ratio for MoE).
	Decode       float64 `json:"decode,omitempty"`
	Architecture string  `json:"architecture,omitempty"`
	Vocab        int64   `json:"vocab,omitempty"`
	// Scale multiplies KV cache size (for example, >1 for self-drafting models).
	Scale float64 `json:"scale,omitempty"`
	// FFN maps block index to feed-forward weight bytes.
	FFN map[int]int64 `json:"ffn,omitempty"`
	// ComputeRate is measured compute buffer bytes per microbatch token and context token. ComputeMeasured is false until a load records it.
	ComputeRate     int64 `json:"compute_rate,omitempty"`
	ComputeMeasured bool  `json:"compute_measured,omitempty"`
	// ComputePerToken is compute buffer bytes per context token at the launch posture. RecurrentState is the recurrent state size per sequence.
	ComputePerToken int64 `json:"-"`
	RecurrentState  int64 `json:"recurrent_state,omitempty"`
}

// attending returns the count of non-recurrent attention layers.
func (p Profile) attending() int {
	n := 0
	for _, l := range p.Layers {
		if l.Kind != Recurrent {
			n++
		}
	}
	return n
}

// slid returns a copy of p with the first count attending layers set to sliding attention and the rest full.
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

// sliding returns the count of sliding attention layers.
func (p Profile) sliding() int {
	n := 0
	for _, l := range p.Layers {
		if l.Kind == Sliding {
			n++
		}
	}
	return n
}

// Budget describes available GPU and system memory for model sizing.
type Budget struct {
	// Usable GPU memory, total GPU memory, and available system RAM in bytes.
	Usable, Device, RAM int64
	// Shared is true when the GPU shares system RAM.
	Shared bool
	// Primary GPU description, or empty for CPU-only.
	GPU string
	// Lazy is true when the active engine supports on-demand tensor loading.
	Lazy bool
	// Remaining Windows commit charge in bytes, or nil on other platforms.
	Commit *int64
}

// Loaded adjusts p for systems where the engine loads lazy tensors upfront instead of on demand.
func Loaded(p Profile, b Budget) Profile {
	if p.Lazy != 0 && !b.Lazy {
		p.Weights += p.Lazy
		p.Lazy = 0
	}
	return p
}

// ProfileOf builds a memory-sizing Profile from a GGUF header.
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

// expandPeriod builds a per-layer sliding-attention mask with one full attention layer at the end of each period.
func expandPeriod(period, layers int64) []int64 {
	out := make([]int64, max(0, layers))
	for i := range out {
		if int64(i)%period < period-1 {
			out[i] = 1
		}
	}
	return out
}

// Scaled scales weight, embedding, lazy, and FFN byte counts proportionally to a different quantization size.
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

// KVFactor returns the KV cache byte ratio relative to f16 (q8_0 with flash attention, f16 otherwise).
func KVFactor(flash bool) float64 {
	if flash {
		return q8PerElem / f16PerElem
	}
	return 1.0
}

// ContextBytes returns KV cache, recurrent state, and compute buffer bytes for the given context window.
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

// Refusal reports that a model cannot fit in total GPU and system memory even at the minimum context window.
type Refusal struct {
	Needed, Available int64
	Message           string
}

// Footprint returns total bytes required by the model at window, including weights, context, and runtime overhead.
func Footprint(p Profile, window int, flash bool, overhead int64) int64 {
	return p.Weights + ContextBytes(p, window, flash) + max(0, overhead)
}

// Physics checks whether p fits in total GPU and system memory at floor; returns nil if it fits.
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
	return &Refusal{Needed: needed, Available: available, Message: fmt.Sprintf("%s requires about %s at a %dK context window, and about %s is "+
		"available. Try a smaller model or quantization.", p.Name, Size(needed), window/1024, Size(available))}
}

// Size formats byte counts into human-readable units.
func Size(n int64) string {
	return strs.Size(float64(max(n, 0)))
}
