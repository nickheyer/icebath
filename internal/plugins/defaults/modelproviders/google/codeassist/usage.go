package codeassist

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// OneCredits is the credit type key for Google One AI credits.
const OneCredits = "GOOGLE_ONE_AI"

// Limit describes a single usage quota window displayed by /usage.
type Limit struct {
	Label     string
	Remaining float64
	Resets    time.Time
	// True when this limit applies to a specific model rather than the entire account.
	Model bool
}

// window converts the Limit into a provider.UsageWindow showing percent used.
func (l Limit) window() provider.UsageWindow {
	used := (1 - min(max(l.Remaining, 0), 1)) * 100
	window := provider.UsageWindow{Label: l.Label, Used: &used, Model: l.Model}
	if !l.Resets.IsZero() {
		resets := l.Resets
		window.Resets = &resets
	}
	return window
}

// Usage constructs an AccountUsage report from the given limits, plan, and credits.
func Usage(spec, plan string, limits []Limit, credits map[string]string) *provider.AccountUsage {
	windows := make([]provider.UsageWindow, 0, len(limits))
	for _, limit := range limits {
		windows = append(windows, limit.window())
	}
	var details []string
	if amount := strings.TrimSpace(credits[OneCredits]); amount != "" && amount != "0" {
		details = append(details, "Google AI credits left: "+amount)
	}
	reading := provider.NewAccountUsage(spec, "code_assist", windows, details)
	reading.Plan = plan
	if len(windows) == 0 {
		reading.Unavailable = "Google did not report any quota limits for this account."
	}
	return reading
}

// BucketLimits converts quota buckets into per-model Limits sorted by model name.
func BucketLimits(buckets []Bucket) []Limit {
	limits := make([]Limit, 0, len(buckets))
	for _, bucket := range buckets {
		limits = append(limits, Limit{Label: bucket.Model, Remaining: bucket.Remaining, Resets: bucket.Resets, Model: true})
	}
	slices.SortStableFunc(limits, func(a, b Limit) int { return strings.Compare(a.Label, b.Label) })
	return limits
}

// Plan queries loadCodeAssist for the route's active plan name and AI credits.
func (a API) Plan(ctx context.Context, cfg *config.Config, route provider.Route) (string, map[string]string) {
	load, err := a.LoadCodeAssist(ctx, cfg.Getenv, route.APIKey, route.Project)
	if err != nil {
		return "", nil
	}
	switch {
	case load.Paid != nil:
		return cmp.Or(load.Paid.Name, load.Paid.ID), load.Paid.Credits
	case load.Current != nil:
		return cmp.Or(load.Current.Name, load.Current.ID), load.Current.Credits
	}
	return "", nil
}
