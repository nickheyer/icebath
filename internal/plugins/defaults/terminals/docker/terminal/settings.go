package terminal

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	dockerconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

// What one container is made with, read from the profile's settings
type options struct {
	image string
	// The image was chosen, so a container on another one is replaced rather than kept
	pinned bool
	cpu    float64
	memory int
	disk   int
	// /root and /workspace are folders of the host kept between runs
	persistent bool
	// Key of the environment without the profile, what the container is labelled for
	task    string
	volumes []string
	forward []string
	env     map[string]string
	network bool
	asUser  bool
	extra   []string
	// A container is found again and reused rather than made again
	reuse  bool
	shm    string
	shared string
	snap   bool
	// The container serves one session only
	sessionScoped bool
	// What the settings gave, as the settings write it: what a log or a message says of the image, the volumes, the flags and the sizes
	said terminal.Said
}

// Options of a container for the environment kept under the task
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
	// The flags of the sizes a container is given and the folder it starts in, as they are passed and as the settings write them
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

// Whether the image setting was chosen, by the user or the variable that pins it, rather than left at icebath's default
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

// Text items of a list setting as they read for use: the list kept in the file, or the JSON list its variable holds or the items its text
// splits into by the setting's Split. Words, when given, learn each item as the settings write it. A value that is no list is refused as
// the settings write it, so no container is made on the default in its place. An item that is no text is left out and said so in the log,
// as it is written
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

// Table setting as names and values: the table kept in the file, each name as it is written, or the JSON object its variable holds. A
// value that is no table is refused as the settings write it, so no container is made on the default in its place
func table(cfg *config.Config, key string) (map[string]any, error) {
	if err := untaken(cfg, key); err != nil {
		return nil, err
	}
	if value, ok := cfg.Get(key).(map[string]any); ok {
		return value, nil
	}
	return map[string]any{}, nil
}

// Refusal of a list or table setting whose source holds a value the setting can't take, nil for one it takes. A blank text holds nothing,
// so the setting's empty default stands for it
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

// Refusal of a list or table setting whose value is neither, naming it by its title and saying its value as the source that holds it
// writes it, never with the value of a variable it names
func malformed(cfg *config.Config, key string) error {
	title, held := key, cfg.Written(key)
	if _, setting, ok := cfg.Setting(key); ok {
		title, held = cmp.Or(setting.Title, key), cfg.Deciding(setting)
	}
	return fmt.Errorf("%s is set to %q, which is not a list or a table. Change it on the Docker page of /sandbox.", title,
		fmt.Sprint(held))
}

// Forwarded variable names that are variable names, once each, one that is not said in the log as the settings write it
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

// Variables set inside the container, those with names or values that can't be variables left out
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
