package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	llamacpppackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Title:  Title,
		About:  "llama.cpp server and model loading",
		Into:   providerconfig.Key,
		Order:  60,
		Global: true,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Autostart", About: "Start the llama.cpp server whenever a session uses it.",
				Help:    "Disable to start the server manually from Providers -> llama.cpp or /llamacpp.",
				Default: false},
			{Key: Backend, Title: "Engine", About: "Select the llama.cpp runtime for local models.",
				Help: "Automatic selects the best supported runtime and falls back if it fails to start.", Default: llamacpppackages.Auto,
				Options: engines},
			{Key: ModelsDir, Title: "Models folder", About: "Shared download folder for models across all profiles.", Default: ModelsFolder,
				Path: &config.Path{Kind: config.PathFolder, InSettings: true}},
			{Key: ModelsMax, Title: "Loaded model limit", About: "Maximum models loaded simultaneously.",
				Help: "Loads fewer models when memory is limited.", Default: 4, Counts: "models", Least: config.Num(1),
				Most: config.Num(16)},
			{Key: IdleUnload, Title: "Model idle timeout", About: "Unload models after this much inactivity.", Default: 15 * time.Minute,
				Empty: true, Min: config.Bound(time.Second), Max: config.Bound(24 * time.Hour)},
			{Key: IdleStop, Title: "Server idle timeout", About: "Stop the server after this long without a loaded model.",
				Default: 30 * time.Minute, Empty: true, Min: config.Bound(time.Second), Max: config.Bound(24 * time.Hour), Advanced: true},
			{Key: Port, Title: "Server port", About: "Preferred port for the local-only model server.",
				Help: "If busy, uses a free port shown in /status. Changes apply when the server restarts.", Default: DefaultPort,
				Counts: config.Plain, Least: config.Num(1), Most: config.Num(65535), Advanced: true},
			{Key: Context, Title: "Context size", About: "Override the automatically chosen context size for all models.",
				Help: "Contexts that exceed GPU memory spill into system memory and run slower.", Default: 0, Empty: true,
				Counts: "tokens", Least: config.Num(1), Advanced: true},
			{Key: Reserve, Title: "Reserved memory", About: "GPU and system memory to reserve for other applications.",
				Help: "Leave empty to reserve 10% of each, with a minimum of 2 GB.", Default: 0, Empty: true, Counts: config.Bytes, Least: config.Num(1),
				Advanced: true},
			{Key: OnBattery, Title: "On battery", About: "Local model behavior on battery power.", Default: BatteryFull,
				Options: config.Options(
					config.Option{Value: BatteryFull, Title: "Full performance", About: "Run normally"},
					config.Option{Value: BatterySaving, Title: "Save power", About: "Unload after one idle minute and use smaller contexts"},
					config.Option{Value: BatteryPause, Title: "Pause", About: "Do not load models while on battery"})},
			{Key: DetectPorts, Title: "Other llama.cpp ports", About: "Additional ports to scan for llama.cpp servers.",
				Help: "Also checks the default llama-server port 8080.", Default: []string{},
				Empty: true, Entry: &config.Entry{Noun: "port"}, Advanced: true},
		},
	}})
}

// engines returns the automatic option followed by each supported backend.
func engines() []config.Option {
	options := []config.Option{{Value: llamacpppackages.Auto, Title: "Automatic", About: "Best supported runtime with automatic fallback"}}
	for _, backend := range llamacpppackages.Backends() {
		options = append(options, config.Option{Value: backend.Name, Title: backend.Title, About: backend.About})
	}
	return options
}
