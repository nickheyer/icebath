package auxiliary

import (
	"strings"
	"time"

	"github.com/spf13/cast"

	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
)

// settings holds resolved task configuration values for a call.
type settings struct {
	provider, model, effort string
	// Speed tier requested for the task, or empty for normal.
	speed string
	// Response and stream-stall timeouts after applying task minimums.
	timeout, stall time.Duration
	extra          map[string]any
	chain          []string
}

// settings resolves the effective settings for task, inheriting unset fields from its parent task.
func (c *Client) settings(task Task) settings {
	return c.resolve(task, 0)
}

func (c *Client) resolve(task Task, depth int) settings {
	stored := func(name string) (any, bool) {
		value := c.Config.Stored(task.Key(name))
		switch value := value.(type) {
		case nil:
			return nil, false
		case string:
			return value, strings.TrimSpace(value) != ""
		case []any:
			return value, len(value) > 0
		case map[string]any:
			return value, len(value) > 0
		}
		return value, cast.ToFloat64(value) != 0
	}
	base, inherits := Task{}, false
	if task.Inherit != "" && depth < 8 {
		base, inherits = c.Tasks.TaskOf(c.Config, task.Inherit)
	}
	var inherited settings
	if inherits {
		inherited = c.resolve(base, depth+1)
	}
	provider, _ := stored(auxiliaryconfig.Provider)
	_, pinnedModel := stored(auxiliaryconfig.Model)
	pinned := pinnedModel || provider != nil && cast.ToString(provider) != "" && cast.ToString(provider) != auxiliaryconfig.Auto
	// route returns the task's setting, falling back to the inherited value when unpinned, or the declared default.
	route := func(name, from string) string {
		if value, ok := stored(name); ok {
			return strings.TrimSpace(cast.ToString(c.Config.Expanded(value)))
		}
		if inherits && !pinned {
			return from
		}
		return strings.TrimSpace(c.Config.GetString(task.Key(name)))
	}
	// Remaining fields follow the parent task automatically via config declaration Follows links.
	s := settings{
		provider: route(auxiliaryconfig.Provider, inherited.provider),
		model:    route(auxiliaryconfig.Model, inherited.model),
		effort:   strings.ToLower(route(auxiliaryconfig.ReasoningEffort, inherited.effort)),
		speed:    strings.ToLower(strings.TrimSpace(c.Config.GetString(task.Key(auxiliaryconfig.Speed)))),
		timeout:  c.Config.GetDuration(task.Key(auxiliaryconfig.Timeout)),
		stall:    c.Config.GetDuration(task.Key(auxiliaryconfig.NoProgressTimeout)),
		extra:    cast.ToStringMap(c.Config.Get(task.Key(auxiliaryconfig.ExtraBody))),
		chain:    c.Config.GetStringSlice(task.Key(auxiliaryconfig.FallbackChain)),
	}
	// Apply default limits for unregistered tasks without declared config settings.
	if _, _, declared := c.Config.Setting(task.Key(auxiliaryconfig.Timeout)); !declared {
		s.timeout, s.stall = task.limit(), unsetStall
	}
	s.timeout = max(s.timeout, task.Least)
	// Inheriting tasks also inherit their parent task's timeout floor when Timeout is unset.
	if _, own := stored(auxiliaryconfig.Timeout); inherits && !own {
		s.timeout = max(s.timeout, inherited.timeout)
	}
	return s
}

// Timeout returns the effective response timeout for task, enforcing the task's minimum floor.
func (c *Client) Timeout(task string) time.Duration {
	return c.settings(c.task(task)).timeout
}

// explicit reports whether the task specifies a provider or model instead of automatic selection.
func (s settings) explicit() bool {
	return s.provider != "" && s.provider != auxiliaryconfig.Auto || s.model != ""
}
