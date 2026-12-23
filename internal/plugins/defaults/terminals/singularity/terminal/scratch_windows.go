//go:build windows

package terminal

import "github.com/lotekrelay/icebath/v2/internal/config"

func sharedScratchCandidate(*config.Config) string { return "" }

func sharedScratchDir(*config.Config) (string, bool) { return "", false }

func verifiedScratchDir(string) bool { return false }
