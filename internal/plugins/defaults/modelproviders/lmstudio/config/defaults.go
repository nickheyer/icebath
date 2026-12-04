package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: Title,
		About: "Model loading and memory use in LM Studio",
		Group: config.GroupModels,
		Order: 62,
		Settings: []config.Setting{
			{Key: Load, Title: "Load models", About: "When to load models into memory.", Default: Ahead,
				Options: config.Options(
					config.Option{Value: Ahead, Title: "Preload", About: "Load before the request and show progress"},
					config.Option{Value: First, Title: "On demand", About: "Let LM Studio load on request without progress updates"},
				)},
			{Key: Context, Title: "Context size", About: "Context size to allocate when loading a model.",
				Help: "Leave empty for the LM Studio default. Values above the model limit are capped.", Default: 0, Empty: true,
				Counts: "tokens", Least: config.Num(1)},
			{Key: MakeRoom, Title: "Unload other models", About: "Unload other models when needed to free memory for a new model.",
				Help: "Disable to reject loads that exceed available memory and list the models already loaded.", Default: false},
			{Key: UnloadAfter, Title: "Idle timeout", About: "Unload models loaded by icebath after this much inactivity.",
				Default: time.Duration(0), Empty: true, Unit: time.Minute, Min: config.Bound(time.Minute), Max: config.Bound(24 * time.Hour)},
			{Key: FlashAttention, Title: "Flash attention", About: "Use flash attention to reduce memory usage.",
				Help: "Leave empty for the LM Studio default.", Default: "", Empty: true, Advanced: true, Options: config.Options(
					config.Option{Value: On, Title: "On", About: "Reduce memory use and often improve speed"},
					config.Option{Value: Off, Title: "Off", About: "Disable if flash attention causes incorrect output"},
				)},
			{Key: KVCache, Title: "Context memory", About: "Store the context cache in GPU or system memory.",
				Help: "Leave empty for the LM Studio default.", Default: "", Empty: true, Advanced: true, Options: config.Options(
					config.Option{Value: GPU, Title: "Graphics card", About: "Faster when GPU memory is available"},
					config.Option{Value: CPU, Title: "Main memory", About: "Slower, but frees GPU memory for the model"},
				)},
			{Key: BatchSize, Title: "Batch size", About: "Prompt tokens to process per batch.",
				Help: "Leave empty for the LM Studio default.", Default: 0, Empty: true, Counts: "tokens", Least: config.Num(1), Advanced: true},
			{Key: Experts, Title: "Experts", About: "Active experts per token for mixture-of-experts models.",
				Help: "Leave empty to use the model default.", Default: 0, Empty: true, Counts: "experts", Least: config.Num(1), Advanced: true},
			{Key: LoadWait, Title: "Load timeout", About: "Maximum time to wait for a model to load.", Default: 2 * time.Minute,
				Min: config.Bound(10 * time.Second), Advanced: true},
		},
	}})
}
