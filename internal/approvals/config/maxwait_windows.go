//go:build windows

package config

import "time"

// MaxWait is the maximum timeout Windows supports: a DWORD of milliseconds.
const MaxWait = (0xFFFFFFFF - 1000) / 1000 * time.Second
