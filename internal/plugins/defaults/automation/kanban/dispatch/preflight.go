package dispatch

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// unready reports that the settings store could not serve an assignee's settings. It is an infrastructure failure, so the task is
// deferred without spending its retry budget.
type unready struct {
	profile string
	cause   error
}

func (e *unready) Error() string {
	return fmt.Sprintf("The settings of profile %s could not be loaded, so its worker was not started: %s.", e.profile,
		strings.TrimSuffix(strs.Line(e.cause.Error()), "."))
}

func (e *unready) Unwrap() error { return e.cause }

// preflight returns why the assignee's turn would refuse the claimed task for want of a model, so the refusal lands before a worker
// starts. It reads only the assignee's settings and the cached model catalog, and probes no credential or server. A task that names
// its own model always runs it. With no provider named the turn picks the profile's first usable one, a disabled provider hands the
// turn to the fallback models, and a self-hosted server may choose its own model, so all three are left to the turn. It returns an
// *unready error when the settings store cannot serve the assignee's settings, which defers even a task with its own model, while an
// unreadable settings file is left to the turn, which reports it.
func (d *Dispatcher) preflight(cfg *config.Config, slug string, task board.Task) (string, error) {
	if failure := cfg.Failed(false); failure != nil {
		if _, unreadable := errors.AsType[*config.ReadError](failure); unreadable {
			return "", nil
		}
		return "", &unready{profile: task.Assignee, cause: failure}
	}
	// A task with its own model runs it, and a profile whose replies take their models from another setting (such as an active mixture)
	// needs none.
	if strings.TrimSpace(task.Model) != "" || d.providers == nil || !d.host.NeedsModel(cfg) {
		return "", nil
	}
	providerKey, modelKey, ok := d.providers.Primary()
	if !ok || strings.TrimSpace(cfg.GetString(modelKey)) != "" {
		return "", nil
	}
	name := cmp.Or(strings.TrimSpace(task.Provider), strings.TrimSpace(cfg.GetString(providerKey)))
	if name == "" {
		return "", nil
	}
	instance, known := d.providers.Instance(cfg, name)
	switch {
	case !known:
		return unknownProviderWords(task, slug, name), nil
	case instance.Disabled, instance.Spec.Local, selfHosted(instance.Address.Read), selfHosted(instance.Spec.BaseURL):
		return "", nil
	case d.catalog != nil && d.catalog.Host().DefaultModel(cfg, instance) != "":
		return "", nil
	}
	return modellessWords(task, slug), nil
}

// Private-use host name suffixes that name a person's own server, beyond the hosts models.Local recognizes.
var ownSuffixes = []string{".localhost", ".localdomain", ".lan", ".home", ".home.arpa", ".internal", ".ts.net"}

// selfHosted reports whether base addresses a loopback, private-network, tailnet, or private-use host, whose server may answer a
// request that names no model.
func selfHosted(base string) bool {
	base = strings.TrimSpace(base)
	switch {
	case base == "":
		return false
	case models.Local(base):
		return true
	case !strings.Contains(base, "://"):
		base = "http://" + base
	}
	parsed, err := url.Parse(base)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	for _, suffix := range ownSuffixes {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// modellessWords explains a task refused because its assignee has no model, naming the task's own remedy first, then the profile's,
// and the unblock that re-runs the task once a failed start has blocked it.
func modellessWords(task board.Task, slug string) string {
	return fmt.Sprintf("No model is configured for profile %s. Pin one on this task with /kanban --board %s set-model %s <model>, or pick a "+
		"model for profile %s with /model, then run /kanban --board %s unblock %s if the task was blocked.", task.Assignee, slug, task.ID,
		task.Assignee, slug, task.ID)
}

// unknownProviderWords explains a task refused because the provider its turn would use is not in the assignee profile.
func unknownProviderWords(task board.Task, slug, name string) string {
	return fmt.Sprintf("Profile %s has no provider %s, so its worker cannot start. Add the provider to profile %s in /providers, or pin one "+
		"it has with /kanban --board %s set-model %s <model> --provider <id>, then run /kanban --board %s unblock %s if the task was blocked.",
		task.Assignee, name, task.Assignee, slug, task.ID, slug, task.ID)
}
