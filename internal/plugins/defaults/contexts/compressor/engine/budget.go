package engine

import (
	"strings"
	"unicode/utf8"
)

const (
	// Minimum context window assumed when a model's context size is unknown.
	minimumWindow = 64_000
	// Models below this window size trigger compaction at least at smallWindowPercent.
	smallWindow        = 512_000
	smallWindowPercent = 0.75
	// Maximum fraction of input budget for the trigger so small windows still fire.
	triggerCeiling = 0.85
	// Maximum fraction of the context window allowed for the protected tail.
	tailMaxContextFraction = 0.20
	// Lean tail budget bounds: 2.5% of the window clamped between floor and cap, capped at half the trigger.
	leanTailFloorTokens = 10_000
	leanTailCapTokens   = 25_000
	tailMaxThreshold    = 0.50
	minSummaryTokens    = 2000
	summaryRatio        = 0.20
	// Maximum tokens allowed for a generated summary.
	summaryTokensCeiling = 10_000
)

// effectivePercent returns the trigger fraction, raising it to at least 75% for windows under 512K.
func effectivePercent(window int, percent float64) float64 {
	if window != 0 && window < smallWindow {
		return max(percent, smallWindowPercent)
	}
	return percent
}

// inputWindow returns window minus reserve, falling back to window if non-positive.
func inputWindow(window, reserve int) int {
	if w := window - reserve; w > 0 {
		return w
	}
	return window
}

// thresholdTokens computes the compaction trigger in tokens from inputWindow and percent.
func thresholdTokens(window int, percent float64, reserve int) int {
	input := inputWindow(window, reserve)
	share := int(float64(input) * percent)
	floored := max(share, minimumWindow)
	ceiling := int(float64(input) * triggerCeiling)
	if input > 0 && floored > share && floored > ceiling {
		floored = max(share, ceiling)
	}
	if input > 0 && floored >= input {
		return max(1, min(ceiling, input-1))
	}
	return floored
}

// leanTailBudget computes the protected tail token budget in lean mode.
func leanTailBudget(window, threshold int) int {
	floor, term := leanTailFloorTokens, min(leanTailCapTokens, int(float64(window)*0.025))
	if threshold > 0 {
		share := int(float64(threshold) * tailMaxThreshold)
		floor = min(floor, share)
		if threshold > minSummaryTokens {
			term = min(term, share)
		}
	}
	return max(floor, term)
}

// resolveModelThreshold returns the matching per-model trigger fraction (preferring provider:model over unscoped substrings), or def.
func resolveModelThreshold(model string, table map[string]float64, def float64, providerName string) float64 {
	if len(table) == 0 || model == "" {
		return def
	}
	providerName = strings.ToLower(strings.TrimSpace(providerName))
	best, bestLen, bestScope, found := "", 0, 0, false
	for key := range table {
		length, scope, ok := keyRank(key, model, providerName)
		if !ok {
			continue
		}
		if !found || length > bestLen || length == bestLen && (scope > bestScope || scope == bestScope && key > best) {
			best, bestLen, bestScope, found = key, length, scope, true
		}
	}
	if !found {
		return def
	}
	return table[best]
}

// keyRank returns match length and scope priority (1 for provider:model, 0 for bare substring), or false if key does not match.
func keyRank(key, model, providerName string) (int, int, bool) {
	scope, part, scoped := strings.Cut(key, ":")
	if !scoped {
		return utf8.RuneCountInString(key), 0, strings.Contains(model, key)
	}
	if strings.ToLower(strings.TrimSpace(scope)) == providerName && strings.Contains(model, part) {
		return utf8.RuneCountInString(part), 1, true
	}
	return 0, 0, false
}
