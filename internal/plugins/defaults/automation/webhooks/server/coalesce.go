package server

import (
	"strings"
	"sync"
	"time"

	webhooksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// pending tracks the latest event and superseded entries for a coalesced group.
type pending struct {
	first time.Time
	count int
	// Latest event, dispatched once the group settles.
	event *arrival
	// Journal entries of superseded events.
	superseded []string
	timer      *time.Timer
}

// coalescer groups bursts of related events so only the newest runs after the burst settles.
type coalescer struct {
	mu       sync.Mutex
	groups   map[string]*pending
	inflight sync.WaitGroup
	settled  func(event *arrival, count int, superseded []string)
}

func newCoalescer(settled func(event *arrival, count int, superseded []string)) *coalescer {
	return &coalescer{groups: map[string]*pending{}, settled: settled}
}

// groupKey builds the coalescing key from the template or field path, returning false if any field is missing.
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

// add queues the event in its group and resets the settle timer, returning false if the key cannot be resolved.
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
	c.inflight.Add(1)
	c.mu.Unlock()
	defer c.inflight.Done()
	c.settled(group.event, group.count, group.superseded)
}

// dropHook cancels pending coalesced groups for a single webhook in profile and passes them to dropped.
func (c *coalescer) dropHook(profile, hook string, dropped func(event *arrival, superseded []string)) {
	c.mu.Lock()
	var groups []*pending
	for key, group := range c.groups {
		if group.event.profile == profile && group.event.hook != nil && group.event.hook.Name == hook {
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

// stop cancels pending groups for profile (or all profiles if empty), waits for in-flight settle callbacks, and passes each canceled
// group's latest event and superseded entries to dropped.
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
	c.inflight.Wait()
}

// coalescedPrompt annotates prompt with the coalesced event count when multiple events arrived.
func coalescedPrompt(prompt string, count int) string {
	if count <= 1 {
		return prompt
	}
	return prompt + "\n\n" + strs.Count(count, "event") + " in the same group arrived close together. This is the newest event, and it represents " +
		"the earlier events."
}
