//go:build !linux

package config

// halfMemory returns nil, because only Linux systemd scopes cap background commands.
func halfMemory() any { return nil }
