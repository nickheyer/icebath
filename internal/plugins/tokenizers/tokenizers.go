package tokenizers

import "github.com/nickheyer/icebath/v2/internal/tokenizers"

func Register(host *tokenizers.Tokenizers) *tokenizers.Registry {
	registry := new(tokenizers.Registry)
	host.Register(registry)
	return registry
}
