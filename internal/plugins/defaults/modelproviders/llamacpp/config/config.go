package config

// Provider identifier and display title for local llama.cpp models.
const (
	Name  = "llamacpp"
	Title = "llama.cpp"
)

// DefaultPort is the default server port.
const DefaultPort = 18434

// ModelsFolder is the default models folder, relative to the settings folder.
const ModelsFolder = "models"

// Global llama.cpp settings keys shared across all profiles.
const (
	Key = Name
	// Enabled toggles automatic server startup when a session uses a local model.
	Enabled = Key + ".enabled"
	// Backend selects the llama.cpp execution backend ("auto" or a specific backend name).
	Backend = Key + ".backend"
	// ModelsDir is the models folder.
	ModelsDir = Key + ".models_dir"
	// ModelsMax limits the number of concurrently loaded models.
	ModelsMax = Key + ".models_max"
	// IdleUnload and IdleStop configure inactivity timeouts for loaded models and the server.
	IdleUnload = Key + ".idle_unload"
	IdleStop   = Key + ".idle_stop"
	// Port is the port the server starts at.
	Port = Key + ".port"
	// Context overrides the default context window size when non-zero.
	Context = Key + ".context"
	// Reserve sets the memory (in bytes) reserved for other applications when non-zero.
	Reserve = Key + ".reserve"
	// OnBattery selects model loading behavior when running on battery power.
	OnBattery = Key + ".on_battery"
	// DetectPorts lists extra local ports to scan for user-managed llama.cpp servers.
	DetectPorts = Key + ".detect_ports"
)

// Battery power mode values.
const (
	BatteryFull   = "full"
	BatterySaving = "saving"
	BatteryPause  = "pause"
)
