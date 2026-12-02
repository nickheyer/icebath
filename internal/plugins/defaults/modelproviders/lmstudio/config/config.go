package config

const (
	Name         = "lmstudio"
	Title        = "LM Studio"
	BaseURL      = "http://127.0.0.1:1234/v1"
	DefaultModel = ""
)

const (
	APIKeyEnv  = "LM_API_KEY"
	BaseURLEnv = "LM_BASE_URL"
)

// How icebath has LM Studio load the models it uses
const (
	Key = Name
	// When a model a session uses is loaded: one of the Load words
	Load = Key + ".load"
	// Tokens a model is loaded to take in at once, 0 for LM Studio's choice
	Context = Key + ".context_length"
	// LM Studio's runtime options of a load: flash attention on or off, where the context is kept, the tokens of a prompt read in one step
	// and the experts of a mixture of experts model; empty or 0 for LM Studio's choice
	FlashAttention = Key + ".flash_attention"
	KVCache        = Key + ".kv_cache"
	BatchSize      = Key + ".eval_batch_size"
	Experts        = Key + ".num_experts"
	// Other models LM Studio holds are unloaded when a model does not fit beside them
	MakeRoom = Key + ".make_room"
	// How long a model icebath loaded stays loaded with nothing asking it, none for always
	UnloadAfter = Key + ".unload_after"
	// Longest a load is waited for
	LoadWait = Key + ".load_wait"
)

// When a model is loaded
const (
	// Before the first request, which waits for it and says so: alpha's explicit
	Ahead = "ahead"
	// As the first request arrives, by LM Studio itself: alpha's jit
	First = "first"
)

// Words of the runtime options that name a choice, empty for LM Studio's own
const (
	On  = "on"
	Off = "off"
	GPU = "gpu"
	CPU = "cpu"
)
