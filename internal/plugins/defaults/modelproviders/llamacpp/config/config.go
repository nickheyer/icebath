package config

// Kind of provider of the local models, and what a person calls it
const (
	Name  = "llamacpp"
	Title = "Local models"
)

// DefaultPort is the default server port.
const DefaultPort = 18434

// ModelsFolder is the default models folder, relative to the settings folder.
const ModelsFolder = "models"

// Settings of the local models, kept once for every profile, as the server and the models are
const (
	Key = "local_runtime"
	// icebath starts the server by itself when a session uses a local model
	Enabled = Key + ".enabled"
	// Backend the server runs on: auto, or one by name
	Backend = Key + ".backend"
	// ModelsDir is the models folder.
	ModelsDir = Key + ".models_dir"
	// Most models loaded at once
	ModelsMax = Key + ".models_max"
	// How long a loaded model stays loaded with nothing asking it, and the server with no model loaded
	IdleUnload = Key + ".idle_unload"
	IdleStop   = Key + ".idle_stop"
	// Port is the port the server starts at.
	Port = Key + ".port"
	// Context window every model is given, the policy's when 0
	Context = Key + ".context"
	// Bytes of the graphics' memory and of the computer's the models leave to other programs, the policy's margin when 0
	Reserve = Key + ".reserve"
	// What the models do while the computer runs on its battery
	OnBattery = Key + ".on_battery"
	// Ports of servers a person runs, looked for beside the usual ones
	DetectPorts = Key + ".detect_ports"
)

// What the models do on battery: as on power, a lighter hold, or none loaded
const (
	BatteryFull   = "full"
	BatterySaving = "saving"
	BatteryPause  = "pause"
)
