package codeassist

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Credit type of a Google One plan's AI credits
const OneCredits = "GOOGLE_ONE_AI"

// One limit of an account as /usage shows it: the model or group it caps, the share of it left and when it resets
type Limit struct {
	Label     string
	Remaining float64
	Resets    time.Time
	// The limit caps one model or family of models, not the whole account
	Model bool
}

// Window of the limit, with the share of it used
func (l Limit) window() provider.UsageWindow {
	used := (1 - min(max(l.Remaining, 0), 1)) * 100
	window := provider.UsageWindow{Label: l.Label, Used: &used, Model: l.Model}
	if !l.Resets.IsZero() {
		resets := l.Resets
		window.Resets = &resets
	}
	return window
}

// Usage of an account of the kind, its limits in the order given, under the plan it is on, with the AI credits the plan holds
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
		reading.Unavailable = "Google gave no limits for this account."
	}
	return reading
}

// Limits of quota buckets, one for each model, ordered by the model's name
func BucketLimits(buckets []Bucket) []Limit {
	limits := make([]Limit, 0, len(buckets))
	for _, bucket := range buckets {
		limits = append(limits, Limit{Label: bucket.Model, Remaining: bucket.Remaining, Resets: bucket.Resets, Model: true})
	}
	slices.SortStableFunc(limits, func(a, b Limit) int { return strings.Compare(a.Label, b.Label) })
	return limits
}

// Plan reads the plan the account of the route is on and the AI credits it holds, as loadCodeAssist says in the route's project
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
