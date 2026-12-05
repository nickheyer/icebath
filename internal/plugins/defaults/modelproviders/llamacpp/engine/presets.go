package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/gguf"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Keys of the presets the launch flags of the policy become
var flagKeys = map[string]string{"-c": "ctx-size", "-b": "batch-size", "-ub": "ubatch-size", "-ctk": "cache-type-k", "-ctv": "cache-type-v",
	"-fa": "flash-attn", "-ot": "override-tensor", "--spec-type": "spec-type", "--spec-draft-n-max": "spec-draft-n-max"}

// Marker of the comment each model's decision is kept in, which a reading of the presets takes back
const decisionMarker = "# icebath-decision: "

// Bytes the draft model's own cache and buffers take beside the model
const draftContext = int64(512) << 20

// Bytes of a prompt cache Windows' shared memory may keep beside a model, at the most and at the least worth keeping
const (
	promptCacheMax = int64(8) << 30
	promptCacheMin = int64(512) << 20
)

// What the server is told of one model: the window it gets, whether its weights spill to the computer's memory, the layers on the graphics,
// or why it is refused. And the keys of its section in order
type Preset struct {
	ID      string `json:"model_id"`
	Window  int    `json:"window"`
	Spilled bool   `json:"spilled"`
	// Layers on the graphics and in all, 0 in all for a model whose every layer is on them
	Layers  int    `json:"gpu_layers,omitempty"`
	Of      int    `json:"layers,omitempty"`
	Refusal string `json:"refusal,omitempty"`
	// Why the window is what it is
	Reason string   `json:"reason,omitempty"`
	Keys   []string `json:"-"`
	Values []string `json:"-"`
}

// Sets a key, keeping its first place
func (p *Preset) set(key, value string) {
	if i := slices.Index(p.Keys, key); i >= 0 {
		p.Values[i] = value
		return
	}
	p.Keys, p.Values = append(p.Keys, key), append(p.Values, value)
}

// Sets a key only where it is not set
func (p *Preset) fill(key, value string) {
	if !slices.Contains(p.Keys, key) {
		p.set(key, value)
	}
}

// What a key is set to, empty when it is not set
func (p *Preset) Value(key string) string {
	if i := slices.Index(p.Keys, key); i >= 0 {
		return p.Values[i]
	}
	return ""
}

// The flags of the policy that are its keys, every other flag left out
func (p *Preset) flags(args []string) {
	for i := 0; i < len(args); i++ {
		key, ok := flagKeys[args[i]]
		if !ok || i+1 >= len(args) {
			continue
		}
		p.set(key, args[i+1])
		i++
	}
}

// Window a model was given to grow to, by id, from the file every icebath of the settings folder shares
func (e *Engine) windows() map[string]int {
	out := map[string]int{}
	if data, err := os.ReadFile(filepath.Join(e.Dir(), "windows.json")); err == nil {
		_ = json.Unmarshal(data, &out)
	}
	return out
}

// Keeps the window a model grew to, or forgets it with 0
func (e *Engine) setWindow(model string, window int) {
	all := e.windows()
	if window <= 0 {
		if _, had := all[model]; !had {
			return
		}
		delete(all, model)
	} else {
		all[model] = window
	}
	if data, err := json.MarshalIndent(all, "", "  "); err == nil {
		if err := fsx.Write(filepath.Join(e.Dir(), "windows.json"), data, 0o644); err != nil {
			log.Warn().Err(err).Msg("The window a local model grew to could not be kept")
		}
	}
}

// Window a model is asked to launch with: the settings' for every model, otherwise the one it grew to, otherwise none, which leaves it to
// the policy
func (e *Engine) asked(model string) int {
	if window := e.config.GetInt(llamacppconfig.Context); window > 0 {
		return window
	}
	return e.windows()[model]
}

// preset returns what the server is told of one model on the budget: its plan at the window it fits or is asked for, narrowed to what the
// graphics have free beside other programs now, with its projector and draft model, its sampling defaults, and on the CPU's engine no
// layers on the graphics. A model whose architecture the build in use refused is refused until the engine is updated.
func (e *Engine) preset(model Model, b Budget, live *Budget, residents, build int, backend string) (*Preset, error) {
	header, profile, err := e.read(model.Path)
	if err != nil {
		return nil, err
	}
	if model.Needs != "" {
		return &Preset{ID: model.ID, Refusal: needsText(model)}, nil
	}
	profile = Loaded(profile, b)
	own := e.drafting(model, header)
	drafts, fixed := own.drafts, own.fixed
	saving := e.battery() == llamacppconfig.BatterySaving
	asked := e.asked(model.ID)
	if saving {
		asked = 0
	}
	plan := PlanLaunch(profile, b, drafts, fixed, asked)
	if live != nil {
		plan = FitFree(plan, profile, *live, drafts, fixed)
	}
	if plan.Refusal != nil {
		return &Preset{ID: model.ID, Refusal: plan.Refusal.Message}, nil
	}
	decision := plan.Decision
	if saving && decision.Window > Floor {
		narrowed := *decision
		narrowed.Window = max(min(Floor, profile.Trained), Floor/2)
		narrowed.Reason = fmt.Sprintf("the floor of %dK, as the computer runs on battery", narrowed.Window/1024)
		decision = &narrowed
	}
	draft, hasDraft := e.companionDraft(model, build)
	beside := ""
	if hasDraft && !decision.Spilled() {
		lean := profile
		lean.Scale = 1.0
		extra := draft.size + profile.RecurrentState*int64(DraftDepth+1) + draftContext
		candidate := PlanLaunch(lean, b, false, fixed+extra, asked)
		if live != nil {
			candidate = FitFree(candidate, lean, *live, false, fixed+extra)
		}
		if d := candidate.Decision; d != nil && !d.Spilled() && d.Window >= min(decision.Window, max(profile.Trained/2, Floor)) {
			plan, decision, drafts, beside = candidate, d, false, draft.path
		}
	}
	out := &Preset{ID: model.ID, Window: decision.Window, Spilled: decision.Spilled(), Reason: decision.Reason, Of: len(profile.Layers)}
	out.flags(launchArgs(profile, decision, drafts, own.kind, DraftDepth, b.Shared, plan.Prefill))
	out.set("model", model.Path)
	out.Layers = len(profile.Layers)
	switch {
	case backend == "cpu":
		out.set("n-gpu-layers", "0")
		out.Layers = 0
	case decision.Spilled() && !b.Shared && !profile.MoE && len(spillBlocks(plan.Profile, decision.Spill)) == 0:
		out.Layers = gpuLayers(plan.Profile, decision, b, plan.Overhead)
		out.set("n-gpu-layers", strconv.Itoa(out.Layers))
	}
	if live != nil && live.Commit != nil {
		need := Footprint(plan.Profile, decision.Window, true, plan.Overhead)
		n := int64(max(1, residents))
		cache := min(promptCacheMax, max(0, *live.Commit-n*int64(float64(need)/(1-sharedHeadroom)))/n)
		if cache < promptCacheMin {
			cache = 0
		}
		out.set("cache-ram", strconv.FormatInt(cache>>20, 10))
	}
	if profile.Lazy != 0 {
		out.set("lazy-mode", "on")
	}
	if drafts {
		out.set("backend-sampling", "on")
		out.set("spec-draft-backend-sampling", "on")
	}
	for _, s := range header.Sampling() {
		out.fill(s.Key, s.Value)
	}
	for _, s := range e.Downloads()[model.ID].Sampling {
		out.fill(s.Key, s.Value)
	}
	if model.Projector != "" {
		out.set("mmproj", model.Projector)
	}
	switch {
	case beside != "":
		out.set("model-draft", beside)
		if draft.kind != "" {
			out.set("spec-type", draft.kind)
		}
		out.set("spec-draft-n-max", strconv.Itoa(DraftDepth))
		out.set("parallel", "1")
	case hasDraft && decision.Spilled() && e.draftFits(draft.profile, plan, decision, b):
		out.set("model-draft", draft.path)
		if draft.kind != "" {
			out.set("spec-type", draft.kind)
		}
		out.set("spec-draft-n-max", strconv.Itoa(DraftDepth))
	}
	return out, nil
}

// needsText says that a model's architecture needs a newer engine build, with the update path.
func needsText(model Model) string {
	return fmt.Sprintf("%s needs llama.cpp %s or newer for its %s architecture. Update the engine in Programs.", model.ID, model.Needs,
		model.Facts.Architecture)
}

// Layers of a dense model whose weights spill that the graphics hold beside its cache and the runtime: what is left of the graphics'
// memory over the bytes of one layer's weights
func gpuLayers(p Profile, d *Decision, b Budget, overhead int64) int {
	layers := len(p.Layers)
	if layers == 0 {
		return 0
	}
	per := max(1, (p.Weights-p.Embedding)/int64(layers))
	room := b.Usable - ContextBytes(p, d.Window, true) - overhead
	return int(max(0, min(int64(layers), room/per)))
}

// draftFits reports whether a draft model fits beside the model without shrinking its window or moving its buffers off the graphics.
func (e *Engine) draftFits(draft Profile, plan Plan, d *Decision, b Budget) bool {
	need := Footprint(draft, d.Window, false, Overhead+logits(draft.Vocab, false, false))
	return Footprint(plan.Profile, d.Window, true, plan.Overhead)+need <= b.Usable+b.RAM &&
		ContextBytes(plan.Profile, d.Window, true)+plan.Overhead+need <= b.Usable
}

// ownDrafting is whether a model drafts tokens with heads of its own and the speculative decoding type that runs them, and the bytes the
// runtime and its projector take beside it.
type ownDrafting struct {
	drafts bool
	kind   string
	fixed  int64
}

// drafting returns whether a model drafts tokens with heads of its own, as its header states layers that predict past the next token and
// the engine in use lists draft-mtp, and the bytes the runtime and its projector on disk take beside it.
func (e *Engine) drafting(model Model, header *gguf.Header) ownDrafting {
	out := ownDrafting{fixed: Overhead}
	if info, err := os.Stat(model.Projector); model.Projector != "" && err == nil {
		out.fixed += info.Size()
	}
	if header != nil && header.NextN() > 0 && e.specs()["draft-mtp"] {
		out.drafts, out.kind = true, "draft-mtp"
	}
	return out
}

// companion is a draft model kept beside a model: its path, the speculative decoding type that runs it, its bytes and its profile.
type companion struct {
	path, kind string
	size       int64
	profile    Profile
}

// companionDraft returns the draft model kept beside a model when the build in use runs its architecture. Its speculative decoding type is
// the one the build lists under the draft's own architecture, otherwise draft-mtp for a file of heads that predict past the next token,
// otherwise the engine's plain draft.
func (e *Engine) companionDraft(model Model, build int) (companion, bool) {
	if model.Draft == "" {
		return companion{}, false
	}
	header, profile, err := e.read(model.Draft)
	info, statErr := os.Stat(model.Draft)
	if err != nil || statErr != nil || e.Architectures()[header.Architecture()].Needs(build) != "" {
		return companion{}, false
	}
	c := companion{path: model.Draft, size: info.Size(), profile: profile}
	specs := e.specs()
	switch arch := strings.ToLower(header.Architecture()); {
	case arch != "" && specs["draft-"+arch]:
		c.kind = "draft-" + arch
	case header.NextN() > 0 && specs["draft-mtp"]:
		c.kind = "draft-mtp"
	}
	return c, true
}

// Plan of a model on the budget at the window asked for, its profile as loaded. false for one whose header does not read
func (e *Engine) launch(model Model, b Budget, asked int) (Plan, bool) {
	header, profile, err := e.read(model.Path)
	if err != nil {
		return Plan{}, false
	}
	own := e.drafting(model, header)
	return PlanLaunch(Loaded(profile, b), b, own.drafts, own.fixed, asked), true
}

// Bytes a model holds at the window its plan gives it, false for one whose header does not read or that is refused
func (e *Engine) footprint(model Model, b Budget) (int64, bool) {
	plan, ok := e.launch(model, b, e.asked(model.ID))
	if !ok || plan.Decision == nil {
		return 0, false
	}
	return Footprint(plan.Profile, plan.Decision.Window, true, plan.Overhead), true
}

// Bytes a model holds at a window, its weights, cache and runtime; 0 for one whose header does not read
func (e *Engine) Held(model Model, b Budget, window int) int64 {
	plan, ok := e.launch(model, b, window)
	if !ok {
		return 0
	}
	if plan.Decision != nil {
		window = plan.Decision.Window
	}
	return Footprint(plan.Profile, window, true, plan.Overhead)
}

// Window a model can grow to on the budget: the one Context size sets where it is set, the floor's on battery when saving power, otherwise
// the largest rung of its ladder the computer holds; 0 for one whose header does not read or that is refused
func (e *Engine) Reach(model Model, b Budget) int {
	asked := e.config.GetInt(llamacppconfig.Context)
	plan, ok := e.launch(model, b, asked)
	if !ok || plan.Decision == nil {
		return 0
	}
	switch {
	case asked > 0:
		return plan.Decision.Window
	case e.battery() == llamacppconfig.BatterySaving:
		return min(plan.Decision.Window, max(min(Floor, plan.Profile.Trained), Floor/2))
	}
	reach := plan.Decision.Window
	rungs := Ladder(plan.Profile.Trained)
	for i := len(rungs) - 1; i >= 0 && rungs[i] > reach; i-- {
		if grown, ok := e.launch(model, b, rungs[i]); ok && grown.Decision != nil && grown.Decision.Window >= rungs[i] {
			return grown.Decision.Window
		}
	}
	return reach
}

// Models the server may hold at once: the settings' most, fewer while the largest model would not fit that many times on the graphics
func (e *Engine) admitted(build int) int {
	most := max(1, e.config.GetInt(llamacppconfig.ModelsMax))
	b := e.Budget(true)
	if most <= 1 || b.Usable <= 0 {
		return most
	}
	var largest int64
	for _, model := range e.Models() {
		if model.Problem != "" {
			continue
		}
		if need, ok := e.footprint(model, b); ok {
			largest = max(largest, need)
		}
	}
	if largest <= 0 {
		return most
	}
	return int(max(1, min(int64(most), b.Usable/largest)))
}

// Path of the presets the server is started with
func (e *Engine) PresetsPath() string {
	return filepath.Join(e.Dir(), "presets.ini")
}

// Decisions for every model of the folder on the capacity of this computer, narrowed to the memory free now
func (e *Engine) plan(residents, build int, backend string) []*Preset {
	capacity := e.Budget(true)
	live := e.launchBudget(capacity, 0)
	var out []*Preset
	for _, model := range e.Models() {
		if model.Problem != "" {
			continue
		}
		p, err := e.preset(model, capacity, &live, residents, build, backend)
		if err != nil {
			log.Warn().Str("model", model.ID).Err(err).Msg("A local model was left out of the presets")
			continue
		}
		out = append(out, p)
	}
	return out
}

// Text of the presets: the decision of each model in a comment, a section for each model that is not refused
func render(presets []*Preset) string {
	var b strings.Builder
	for _, p := range presets {
		decision, _ := json.Marshal(p)
		b.WriteString(decisionMarker + string(decision) + "\n")
		if p.Refusal != "" {
			b.WriteString("\n")
			continue
		}
		b.WriteString("[" + p.ID + "]\n")
		for i, key := range p.Keys {
			b.WriteString(key + " = " + p.Values[i] + "\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// Writes the presets of every model of the folder, owner-only. The path
func (e *Engine) writePresets(build, residents int, backend string) (string, error) {
	presets := e.plan(residents, build, backend)
	path := e.PresetsPath()
	if err := fsx.Write(path, []byte(render(presets)), 0o600); err != nil {
		return "", fmt.Errorf("The presets of the local models could not be written to %s: %w", path, err)
	}
	for _, p := range presets {
		if p.Refusal != "" {
			log.Warn().Str("model", p.ID).Msg(p.Refusal)
		}
	}
	return path, nil
}

// What the running server was told of each model, read back from the presets, by model id
func (e *Engine) Decisions() map[string]Preset {
	out := map[string]Preset{}
	data, err := os.ReadFile(e.PresetsPath())
	if err != nil {
		return out
	}
	var current *Preset
	for _, line := range splitLines(string(data)) {
		switch {
		case strings.HasPrefix(line, decisionMarker):
			var p Preset
			if json.Unmarshal([]byte(strings.TrimPrefix(line, decisionMarker)), &p) == nil {
				out[p.ID] = p
			}
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			if p, ok := out[strings.Trim(line, "[]")]; ok {
				current = &p
			} else {
				current = &Preset{ID: strings.Trim(line, "[]")}
			}
		case current != nil && strings.Contains(line, " = "):
			key, value, _ := strings.Cut(line, " = ")
			current.set(key, value)
			out[current.ID] = *current
		}
	}
	return out
}

// Plans the windows again against the memory free now while no model is loaded, and has the server read them when they changed
func (e *Engine) refit(ctx context.Context, r Record) bool {
	listed, err := e.Listed(ctx, r)
	if err != nil {
		return false
	}
	for _, m := range listed {
		if resident[m.Status] || m.Status == "loading" {
			return false
		}
	}
	text := render(e.plan(r.Max, buildOf(r.Version), r.Backend))
	if current, err := os.ReadFile(e.PresetsPath()); err == nil && string(current) == text {
		return false
	}
	if err := fsx.Write(e.PresetsPath(), []byte(text), 0o600); err != nil {
		log.Warn().Err(err).Msg("The presets of the local models could not be written")
		return false
	}
	if err := e.reload(ctx, r); err != nil {
		log.Warn().Err(err).Msg("The local model server did not read its presets again")
		return false
	}
	return true
}

// Grows the window of the model before a request that fills the one it has: the next rung where the computer holds it, the server told and
// the model loaded again at it. Nothing for a session that fits, a model at its trained window, or a computer on battery that saves power
func (e *Engine) grow(ctx context.Context, r Record, model Model, tokens int, tell func(string)) error {
	if tokens <= 0 || e.config.GetInt(llamacppconfig.Context) > 0 || e.battery() != llamacppconfig.BatteryFull {
		return nil
	}
	decision, ok := e.Decisions()[model.ID]
	if !ok || decision.Window == 0 {
		return nil
	}
	if float64(tokens) < float64(decision.Window)*growAt {
		return nil
	}
	_, profile, err := e.read(model.Path)
	if err != nil {
		return nil
	}
	capacity := e.Budget(true)
	idle, _ := e.Idle(ctx, r, model.ID)
	speed := e.metric(ctx, r, model.ID, "llamacpp:predicted_tokens_seconds")
	e.noteSpeed(model.ID, speed)
	growth := DecideGrowth(Loaded(profile, capacity), capacity, decision.Window, tokens, speed, idle, true)
	if !growth.Grow {
		return nil
	}
	e.setWindow(model.ID, growth.Next)
	text := render(e.plan(r.Max, buildOf(r.Version), r.Backend))
	if err := fsx.Write(e.PresetsPath(), []byte(text), 0o600); err != nil {
		return err
	}
	granted, ok := e.Decisions()[model.ID]
	if !ok || granted.Window < growth.Next {
		e.setWindow(model.ID, decision.Window)
		return nil
	}
	tell(fmt.Sprintf("Giving %s a larger window, %dK, and loading it again.", model.ID, growth.Next/1024))
	log.Info().Str("model", model.ID).Msg("The window of a local model grows " + growth.Reason)
	return e.reload(ctx, r)
}

// How long ago a time was, the longest there is for none
func since(at time.Time) time.Duration {
	if at.IsZero() {
		return time.Duration(1<<63 - 1)
	}
	return time.Since(at)
}
