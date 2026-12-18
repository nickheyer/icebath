// Package service runs local faster-whisper speech recognition in a managed Python worker.
package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/fasterwhisper/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// script is the Python worker that loads a WhisperModel and processes JSON transcription requests.
const script = `import json, sys
def reply(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()
def describe(exc):
    try:
        from huggingface_hub.errors import LocalEntryNotFoundError as miss
    except ImportError:
        miss = OSError
    return {"error": str(exc), "class": type(exc).__name__, "cache_miss": isinstance(exc, miss),
            "runtime_error": isinstance(exc, RuntimeError), "os_error": isinstance(exc, OSError)}
spec = json.loads(sys.stdin.readline())
try:
    from faster_whisper import WhisperModel
    model = WhisperModel(spec["model"], device=spec["device"], compute_type=spec["compute_type"],
                         local_files_only=spec["local_files_only"])
except BaseException as exc:
    reply(describe(exc))
    sys.exit(0)
langs = getattr(model, "supported_languages", None)
reply({"ok": True, "supported_languages": [str(c) for c in langs] if isinstance(langs, (list, tuple, set, frozenset)) else None})
def kept(prompt):
    room = getattr(model, "max_length", None)
    tokenizer = getattr(model, "hf_tokenizer", None)
    if not isinstance(prompt, str) or not isinstance(room, int) or tokenizer is None:
        return None
    room = room // 2 - 1
    ids = tokenizer.encode(" " + prompt.strip(), add_special_tokens=False).ids
    if room <= 0 or len(ids) <= room:
        return None
    return len(tokenizer.decode(ids[-room:]).strip())
for line in sys.stdin:
    req = json.loads(line)
    try:
        try:
            read = kept(req["kwargs"].get("initial_prompt"))
        except Exception:
            read = None
        segments, info = model.transcribe(req["path"], **req["kwargs"])
        rows = [{"text": s.text, "no_speech_prob": getattr(s, "no_speech_prob", None),
                 "avg_logprob": getattr(s, "avg_logprob", None)} for s in segments]
        reply({"segments": rows, "language": info.language, "duration": info.duration, "prompt_read": read})
    except BaseException as exc:
        reply(describe(exc))
`

// cudaMarks are error text fragments that mention a missing or broken CUDA library
var cudaMarks = []string{"libcublas", "libcudnn", "libcudart", "cannot be loaded", "cannot open shared object", "no kernel image is available",
	"CUBLAS_STATUS_NOT_SUPPORTED", "no CUDA-capable device", "CUDA driver version is insufficient"}

// missing is the error message returned when faster-whisper is not installed.
const missing = "faster-whisper is not installed. Install it in Settings › Voice › Speech to text › faster-whisper."

func Register(registry *speech.Registry) {
	e := &engine{}
	registry.Register(speech.Services{Recognizing: []speech.Recognizer{{
		Name: config.Name, Title: "faster-whisper", About: "Free and private on this computer, no API key needed", Local: true, Rank: 1,
		Fallback: true, Label: "local faster-whisper",
		Warning: "STT provider 'local' configured but unavailable (install faster-whisper or set " + speechconfig.LocalCommandEnv + ")",
		Missing: func(_ context.Context, job *speech.Job) string {
			if !job.Provisioned(config.Extra) {
				return missing
			}
			return ""
		},
		// Empty model strings are resolved from the listing based on language.
		Model:      func(job *speech.Job, model string) string { return strs.Filled(model, job.Text(config.Model, "")) },
		Language:   func(job *speech.Job) string { return job.Text(config.Language, "") },
		Prompt:     func(job *speech.Job) string { return job.Text(config.InitialPrompt, "") },
		Transcribe: e.transcribe,
		Warm:       e.warm,
		Setup:      speech.Setup{Extra: config.Extra, Badge: "recommended · free"},
		Choices: []speech.Choices{speech.Offered(config.Model, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
			return job.Rows(ctx, models(job), false)
		}, nil)},
	}}})
}

// handle reference-counts a loaded faster-whisper worker and closes it when the last user releases it.
type handle struct {
	worker    *speech.Worker
	languages []string
	mu        sync.Mutex
	refs      int
}

func (h *handle) acquire() {
	h.mu.Lock()
	h.refs++
	h.mu.Unlock()
}

func (h *handle) release() {
	h.mu.Lock()
	h.refs--
	last := h.refs == 0
	h.mu.Unlock()
	if last {
		h.worker.Close()
	}
}

// engine manages the active faster-whisper model handle and its idle-unload timer.
type engine struct {
	mu    sync.Mutex
	model *handle
	key   string
	name  string
	// loads are the model loads in flight by device and compute type, guarded by mu.
	loads speech.Flights[*handle, *handle]
	last  time.Time
	// Fires when the owner's idle window runs out, nil until a model is first watched.
	idle *time.Timer
	// Latest user of the shared model, whose idle setting applies.
	owner *speech.Job
	// Logs installation instructions once on the first transcription attempt.
	told sync.Once
}

// failure represents a structured error returned by the Python worker.
type failure struct {
	Class        string `json:"class"`
	Message      string `json:"error"`
	CacheMiss    bool   `json:"cache_miss"`
	RuntimeError bool   `json:"runtime_error"`
	OSError      bool   `json:"os_error"`
}

func (f *failure) Error() string { return f.Message }

func cuda(err error) bool {
	return err != nil && slices.ContainsFunc(cudaMarks, func(mark string) bool { return strings.Contains(err.Error(), mark) })
}

// forcedCPU reports whether faster-whisper must use CPU mode (device detection crashes on Apple Silicon and Rosetta).
var forcedCPU = sync.OnceValue(func() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	if runtime.GOARCH == "arm64" {
		return true
	}
	sysctl := func(name string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		out, err := proc.Helper(ctx, nil, "/usr/sbin/sysctl", "-n", name).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	return sysctl("sysctl.proc_translated") == "1" || sysctl("hw.optional.arm64") == "1"
})

// construct starts a Python worker and loads the model, setting KMP_DUPLICATE_LIB_OK on macOS CPU runs if unset.
func construct(ctx context.Context, job *speech.Job, name, device, compute string, offline bool) (*handle, error) {
	env := map[string]string{}
	if _, set := job.Config.LookupEnv("KMP_DUPLICATE_LIB_OK"); !set && forcedCPU() {
		env["KMP_DUPLICATE_LIB_OK"] = "TRUE"
	}
	w, err := job.Worker(config.Extra, script, env)
	if err != nil {
		return nil, err
	}
	var reply struct {
		failure
		OK        bool     `json:"ok"`
		Languages []string `json:"supported_languages"`
	}
	if err := w.Ask(ctx, map[string]any{"model": name, "device": device, "compute_type": compute, "local_files_only": offline}, &reply); err != nil {
		w.Close()
		return nil, err
	}
	if !reply.OK {
		w.Close()
		f := reply.failure
		return nil, &f
	}
	return &handle{worker: w, languages: reply.Languages, refs: 1}, nil
}

// create loads the model from the local cache first, falling back to downloading from Hugging Face Hub.
func create(ctx context.Context, job *speech.Job, name, device, compute string) (*handle, error) {
	h, err := construct(ctx, job, name, device, compute, true)
	if err == nil {
		return h, nil
	}
	f, ok := errors.AsType[*failure](err)
	if !ok || f.RuntimeError && !strings.Contains(f.Message, "Unable to open file") || !f.RuntimeError && !f.CacheMiss {
		return nil, err
	}
	log.Info().Msgf("faster-whisper model %q is not cached; downloading from Hugging Face Hub", name)
	h, err = construct(ctx, job, name, device, compute, false)
	if f, ok := errors.AsType[*failure](err); ok && f.OSError {
		return nil, fmt.Errorf("Failed to download faster-whisper model %s: %s If huggingface.co is unreachable, set HF_ENDPOINT and "+
			"HF_HUB_DISABLE_XET=1 in your keys file.", name, strs.Sentence(f.Message))
	}
	return h, err
}

// requestedSpec returns the effective (device, computeType) pair for job.
func requestedSpec(job *speech.Job) (string, string) {
	if forcedCPU() {
		return "cpu", "int8"
	}
	return job.Text(config.Device, "auto"), job.Text(config.ComputeType, "auto")
}

func specKey(name, device, compute string) string {
	return name + "\x00" + device + "\x00" + compute
}

// load initializes the model on the requested device/compute_type, falling back to CPU (int8) on Apple Silicon or CUDA errors.
func load(ctx context.Context, job *speech.Job, name, device, compute string) (*handle, error) {
	if forcedCPU() {
		log.Info().
			Msg("Apple Silicon or Rosetta detected; loading faster-whisper on CPU (int8)")
		return create(ctx, job, name, "cpu", "int8")
	}
	h, err := create(ctx, job, name, device, compute)
	if err == nil || !cuda(err) {
		return h, err
	}
	log.Warn().Msgf("faster-whisper failed to load on CUDA (%v); falling back to CPU (int8). Install CUDA libraries "+
		"(libcublas/libcudnn) for GPU support.", err)
	return create(ctx, job, name, "cpu", "int8")
}

// acquire returns a reference-counted handle to the requested model/device/compute_type, loading it outside e.mu if needed. A load runs
// under a context of its own, so one caller's context ending never fails it for the others waiting on it: that caller returns at once,
// the load is canceled only when no caller is left waiting for it, and a load that still ends well becomes the active model.
func (e *engine) acquire(ctx context.Context, job *speech.Job, name string) (*handle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	device, compute := requestedSpec(job)
	key := specKey(name, device, compute)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		e.mu.Lock()
		if e.model != nil && e.key == key {
			if !e.model.worker.Alive() {
				dead := e.model
				e.model, e.key, e.name = nil, "", ""
				e.mu.Unlock()
				dead.release()
				continue
			}
			h := e.model
			h.acquire()
			e.mu.Unlock()
			return h, nil
		}
		h, joined, err := e.loads.Load(ctx, &e.mu, key, func(loadCtx context.Context) (*handle, error) {
			log.Info().Msgf("Loading faster-whisper model %q (first load downloads the model)...", name)
			return load(loadCtx, job, name, device, compute)
		}, speech.Landing[*handle, *handle]{
			Land: func(h *handle, leased bool) (*handle, func()) { return e.land(job, name, key, h, leased) },
			Drop: (*handle).release,
		})
		if err != nil {
			return nil, err
		}
		if joined {
			continue
		}
		return h, nil
	}
}

// land makes a loaded model the active one, with e.mu held, and returns it with the work left to do once e.mu is released: releasing
// the model it replaced and recording the languages it reports. The handle holds one more reference for the caller that began the
// load when leased is set.
func (e *engine) land(job *speech.Job, name, key string, h *handle, leased bool) (*handle, func()) {
	if leased {
		h.acquire()
	}
	prev := e.model
	e.model, e.key, e.name = h, key, name
	return h, func() {
		if prev != nil {
			prev.release()
		}
		if len(h.languages) > 0 {
			job.Learn(config.Name, name, func(learned *speech.Row) { learned.Languages = h.languages })
		}
	}
}

// evict drops failed from the active slot if it is still cached, releasing the cache reference outside e.mu.
func (e *engine) evict(failed *handle) {
	e.mu.Lock()
	var prev *handle
	if e.model == failed {
		prev = e.model
		e.model, e.key, e.name = nil, "", ""
	}
	e.mu.Unlock()
	if prev != nil {
		prev.release()
	}
}

// onCPU replaces the active model with a CPU (int8) instance after a mid-run CUDA failure.
func (e *engine) onCPU(ctx context.Context, job *speech.Job, name string, failed *handle) (*handle, error) {
	device, compute := requestedSpec(job)
	key := specKey(name, device, compute)
	h, err := create(ctx, job, name, "cpu", "int8")
	if err != nil {
		return nil, err
	}
	h.acquire()
	e.mu.Lock()
	var prev *handle
	if e.model == nil || e.model == failed || e.key == key {
		prev = e.model
		e.model, e.key, e.name = h, key, name
	} else {
		prev = h
	}
	e.mu.Unlock()
	if prev != nil {
		prev.release()
	}
	return h, nil
}

// watch makes job the owner of the shared model, whose idle setting decides when it unloads, and arms the idle timer.
func (e *engine) watch(job *speech.Job) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.owner = job
	e.schedule()
}

// schedule arms the idle timer to fire when the owner's idle window, counted from the last use, runs out. Caller holds e.mu.
func (e *engine) schedule() {
	idle := idleAfter(e.owner)
	if e.model == nil || idle <= 0 {
		if e.idle != nil {
			e.idle.Stop()
		}
		return
	}
	wait := max(0, idle-time.Since(e.last))
	if e.idle == nil {
		e.idle = time.AfterFunc(wait, e.expire)
		return
	}
	e.idle.Reset(wait)
}

// expire unloads the model once the owner's idle window has passed, re-reading the window so a changed setting or a newer owner applies.
func (e *engine) expire() {
	e.mu.Lock()
	idle := idleAfter(e.owner)
	if e.model == nil || idle <= 0 {
		e.mu.Unlock()
		return
	}
	if left := idle - time.Since(e.last); left > 0 {
		e.idle.Reset(left)
		e.mu.Unlock()
		return
	}
	prev, name := e.model, e.name
	e.model, e.key, e.name = nil, "", ""
	e.mu.Unlock()
	log.Info().Str("model", name).Msg("Unloaded idle faster-whisper model")
	prev.release()
}

// idleAfter returns the configured idle unload timeout, or 0 to keep the model loaded.
func idleAfter(job *speech.Job) time.Duration {
	return time.Duration(max(0, int(job.Seconds(config.UnloadIdle, time.Second)))) * time.Second
}

func (e *engine) touch() {
	e.mu.Lock()
	e.last = time.Now()
	e.mu.Unlock()
}

// segment is a single transcribed audio segment.
type segment struct {
	Text         string   `json:"text"`
	NoSpeechProb *float64 `json:"no_speech_prob"`
	AvgLogprob   *float64 `json:"avg_logprob"`
}

// heard is the worker's transcription result. PromptRead is set when the prompt was truncated to fit.
type heard struct {
	failure
	Segments   []segment `json:"segments"`
	Language   string    `json:"language"`
	Duration   float64   `json:"duration"`
	PromptRead *int      `json:"prompt_read"`
}

func ask(ctx context.Context, h *handle, path string, kwargs map[string]any) (heard, error) {
	var reply heard
	if err := h.worker.Ask(ctx, map[string]any{"path": path, "kwargs": kwargs}, &reply); err != nil {
		return reply, err
	}
	if reply.Class != "" {
		f := reply.failure
		return reply, &f
	}
	return reply, nil
}

// warm loads the model transcribe would use into the shared slot and arms the idle timer, so a model loaded only by a warm-up still
// unloads after the configured idle time.
func (e *engine) warm(ctx context.Context, job *speech.Job, hints speech.Hints) (speech.Warmth, error) {
	if !job.Provisioned(config.Extra) {
		return speech.WarmFailed, errors.New(missing)
	}
	model := hints.Model
	if model == "" {
		chosen, err := job.Choose(ctx, config.Model, models(job), fits(job, hints.Language), "faster-whisper model")
		if err != nil {
			return speech.WarmFailed, err
		}
		model = chosen
	}
	device, compute := requestedSpec(job)
	key := specKey(model, device, compute)
	e.mu.Lock()
	cached := e.model != nil && e.key == key
	e.mu.Unlock()
	h, err := e.acquire(ctx, job, model)
	if err != nil {
		return speech.WarmFailed, err
	}
	h.release()
	e.touch()
	if idleAfter(job) > 0 {
		e.watch(job)
	}
	return speech.Cached(cached), nil
}

func (e *engine) transcribe(ctx context.Context, job *speech.Job, path string, hints speech.Hints) speech.Transcript {
	r := speech.Recognizer{Name: config.Name}
	if !job.Provisioned(config.Extra) {
		e.told.Do(func() { log.Warn().Msg(missing) })
		return r.Failure(missing)
	}
	if hints.Model == "" {
		model, err := job.Choose(ctx, config.Model, models(job), fits(job, hints.Language), "faster-whisper model")
		if err != nil {
			return r.Failure(err.Error())
		}
		hints.Model = model
	}
	text, filtered, err := e.run(ctx, job, path, hints)
	if err != nil {
		log.Error().Msgf("Local transcription failed: %v", err)
		return r.Failure(fmt.Sprintf("Local transcription failed: %v", err))
	}
	t := r.Heard(text)
	t.Filtered = filtered
	return t
}

// run executes transcription, retrying once on CPU if CUDA fails mid-decode. filtered is true if all segments were dropped as silence.
func (e *engine) run(ctx context.Context, job *speech.Job, path string, hints speech.Hints) (text string, filtered bool, err error) {
	e.touch()
	model := hints.Model
	h, err := e.acquire(ctx, job, model)
	if err != nil {
		return "", false, err
	}
	defer func() { h.release() }()
	vad := job.Config.GetBool(config.VAD)
	noSpeech, logprob := job.Float(config.NoSpeech), job.Float(config.Logprob)
	kwargs := map[string]any{"beam_size": 5, "condition_on_previous_text": false, "vad_filter": vad, "no_speech_threshold": noSpeech, "log_prob_threshold": logprob}
	if vad {
		kwargs["vad_parameters"] = map[string]any{"min_silence_duration_ms": int(job.Seconds(config.VADMinSilence, time.Millisecond) * 1000)}
	}
	if language := speech.LanguageCode(hints.Language, h.languages); language != "" {
		kwargs["language"] = language
	}
	if hints.Prompt != "" {
		kwargs["initial_prompt"] = hints.Prompt
	}
	reply, err := ask(ctx, h, path, kwargs)
	if err != nil {
		if _, structured := errors.AsType[*failure](err); !structured {
			e.evict(h)
		}
		if !cuda(err) {
			return "", false, err
		}
		log.Warn().Msgf("faster-whisper CUDA failed during transcription (%v); retrying on CPU (int8)", err)
		replacement, rerr := e.onCPU(ctx, job, model, h)
		if rerr != nil {
			return "", false, rerr
		}
		h.release()
		h = replacement
		if reply, err = ask(ctx, h, path, kwargs); err != nil {
			if _, structured := errors.AsType[*failure](err); !structured {
				e.evict(h)
			}
			return "", false, err
		}
	}
	if reply.PromptRead != nil {
		log.Warn().Msgf("The transcription prompt has %d characters, and faster-whisper reads only the last %d of them with %s.",
			utf8.RuneCountInString(hints.Prompt), *reply.PromptRead, model)
	}
	var kept []string
	dropped := 0
	for _, s := range reply.Segments {
		if s.NoSpeechProb != nil && s.AvgLogprob != nil && *s.NoSpeechProb > noSpeech && *s.AvgLogprob < logprob {
			log.Debug().Msgf("Dropped silent segment: %s (no_speech_prob=%.3f, avg_logprob=%.3f)", s.Text, *s.NoSpeechProb,
				*s.AvgLogprob)
			dropped++
			continue
		}
		kept = append(kept, strings.TrimSpace(s.Text))
	}
	log.Info().
		Msgf("Transcribed %s with faster-whisper (%s, lang=%s, %.1fs audio)", filepath.Base(path), model, reply.Language, reply.Duration)
	e.touch()
	if idleAfter(job) > 0 {
		e.watch(job)
	}
	return strings.TrimSpace(strings.Join(kept, " ")), dropped > 0 && len(kept) == 0, nil
}
