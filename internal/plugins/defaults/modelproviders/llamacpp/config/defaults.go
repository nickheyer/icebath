package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	llamacpppackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Title:  Title,
		About:  "Models icebath runs on this computer with llama.cpp",
		Group:  config.GroupModels,
		Order:  60,
		Global: true,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Start by itself", About: "Start the local model server whenever a session uses a local model.",
				Help:    "Off, local models answer only while the server runs, started in /local. Picking a model in /local turns this on.",
				Default: false},
			{Key: Backend, Title: "Engine", About: "Which build of llama.cpp runs the models.",
				Help: "Automatic takes the best one this computer runs, and the next when one does not start.", Default: llamacpppackages.Auto,
				Options: engines},
			{Key: ModelsDir, Title: "Models folder", About: "Where downloaded models are kept, for every profile.", Default: ModelsFolder,
				Path: &config.Path{Kind: config.PathFolder, InSettings: true}},
			{Key: ModelsMax, Title: "Models kept loaded", About: "Most models held in memory at once.",
				Help: "Fewer are held when the memory of this computer fits fewer.", Default: 4, Counts: "models", Least: config.Num(1),
				Most: config.Num(16)},
			{Key: IdleUnload, Title: "Unload after", About: "How long a model stays loaded with nothing asking it.", Default: 15 * time.Minute,
				Empty: true, Min: config.Bound(time.Second), Max: config.Bound(24 * time.Hour)},
			{Key: IdleStop, Title: "Stop the server after", About: "How long the server runs with no model loaded before it stops.",
				Default: 30 * time.Minute, Empty: true, Min: config.Bound(time.Second), Max: config.Bound(24 * time.Hour), Advanced: true},
			{Key: Port, Title: "Server port", About: "The port the server starts at, which answers this computer alone.",
				Help: "A port in use takes a free one instead, which /status shows. A change takes effect when the server starts again.", Default: DefaultPort,
				Counts: config.Plain, Least: config.Num(1), Most: config.Num(65535), Advanced: true},
			{Key: Context, Title: "Context size", About: "Tokens every model takes in at once, in place of what fits this computer.",
				Help: "Larger than fits, the model spills into the computer's memory and runs slower.", Default: 0, Empty: true,
				Counts: "tokens", Least: config.Num(1), Advanced: true},
			{Key: Reserve, Title: "Memory left free", About: "Memory of the graphics and of the computer the models leave to other programs.",
				Help: "Empty leaves a tenth of each, at least 2 GB.", Default: 0, Empty: true, Counts: config.Bytes, Least: config.Num(1),
				Advanced: true},
			{Key: OnBattery, Title: "On battery", About: "What the models do while the computer runs on battery.", Default: BatteryFull,
				Options: config.Options(
					config.Option{Value: BatteryFull, Title: "As on power", About: "Run as they do plugged in"},
					config.Option{Value: BatterySaving, Title: "Save power", About: "Unload idle models after a minute and hold small contexts"},
					config.Option{Value: BatteryPause, Title: "Pause", About: "Load no model until the computer is plugged in"})},
			{Key: DetectPorts, Title: "Other server ports", About: "Ports of model servers you run yourself, which /local looks for.",
				Help: "Beside 8080 of llama.cpp, 1234 of LM Studio, 11434 of Ollama and 8000 of vLLM.", Default: []string{},
				Empty: true, Entry: &config.Entry{Noun: "port"}, Advanced: true},
		},
	}})
}

// Choices of the engine: automatic, then every backend by what it runs on
func engines() []config.Option {
	options := []config.Option{{Value: llamacpppackages.Auto, Title: "Automatic", About: "The best this computer runs, the next when one fails"}}
	for _, backend := range llamacpppackages.Backends {
		options = append(options, config.Option{Value: backend.Name, Title: backend.Title, About: backend.About})
	}
	return options
}
