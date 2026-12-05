package engine

import (
	"strings"
	"unicode/utf8"
)

const (
	// Smallest window a session runs on, and the window a model whose size nobody knows is taken to have
	minimumWindow = 64_000
	// Windows below this trigger at no less than their share
	smallWindow        = 512_000
	smallWindowPercent = 0.75
	// Share of the input budget the trigger never goes over, so a small window still fires
	triggerCeiling = 0.85
	// Share of the window the protected tail may take at most
	tailMaxContextFraction = 0.20
	// Lean tail: 2.5 percent of the window between the floor and the cap, held to half the trigger
	leanTailFloorTokens = 10_000
	leanTailCapTokens   = 25_000
	tailMaxThreshold    = 0.50
	minSummaryTokens    = 2000
	summaryRatio        = 0.20
	// Most tokens a summary may take
	summaryTokensCeiling = 10_000
)

// Trigger share of a window: models under 512K trigger at no less than 75 percent
func effectivePercent(window int, percent float64) float64 {
	if window != 0 && window < smallWindow {
		return max(percent, smallWindowPercent)
	}
	return percent
}

// Window less the reply's reservation, the whole window when that leaves nothing
func inputWindow(window, reserve int) int {
	if w := window - reserve; w > 0 {
		return w
	}
	return window
}

// Trigger in tokens: the share of the input window, floored at the smallest window and capped so a small window still fires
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

// Lean tail budget: 2.5 percent of the window inside the floor and the cap, held to half the trigger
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

// Trigger share of the model from the table: the longest key the model holds wins, a provider:model key over a bare one. The default
// when none does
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

// Length of the part of a key the model holds and whether it names a provider, false when the key does not apply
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
