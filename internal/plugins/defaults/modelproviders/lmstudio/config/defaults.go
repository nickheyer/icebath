package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: Title,
		About: "How LM Studio loads the models icebath uses",
		Group: config.GroupModels,
		Order: 62,
		Settings: []config.Setting{
			{Key: Load, Title: "Load models", About: "When LM Studio loads a model a session uses into memory.", Default: Ahead,
				Options: config.Options(
					config.Option{Value: Ahead, Title: "Preload", About: "icebath loads it and says so while the request waits"},
					config.Option{Value: First, Title: "On demand", About: "LM Studio loads it as the request arrives, with no word"},
				)},
			{Key: Context, Title: "Context size", About: "Tokens a model is loaded to take in at once.",
				Help: "Empty leaves it to LM Studio. More than the model takes is loaded at the most it takes.", Default: 0, Empty: true,
				Counts: "tokens", Least: config.Num(1)},
			{Key: MakeRoom, Title: "Make room", About: "Unload the other models LM Studio holds when a model does not fit beside them.",
				Help: "Off, a model that does not fit is refused, with the models that fill the memory named.", Default: false},
			{Key: UnloadAfter, Title: "Unload after", About: "How long a model icebath loaded stays loaded with nothing asking it.",
				Default: time.Duration(0), Empty: true, Unit: time.Minute, Min: config.Bound(time.Minute), Max: config.Bound(24 * time.Hour)},
			{Key: FlashAttention, Title: "Flash attention", About: "Whether models load with flash attention, which saves memory.",
				Help: "Empty leaves it to LM Studio.", Default: "", Empty: true, Advanced: true, Options: config.Options(
					config.Option{Value: On, Title: "On", About: "Less memory and often faster"},
					config.Option{Value: Off, Title: "Off", About: "For a model that answers wrongly with it"},
				)},
			{Key: KVCache, Title: "Context memory", About: "Where a loaded model keeps what it read: the graphics card or main memory.",
				Help: "Empty leaves it to LM Studio.", Default: "", Empty: true, Advanced: true, Options: config.Options(
					config.Option{Value: GPU, Title: "Graphics card", About: "Faster, while the card has the room"},
					config.Option{Value: CPU, Title: "Main memory", About: "Slower, and leaves the card to the model"},
				)},
			{Key: BatchSize, Title: "Batch size", About: "Tokens of a prompt a model reads together in one step.",
				Help: "Empty leaves it to LM Studio.", Default: 0, Empty: true, Counts: "tokens", Least: config.Num(1), Advanced: true},
			{Key: Experts, Title: "Experts", About: "Experts a mixture of experts model asks for each token.",
				Help: "Empty takes the model's own.", Default: 0, Empty: true, Counts: "experts", Least: config.Num(1), Advanced: true},
			{Key: LoadWait, Title: "Load wait", About: "Longest a request waits for LM Studio to load a model.", Default: 2 * time.Minute,
				Min: config.Bound(10 * time.Second), Advanced: true},
		},
	}})
}
