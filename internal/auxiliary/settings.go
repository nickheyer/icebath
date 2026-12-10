package auxiliary

import (
	"strings"
	"time"

	"github.com/spf13/cast"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
)

// Settings of a task as they apply to a call, each read for use
type settings struct {
	provider, model, effort string
	// Word of the speed tier the job asks for, empty for normal
	speed string
	// How long a call may go without output, the task's floor applied, and once the reply started
	timeout, stall time.Duration
	extra          map[string]any
	chain          []string
}

// Settings of the task, those it leaves unset taken from the task it inherits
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
	// route returns the task's own setting, otherwise the inherited one, otherwise the declared default.
	route := func(name, from string) string {
		if value, ok := stored(name); ok {
			return strings.TrimSpace(cast.ToString(c.Config.Expanded(value)))
		}
		if inherits && !pinned {
			return from
		}
		return strings.TrimSpace(c.Config.GetString(task.Key(name)))
	}
	// The other settings follow the base task's by their declarations, so the getters give them in force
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
	// An undeclared task has no settings, so it gets the default limits
	if _, _, declared := c.Config.Setting(task.Key(auxiliaryconfig.Timeout)); !declared {
		s.timeout, s.stall = task.limit(), unsetStall
	}
	s.timeout = max(s.timeout, task.Least)
	// A time limit that follows the base task's setting keeps the base's floor too
	if _, own := stored(auxiliaryconfig.Timeout); inherits && !own {
		s.timeout = max(s.timeout, inherited.timeout)
	}
	return s
}

// Timeout returns how long a call of the task may go without output when the caller names no time of its own: the task's setting, never
// below the floor the task declares
func (c *Client) Timeout(task string) time.Duration {
	return c.settings(c.task(task)).timeout
}

// Whether the task names its own route rather than leaving the choice to icebath
func (s settings) explicit() bool {
	return s.provider != "" && s.provider != auxiliaryconfig.Auto || s.model != ""
}
