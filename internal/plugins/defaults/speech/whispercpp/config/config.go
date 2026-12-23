// Package config has the settings for the local command service and its bundled whisper.cpp engine.
package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const (
	// Name is the service's name in stt.provider.
	Name = "local_command"
	// Key is the settings section for the bundled whisper.cpp engine; stt.local_command configures a custom command.
	Key   = speechconfig.STT + ".whispercpp"
	Model = Key + "." + speechconfig.ModelKey
	VAD   = Key + ".vad_model"
	// Language is the spoken language passed to whisper.cpp and to your own command as {language}.
	Language = Key + ".language"
)
