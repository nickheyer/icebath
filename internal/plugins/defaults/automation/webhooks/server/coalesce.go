package server

import (
	"strings"
	"sync"
	"time"

	webhooksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Newest event of a group of events of one thing, with how many came
type pending struct {
	first time.Time
	count int
	// The newest event, which runs once the group is quiet
	event *arrival
	// Entries of the events it took the place of
	superseded []string
	timer      *time.Timer
}

// Groups bursts of events of one thing, such as the pushes to one pull request, so only the newest runs once they went quiet
type coalescer struct {
	mu      sync.Mutex
	groups  map[string]*pending
	settled func(event *arrival, count int, superseded []string)
}

func newCoalescer(settled func(event *arrival, count int, superseded []string)) *coalescer {
	return &coalescer{groups: map[string]*pending{}, settled: settled}
}

// Key of the group the event is of: the field or template filled in; false when a field of it is not in the event, so it runs at once
func groupKey(key string, event *arrival) (string, bool) {
	template := strings.TrimSpace(key)
	if !strings.Contains(template, "{") {
		template = "{" + template + "}"
	}
	filled := fill(template, event.payload, event.event, "null")
	if unfilled(filled) {
		return "", false
	}
	return event.profile + "|" + event.hook.Name + "|" + filled, true
}

// Holds the event in its group, its wait begun again; false when it has no group and runs at once
func (c *coalescer) add(event *arrival) bool {
	spec := event.hook.Coalesce
	key, ok := groupKey(spec.Key, event)
	if !ok {
		return false
	}
	window, longest := float64(webhooksconfig.CoalesceWindow), float64(webhooksconfig.CoalesceMaxWait)
	if spec.Window > 0 {
		window = spec.Window
	}
	if spec.MaxWait > 0 {
		longest = spec.MaxWait
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	group := c.groups[key]
	if group == nil {
		group = &pending{first: now}
		c.groups[key] = group
	} else {
		group.timer.Stop()
		group.superseded = append(group.superseded, group.event.entry)
	}
	group.event = event
	group.count++
	wait := min(seconds(window), max(group.first.Add(seconds(longest)).Sub(now), 0))
	group.timer = time.AfterFunc(wait, func() { c.settle(key, group) })
	return true
}

func seconds(n float64) time.Duration { return time.Duration(n * float64(time.Second)) }

func (c *coalescer) settle(key string, group *pending) {
	c.mu.Lock()
	if c.groups[key] != group {
		c.mu.Unlock()
		return
	}
	delete(c.groups, key)
	c.mu.Unlock()
	c.settled(group.event, group.count, group.superseded)
}

// Lets go of the groups waiting of the profile, every profile's when empty, each newest event handed to dropped with the entries of those
// it took the place of: as icebath stops, or as the profile's folder moves or goes
func (c *coalescer) stop(profile string, dropped func(event *arrival, superseded []string)) {
	c.mu.Lock()
	var groups []*pending
	for key, group := range c.groups {
		if profile == "" || group.event.profile == profile {
			groups = append(groups, group)
			delete(c.groups, key)
		}
	}
	c.mu.Unlock()
	for _, group := range groups {
		group.timer.Stop()
		dropped(group.event, group.superseded)
	}
}

// The prompt of the group's newest event, saying when it stands for several
func coalescedPrompt(prompt string, count int) string {
	if count <= 1 {
		return prompt
	}
	return prompt + "\n\n" + strs.Count(count, "event") + " of this one thing came close together. This is the newest of them, and it stands " +
		"for the ones before it."
}
