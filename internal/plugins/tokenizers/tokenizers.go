package tokenizers

import "github.com/nickheyer/icebath/internal/tokenizers"

func Register(host *tokenizers.Tokenizers) *tokenizers.Registry {
	registry := new(tokenizers.Registry)
	host.Register(registry)
	return registry
}
