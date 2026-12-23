package server

import (
	"context"
	"crypto/sha256"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// envSeen remembers a digest of every .env value last reported per profile, so a reload can count what changed without keeping a secret.
type envSeen struct {
	mu       sync.Mutex
	profiles map[string]map[string][sha256.Size]byte
}

// changed records values as the profile's reported .env and returns how many variables changed, appeared, or disappeared since the
// last report. The first report of a profile counts nothing.
func (e *envSeen) changed(profile string, values map[string]string) int {
	now := make(map[string][sha256.Size]byte, len(values))
	for name, value := range values {
		now[name] = sha256.Sum256([]byte(value))
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	before, known := e.profiles[profile]
	if e.profiles == nil {
		e.profiles = map[string]map[string][sha256.Size]byte{}
	}
	e.profiles[profile] = now
	if !known {
		return 0
	}
	count := 0
	for name, digest := range now {
		if was, had := before[name]; !had || was != digest {
			count++
		}
	}
	for name := range before {
		if _, kept := now[name]; !kept {
			count++
		}
	}
	return count
}

// Reload reports the profile's currently loaded .env variable names.
func (a *Agent) Reload(_ context.Context, id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	return a.ReloadEnv(a.settings(r)).GetSaid(), nil
}

// ReloadEnv reads the profile's .env file as it is on disk and reports the names it sets and how many changed since the last report.
// The settings layer follows the file on its own, so every later command and tool call already uses what this returns.
func (a *Agent) ReloadEnv(settings *config.Config) *agentv1.ReloadEnvResponse {
	path := settings.EnvPath()
	if away := settings.Away(); away != nil {
		return &agentv1.ReloadEnvResponse{Path: path, Said: away.Keys()}
	}
	values := settings.Dotenv()
	names := slices.Sorted(maps.Keys(values))
	out := &agentv1.ReloadEnvResponse{Path: path, Names: names, Updated: int32(a.contract.envs.changed(settings.Profile(), values))}
	if len(names) == 0 {
		out.Said = "The profile's .env at `" + path + "` has no variables. icebath reloads it whenever it changes."
		return out
	}
	out.Said = "The profile's .env at `" + path + "` sets " + strs.Count(len(names), "variable") + ": `" + strings.Join(names, "`, `") +
		"`. icebath reloads it whenever it changes, so the next command or tool call uses the updated values."
	if out.Updated > 0 {
		out.Said += " " + strs.Capital(strs.Count(int(out.Updated), "variable")) + " changed since it was last reported."
	}
	return out
}
