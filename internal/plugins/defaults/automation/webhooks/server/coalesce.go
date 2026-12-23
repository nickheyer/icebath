package server

import (
	"strings"
	"sync"
	"time"

	webhooksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// retryBase is the initial retry delay when settling a coalesced group hits a transient failure.
const retryBase = 5 * time.Second

// pending tracks the latest event and superseded entries for a coalesced group.
type pending struct {
	key      string
	first    time.Time
	retrying time.Time
	count    int
	retries  int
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
	running  map[string]int
	stopping map[string]int
	closed   bool
	idle     *sync.Cond
	settled  func(group *pending)
}

func newCoalescer(settled func(group *pending)) *coalescer {
	c := &coalescer{groups: map[string]*pending{}, running: map[string]int{}, stopping: map[string]int{}, settled: settled}
	c.idle = sync.NewCond(&c.mu)
	return c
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
	if c.closed || c.stopping[""] > 0 || c.stopping[event.profile] > 0 {
		return false
	}
	group := c.groups[key]
	if group == nil {
		group = &pending{key: key, first: now}
		c.groups[key] = group
	} else {
		group.timer.Stop()
		group.superseded = append(group.superseded, group.event.entry)
	}
	group.event = event
	group.count++
	group.retrying = time.Time{}
	group.retries = 0
	wait := min(seconds(window), max(group.first.Add(seconds(longest)).Sub(now), 0))
	group.timer = time.AfterFunc(wait, func() { c.settle(key, group) })
	return true
}

// retryWait returns the next exponential backoff delay from retryBase, capped to the group's remaining coalesce_max_wait budget.
// It returns false once that deadline has elapsed or when the group has an empty key.
func retryWait(group *pending, now time.Time) (time.Duration, bool) {
	if group == nil || group.key == "" {
		return 0, false
	}
	longest := float64(webhooksconfig.CoalesceMaxWait)
	if group.event != nil && group.event.hook != nil && group.event.hook.Coalesce != nil && group.event.hook.Coalesce.MaxWait > 0 {
		longest = group.event.hook.Coalesce.MaxWait
	}
	if group.retrying.IsZero() {
		group.retrying = now
	}
	remaining := group.retrying.Add(seconds(longest)).Sub(now)
	if remaining <= 0 {
		return 0, false
	}
	delay := retryBase
	for range group.retries {
		if delay >= remaining || delay > remaining/2 {
			delay = remaining
			break
		}
		delay *= 2
	}
	delay = min(delay, remaining)
	group.retries++
	return delay, true
}

// retry re-inserts a settled group under its key to try again after the given delay.
// It returns false when the coalescer is stopping the group's profile or shutting down.
func (c *coalescer) retry(group *pending, after time.Duration) bool {
	if group == nil || group.key == "" {
		return false
	}
	profile := group.event.profile
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.stopping[""] > 0 || c.stopping[profile] > 0 {
		return false
	}
	if existing := c.groups[group.key]; existing != nil {
		// A newer event arrived for the same key while settling, so fold these entries into it.
		merged := make([]string, 0, len(group.superseded)+1+len(existing.superseded))
		merged = append(merged, group.superseded...)
		merged = append(merged, group.event.entry)
		merged = append(merged, existing.superseded...)
		existing.superseded = merged
		existing.count += group.count
		if group.first.Before(existing.first) {
			existing.first = group.first
		}
		return true
	}
	c.groups[group.key] = group
	group.timer = time.AfterFunc(after, func() { c.settle(group.key, group) })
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
	profile := group.event.profile
	c.running[profile]++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.running[profile] <= 1 {
			delete(c.running, profile)
		} else {
			c.running[profile]--
		}
		c.idle.Broadcast()
		c.mu.Unlock()
	}()
	c.settled(group)
}

// busy reports whether any settle callbacks are running for profile, or for any profile when empty. Caller holds c.mu.
func (c *coalescer) busy(profile string) bool {
	if profile == "" {
		return len(c.running) > 0
	}
	return c.running[profile] > 0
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
	if profile == "" {
		c.closed = true
	}
	c.stopping[profile]++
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
	c.mu.Lock()
	for c.busy(profile) {
		c.idle.Wait()
	}
	if c.stopping[profile] <= 1 {
		delete(c.stopping, profile)
	} else {
		c.stopping[profile]--
	}
	c.mu.Unlock()
}

// coalescedPrompt annotates prompt with the coalesced event count when multiple events arrived.
func coalescedPrompt(prompt string, count int) string {
	if count <= 1 {
		return prompt
	}
	return prompt + "\n\n" + strs.Count(count, "event") + " in the same group arrived close together. This is the newest event, and it represents " +
		"the earlier events."
}
