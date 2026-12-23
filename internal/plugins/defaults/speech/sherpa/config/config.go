package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const (
	Name     = "sherpa"
	Key      = speechconfig.Wake + "." + Name
	Model    = Key + "." + speechconfig.ModelKey
	ModelDir = Key + ".model_dir"
)
