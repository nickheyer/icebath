//go:build !linux

package config

// halfMemory returns nil because background command memory caps only apply to Linux systemd scopes.
func halfMemory() any { return nil }
