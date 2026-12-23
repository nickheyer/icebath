package terminal

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	dockerconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

// networkKind selects how a Docker container connects to the network.
type networkKind int

const (
	// networkOn uses Docker's default bridge network.
	networkOn networkKind = iota
	// networkNone disables all container networking (--network=none).
	networkNone
	// networkProxyOnly attaches the container only to the internal egress network.
	networkProxyOnly
)

// options stores resolved container settings for a profile.
type options struct {
	image string
	// Replace containers running a different image.
	pinned bool
	cpu    float64
	memory int
	disk   int
	// Mount /root and /workspace as persistent host directories.
	persistent bool
	// Task ID without profile prefix, used in container labels.
	task    string
	volumes []string
	forward []string
	env     map[string]string
	network bool
	// Attach the container only to the internal proxy egress network.
	proxyOnly bool
	asUser    bool
	extra     []string
	// Reuse existing containers instead of creating new ones.
	reuse  bool
	shm    string
	shared string
	snap   bool
	// Container serves a single non-persistent session.
	sessionScoped bool
	// Unexpanded setting values mapped to their expanded forms for display.
	said terminal.Said
}

// networkKind returns the container network isolation mode from Network and Required key proxy settings.
func (o *options) networkKind() networkKind {
	switch {
	case !o.network:
		return networkNone
	case o.proxyOnly:
		return networkProxyOnly
	default:
		return networkOn
	}
}

// readOptions resolves Docker container options from profile configuration.
func readOptions(cfg *config.Config, task string) (*options, error) {
	resources, err := terminal.SandboxResources(cfg)
	if err != nil {
		return nil, err
	}
	words := terminal.Said{}
	volumes, err := list(cfg, dockerconfig.Volumes, words)
	if err != nil {
		return nil, err
	}
	forward, err := list(cfg, dockerconfig.ForwardEnv, words)
	if err != nil {
		return nil, err
	}
	env, err := table(cfg, dockerconfig.Env)
	if err != nil {
		return nil, err
	}
	extra, err := list(cfg, dockerconfig.ExtraArgs, words)
	if err != nil {
		return nil, err
	}
	// Map expanded resource and working directory flags back to unexpanded config expressions.
	words.Add([]string{strconv.FormatFloat(resources.CPU, 'f', -1, 64), fmt.Sprintf("%dm", resources.Memory),
		fmt.Sprintf("size=%dm", resources.Disk)}, []string{terminal.Written(cfg, terminalconfig.ContainerCPU),
		terminal.Written(cfg, terminalconfig.ContainerMemory) + "m", "size=" + terminal.Written(cfg, terminalconfig.ContainerDisk) + "m"})
	words.Text(cfg, terminalconfig.Cwd)
	o := &options{
		image:      words.Text(cfg, dockerconfig.Image),
		pinned:     pinned(cfg),
		cpu:        resources.CPU,
		memory:     resources.Memory,
		disk:       resources.Disk,
		persistent: resources.Persistent,
		task:       cmp.Or(task, "default"),
		volumes:    volumes,
		forward:    forwardNames(forward, words),
		env:        variables(env),
		network:    cfg.GetBool(dockerconfig.Network),
		asUser:     cfg.GetBool(dockerconfig.RunAsHostUser),
		extra:      extra,
		reuse:      cfg.GetBool(dockerconfig.PersistAcrossProcesses),
		shm:        words.Text(cfg, dockerconfig.ShmSize),
		shared:     words.Text(cfg, dockerconfig.SharedContainerKey),
		snap:       cfg.GetBool(dockerconfig.SnapCompat),
		said:       words,
	}
	o.sessionScoped = !o.persistent && o.task != "default"
	if o.sessionScoped {
		o.reuse = false
	}
	return o, nil
}

// pinned reports whether the image was explicitly configured or pinned.
func pinned(cfg *config.Config) bool {
	if cfg.GetBool(dockerconfig.ImagePinned) {
		return true
	}
	_, setting, ok := cfg.Setting(dockerconfig.Image)
	if !ok {
		return false
	}
	source, _ := cfg.Source(setting)
	return source != config.FromDefault
}

// list reads string items from a list setting, records unexpanded forms in words, and rejects non-list values.
func list(cfg *config.Config, key string, words terminal.Said) ([]string, error) {
	if err := untaken(cfg, key); err != nil {
		return nil, err
	}
	held := cfg.Items(key)
	for _, item := range held {
		if _, isText := item.Raw.(string); !isText && item.Raw != nil {
			log.Warn().Str("entry", fmt.Sprint(item.Raw)).Msg("Ignoring non-string " + key + " entry")
		}
	}
	if words == nil {
		words = terminal.Said{}
	}
	return words.Items(held), nil
}

// table reads a map setting and rejects non-map values.
func table(cfg *config.Config, key string) (map[string]any, error) {
	if err := untaken(cfg, key); err != nil {
		return nil, err
	}
	if value, ok := cfg.Get(key).(map[string]any); ok {
		return value, nil
	}
	return map[string]any{}, nil
}

// untaken checks whether a setting has an invalid non-blank source value.
func untaken(cfg *config.Config, key string) error {
	_, setting, ok := cfg.Setting(key)
	if !ok || !cfg.Untaken(setting) {
		return nil
	}
	if text, isText := cfg.Deciding(setting).(string); isText && strings.TrimSpace(text) == "" {
		return nil
	}
	return malformed(cfg, key)
}

// malformed formats an error for a list or table setting using its title and raw source value.
func malformed(cfg *config.Config, key string) error {
	title, held := key, cfg.Written(key)
	if _, setting, ok := cfg.Setting(key); ok {
		title, held = cmp.Or(setting.Title, key), cfg.Deciding(setting)
	}
	return fmt.Errorf("%s is set to %q, which is not a list or a table. Change it in the Docker settings of /sandbox.", title,
		fmt.Sprint(held))
}

// forwardNames filters and deduplicates valid environment variable names, logging invalid raw entries.
func forwardNames(raw []string, words terminal.Said) []string {
	var out []string
	for _, entry := range raw {
		name := strings.TrimSpace(entry)
		switch {
		case name == "":
		case !terminal.VariableName(name):
			log.Warn().Str("entry", words.Say(entry)).Msg("Ignoring invalid " + dockerconfig.ForwardEnv + " entry")
		case !slices.Contains(out, name):
			out = append(out, name)
		}
	}
	return out
}

// variables converts configured container environment entries to strings, skipping invalid keys or values.
func variables(raw map[string]any) map[string]string {
	out := map[string]string{}
	for key, value := range raw {
		name := strings.TrimSpace(key)
		if !terminal.VariableName(name) {
			log.Warn().Str("key", key).Msg("Ignoring invalid " + dockerconfig.Env + " key")
			continue
		}
		switch v := value.(type) {
		case string:
			out[name] = v
		case bool, int, int64, float64, json.Number:
			out[name] = fmt.Sprint(v)
		default:
			log.Warn().Str("key", name).Str("type", fmt.Sprintf("%T", value)).Msg("Ignoring non-string " + dockerconfig.Env + " value")
		}
	}
	return out
}
