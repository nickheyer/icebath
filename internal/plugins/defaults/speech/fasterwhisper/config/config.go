package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const (
	Name          = "local"
	Key           = speechconfig.STT + "." + Name
	ComputeType   = Key + ".compute_type"
	Device        = Key + ".device"
	InitialPrompt = Key + ".initial_prompt"
	Language      = Key + ".language"
	Logprob       = Key + ".logprob_threshold"
	Model         = Key + "." + speechconfig.ModelKey
	NoSpeech      = Key + ".no_speech_prob_threshold"
	UnloadIdle    = Key + ".unload_after_idle_seconds"
	VAD           = Key + ".vad"
	VADMinSilence = Key + ".vad_min_silence_ms"
	// Extra is the optional Python package set required by faster-whisper.
	Extra = "stt-whisper"
)
