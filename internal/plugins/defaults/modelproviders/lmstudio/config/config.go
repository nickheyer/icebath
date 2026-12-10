package config

const (
	Name    = "lmstudio"
	Title   = "LM Studio"
	BaseURL = "http://127.0.0.1:1234/v1"
)

const (
	APIKeyEnv  = "LM_API_KEY"
	BaseURLEnv = "LM_BASE_URL"
)

// Provider settings under providers.<name>.
const (
	// Model loading mode (Ahead or First).
	Load = "load"
	// Context window size in tokens, or 0 to use the LM Studio default.
	Context = "context_length"
	// Runtime load options (flash attention, KV cache placement, batch size, active experts).
	FlashAttention = "flash_attention"
	KVCache        = "kv_cache"
	BatchSize      = "eval_batch_size"
	Experts        = "num_experts"
	// Unload other models when memory is insufficient.
	MakeRoom = "make_room"
	// Idle timeout before unloading models loaded by icebath (0 disables).
	UnloadAfter = "unload_after"
	// Maximum time to wait for a model load.
	LoadWait = "load_wait"
)

// Model loading modes.
const (
	// Preload before the first request with progress updates.
	Ahead = "ahead"
	// Let LM Studio load on the first request.
	First = "first"
)

// Runtime option string values (empty uses the LM Studio default).
const (
	On  = "on"
	Off = "off"
	GPU = "gpu"
	CPU = "cpu"
)
