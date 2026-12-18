//go:build !windows

package config

import "time"

// MaxWait is the maximum timeout supported outside Windows: one year.
const MaxWait = 365 * 24 * time.Hour
