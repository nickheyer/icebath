package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const (
	Name          = "minimax"
	Key           = speechconfig.TTS + "." + Name
	BaseURL       = Key + "." + speechconfig.BaseURL
	Region        = Key + ".region"
	GroupID       = Key + ".group_id"
	Model         = Key + "." + speechconfig.ModelKey
	VoiceID       = Key + ".voice_id"
	Emotion       = Key + ".emotion"
	Speed         = Key + "." + speechconfig.ServiceSpeed
	Volume        = Key + ".vol"
	Pitch         = Key + ".pitch"
	SampleRate    = Key + ".sample_rate"
	Bitrate       = Key + ".bitrate"
	MaxTextLength = Key + "." + speechconfig.MaxTextLength
	GlobalBase    = "https://api.minimax.io/v1/t2a_v2"
	ChinaBase     = "https://api.minimaxi.com/v1/t2a_v2"
	GlobalKeyEnv  = "MINIMAX_API_KEY"
	ChinaKeyEnv   = "MINIMAX_CN_API_KEY"
	GroupEnv      = "MINIMAX_GROUP_ID"
	// DefaultLimit is MiniMax's character cap per speech request, used while the Text limit setting is unset.
	DefaultLimit = 10000
)
