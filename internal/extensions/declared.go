package extensions

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions/apps"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// answerWait bounds the MCP initialize request a validation sends to a running application.
const answerWait = 3 * time.Second

// appGate answers the skills host which desktop applications the MCP servers of a profile's active extensions declare, and whether each
// is offerable on this computer, so a skill that names one under requires_apps shows only where its application is.
type appGate struct {
	host *Extensions
}

// Ships reports that the gate returns no sources of any kind, since it only judges applications.
func (appGate) Ships(skills.Kind) bool { return false }

// Sources returns no skills: the gate only judges applications.
func (appGate) Sources(*config.Config) []skills.Source { return nil }

// App reports whether name, the name of an MCP server or of the extension that brings it, declares an application in cfg's profile, and
// whether every application so declared is installed, new enough and on a supported system and GPU here.
func (g appGate) App(cfg *config.Config, name string) (declared, offerable bool) {
	if cfg == nil {
		return false, false
	}
	for _, e := range g.host.Active(cfg) {
		if e.Manifest == nil {
			continue
		}
		for _, server := range slices.Sorted(maps.Keys(e.Manifest.Servers)) {
			if server != name && e.Name != name {
				continue
			}
			d, err := e.Manifest.Servers[server].Declaration(server)
			if err != nil || d.Apps == nil {
				continue
			}
			if !d.Availability().Offerable() {
				return true, false
			}
			declared = true
		}
	}
	return declared, declared
}

// unavailable returns why a portable package cannot be installed on this computer: the sentence of the first MCP server whose declared
// application is missing, too old, or on an operating system or GPU it does not support, or "" when every one is offerable.
func (m *Manifest) unavailable() string {
	if !m.Portable {
		return ""
	}
	title := cmp.Or(m.Title, m.Name)
	for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
		d, err := m.Servers[name].Declaration(name)
		if err != nil || !d.Declared() {
			continue
		}
		if a := d.Availability(); !a.Offerable() {
			return d.Describe(title, apps.Status{State: problemOf(a), Availability: a})
		}
	}
	return ""
}

// problemOf returns the status state an availability that is not offerable stands for.
func problemOf(a apps.Availability) string {
	if a.State == apps.UnsupportedOS {
		return apps.Missing
	}
	return a.State
}

// availabilityLines describes, for a validation report, how each MCP server's declared application stands on this computer.
func (m *Manifest) availabilityLines() []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
		d, err := m.Servers[name].Declaration(name)
		if err != nil || !d.Declared() {
			continue
		}
		a := d.Availability()
		line := fmt.Sprintf("MCP server %s: %s", name, a.State)
		if a.Version != "" {
			line += ", version " + a.Version
		}
		if a.Path != "" {
			line += ", at " + a.Path
		}
		out = append(out, line+".")
	}
	return out
}

// liveLines describes, for a validation report, whether the running application of each MCP server that names a runtime file answers
// MCP at the loopback address that file names. env supplies the proxy settings the request bypasses.
func (m *Manifest) liveLines(ctx context.Context, env httpx.Env) []string {
	title := cmp.Or(m.Title, m.Name)
	var out []string
	for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
		d, err := m.Servers[name].Declaration(name)
		if err != nil || d.Liveness().Kind != apps.ServerJSON {
			continue
		}
		st := d.Status()
		switch {
		case st.State != "":
			out = append(out, fmt.Sprintf("MCP server %s: %s", name, d.Describe(title, st)))
		case apps.Answering(ctx, env, st.Endpoint, answerWait):
			out = append(out, fmt.Sprintf("MCP server %s: the running application answers at %s.", name, st.Endpoint.URL))
		default:
			out = append(out, fmt.Sprintf("MCP server %s: the running application does not answer at %s.", name, st.Endpoint.URL))
		}
	}
	return out
}
