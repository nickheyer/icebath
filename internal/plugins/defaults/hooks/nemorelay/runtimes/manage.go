package runtimes

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// saying forwards package manager progress lines to say.
type saying struct {
	say func(line string)
}

func (s saying) Line(text string, _ packages.Tone) {
	if text = strings.TrimSpace(text); text != "" && s.say != nil {
		s.say(text)
	}
}

func (s saying) Status(string) {}

func (s saying) Live() bool { return false }

// Installed reports the runtime Python environment status and any platform restriction reason.
func (r *Runtimes) Installed() (packages.Standing, string) {
	pm := r.packages.Host()
	if pm == nil {
		return packages.Absent, "The package manager is not available in this build of icebath."
	}
	states, err := pm.ExtraStates()
	if err != nil {
		return packages.Absent, err.Error()
	}
	for _, state := range states {
		if state.Name == nemorelayconfig.Extra {
			return state.Standing, state.Unsupported
		}
	}
	return packages.Absent, "No feature in this build of icebath declares the NeMo Relay runtime."
}

// Install provisions the runtime Python environment if needed and returns its interpreter path.
func (r *Runtimes) Install(ctx context.Context, cfg *config.Config, say func(line string)) (string, error) {
	pm := r.packages.Host()
	if pm == nil {
		return "", errors.New("Cannot install the NeMo Relay runtime because no package manager is available.")
	}
	if standing, _ := r.Installed(); standing == packages.Current {
		if python, ok := pm.ExtraPython(nemorelayconfig.Extra); ok {
			return python, nil
		}
	}
	python, err := pm.ProvisionExtra(ctx, cfg, nemorelayconfig.Extra, saying{say: say})
	if err == nil {
		// One Python environment serves every profile, so each profile's standing moved.
		r.moved("")
	}
	return python, err
}

// Reinstall removes and reprovisions the runtime Python environment from pinned versions.
func (r *Runtimes) Reinstall(ctx context.Context, cfg *config.Config, say func(line string)) error {
	pm := r.packages.Host()
	if pm == nil {
		return errors.New("Cannot install the NeMo Relay runtime because no package manager is available.")
	}
	for _, h := range r.Hosts() {
		h.Stop(ctx, "runtime is being reinstalled")
	}
	if err := pm.RemoveExtra(ctx, nemorelayconfig.Extra); err != nil {
		r.moved("")
		return err
	}
	if _, err := pm.ProvisionExtra(ctx, cfg, nemorelayconfig.Extra, saying{say: say}); err != nil {
		r.moved("")
		return err
	}
	for _, h := range r.Hosts() {
		h.mu.Lock()
		h.phase, h.why, h.backoff, h.next = Stopped, "", 0, time.Time{}
		h.mu.Unlock()
	}
	r.moved("")
	return nil
}

// Switch enables or disables Relay for the profile, installing and starting the runtime when enabled.
func (r *Runtimes) Switch(ctx context.Context, cfg *config.Config, on bool, say func(line string)) error {
	if !on {
		if err := cfg.Set(nemorelayconfig.Enabled, false); err != nil {
			return err
		}
		if h := r.Host(cfg.Profile()); h != nil {
			h.Stop(ctx, "Relay was disabled for this profile")
		}
		return nil
	}
	if standing, unsupported := r.Installed(); standing == packages.Unsupported {
		return fmt.Errorf("Cannot install NeMo Relay on this machine: %s", strings.TrimSuffix(unsupported, ".")+".")
	}
	if say != nil {
		say(Warning)
	}
	if _, err := r.Install(ctx, cfg, say); err != nil {
		return err
	}
	if err := cfg.Set(nemorelayconfig.Enabled, true); err != nil {
		return err
	}
	h := r.Of(cfg)
	if h == nil {
		return errors.New("NeMo Relay is not enabled for this profile.")
	}
	h.mu.Lock()
	if h.phase == Broken {
		h.phase, h.why = Stopped, ""
	}
	h.mu.Unlock()
	if h.ready(ctx, cfg.GetDuration(nemorelayconfig.PluginTimeout)) == nil {
		standing := h.Standing()
		return fmt.Errorf("NeMo Relay is enabled, but the runtime failed to start: %s", strings.TrimSuffix(standing.Why, ".")+".")
	}
	if say != nil {
		standing := h.Standing()
		say(fmt.Sprintf("NeMo Relay %s is running for this profile on Python %s. %s", standing.Relay, standing.Python, Plugged(standing.Plugins)))
	}
	return nil
}

// Plugged formats a user-facing summary of plugin activation status.
func Plugged(activated bridge.Activated) string {
	switch activated.State {
	case bridge.Active:
		on, off := 0, 0
		for _, plugin := range activated.Plugins {
			switch plugin.State {
			case bridge.HeldLoaded:
				on++
			case bridge.HeldKeptOff:
				off++
			}
		}
		said := fmt.Sprintf("%d plugins active.", on)
		if on == 1 {
			said = "1 plugin active."
		}
		if off > 0 {
			said += fmt.Sprintf(" %s disabled.", strs.Count(off, "plugin"))
		}
		return said
	case bridge.Disabled:
		return "No plugins are enabled, so NeMo Relay records session scopes only."
	case bridge.Foreign:
		return "Another plugin host controls the configuration, so profile plugins are inactive."
	case bridge.Failed:
		return "Failed to activate plugins: " + strings.TrimSuffix(activated.Failure, ".") + "."
	case bridge.Refused:
		return "Contains a disabled plugin for this profile, so the runtime was rejected: " + strings.TrimSuffix(activated.Failure, ".") + "."
	}
	return "Plugins have not been activated since the runtime started."
}

// Validate checks the profile's plugins file (or provided TOML text) using the runtime without running plugins.
func (r *Runtimes) Validate(ctx context.Context, cfg *config.Config, text *string) (bridge.Validated, error) {
	h := r.Of(cfg)
	if h == nil {
		return bridge.Validated{}, errors.New("NeMo Relay is disabled for this profile. Enable it with /nemorelay on.")
	}
	child := h.ready(ctx, cfg.GetDuration(nemorelayconfig.PluginTimeout))
	if child == nil {
		return bridge.Validated{}, fmt.Errorf("The NeMo Relay runtime is not running: %s", strings.TrimSuffix(h.Standing().Why, ".")+".")
	}
	plugins, _ := Plugins(cfg)
	if text != nil {
		draft, err := os.CreateTemp("", "icebath-nemo-relay-*.toml")
		if err != nil {
			return bridge.Validated{}, err
		}
		defer os.Remove(draft.Name())
		if _, err := draft.WriteString(*text); err != nil {
			draft.Close()
			return bridge.Validated{}, err
		}
		if err := draft.Close(); err != nil {
			return bridge.Validated{}, err
		}
		plugins.File = draft.Name()
	}
	var validated bridge.Validated
	bounded, cancel := context.WithTimeout(ctx, cfg.GetDuration(nemorelayconfig.PluginTimeout))
	defer cancel()
	if err := child.Call(bounded, bridge.MethodValidate, plugins, &validated); err != nil {
		return bridge.Validated{}, err
	}
	return validated, nil
}

// Seen queries the running runtime for event counts and recent events, and reports false when no runtime runs.
func (r *Runtimes) Seen(ctx context.Context, cfg *config.Config) (bridge.Standing, bool) {
	h := r.Host(cfg.Profile())
	if h == nil {
		return bridge.Standing{}, false
	}
	child := h.alive()
	if child == nil {
		return bridge.Standing{}, false
	}
	var seen bridge.Standing
	bounded, cancel := context.WithTimeout(ctx, cfg.GetDuration(nemorelayconfig.ScopeTimeout))
	defer cancel()
	if err := child.Call(bounded, bridge.MethodStatus, map[string]any{}, &seen); err != nil {
		return bridge.Standing{}, false
	}
	return seen, true
}

// Keep keeps the plugin named name, a component kind or a dynamic plugin ID as Plugin.name gives it, out of the profile or lets it run
// again, for the next runtime start. Letting it run also takes aliases, the other names the disabled list may use for the same plugin,
// off the list.
func Keep(cfg *config.Config, name string, off bool, aliases ...string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("Name the plugin as /nemorelay plugins lists it: its component kind or its dynamic plugin ID.")
	}
	kept := slices.DeleteFunc(slices.Clone(cfg.GetStringSlice(nemorelayconfig.Off)), func(each string) bool {
		return each == name || !off && slices.Contains(aliases, each)
	})
	if off {
		kept = append(kept, name)
	}
	slices.Sort(kept)
	return cfg.Change(nemorelayconfig.Off, kept)
}

// Aliases returns the other names the disabled list of profile may use for the plugin named name: the manifest reference of a dynamic
// plugin named by its ID, or the ID of one named by its manifest reference, as the runtime last reported them.
func (r *Runtimes) Aliases(profile, name string) []string {
	h := r.Host(profile)
	if h == nil {
		return nil
	}
	h.mu.Lock()
	dynamic := h.activated.Report.Dynamic
	h.mu.Unlock()
	var out []string
	for _, plugin := range dynamic {
		if plugin.ID != name && plugin.Manifest != name {
			continue
		}
		for _, alias := range []string{plugin.ID, plugin.Manifest} {
			if alias != "" && alias != name && !slices.Contains(out, alias) {
				out = append(out, alias)
			}
		}
	}
	return out
}

// Log returns the runtime log path and the last N lines (or the full log if lines <= 0).
func Log(cfg *config.Config, lines int) (string, string, error) {
	path := LogPath(cfg)
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, "", nil
	}
	if err != nil {
		return path, "", err
	}
	defer file.Close()
	const most = 1 << 20
	if info, err := file.Stat(); err == nil && info.Size() > most {
		if _, err := file.Seek(info.Size()-most, io.SeekStart); err != nil {
			return path, "", err
		}
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return path, "", err
	}
	text := strings.TrimRight(string(data), "\n")
	if lines > 0 {
		all := strings.Split(text, "\n")
		if len(all) > lines {
			text = strings.Join(all[len(all)-lines:], "\n")
		}
	}
	return path, text, nil
}

// Text reads the profile's plugins file, returning an empty string if missing.
func Text(cfg *config.Config) (string, error) {
	data, err := os.ReadFile(PluginsFile(cfg))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return string(data), err
}

// Save validates text, writes the profile's plugins file if error-free, and restarts the runtime.
func (r *Runtimes) Save(ctx context.Context, cfg *config.Config, text string) (bridge.Validated, error) {
	validated, err := r.Validate(ctx, cfg, &text)
	if err != nil {
		return validated, err
	}
	var problems []string
	for _, diagnostic := range validated.Report.Config.Diagnostics {
		if diagnostic.Level == "error" {
			problems = append(problems, strs.Full(diagnostic.Message))
		}
	}
	if len(problems) > 0 {
		return validated, errors.New("The plugins file was not saved because NeMo Relay found errors in it. " + strings.Join(problems, " "))
	}
	if err := fsx.Write(PluginsFile(cfg), []byte(text), 0o600); err != nil {
		return validated, err
	}
	r.Apply(ctx, cfg)
	return validated, nil
}

// Apply restarts the profile's running runtime so changes to the plugins file or disabled list take effect.
func (r *Runtimes) Apply(ctx context.Context, cfg *config.Config) {
	h := r.Host(cfg.Profile())
	if h == nil || h.alive() == nil {
		return
	}
	if err := h.Restart(ctx); err != nil {
		h.fail("Failed to restart NeMo Relay with updated plugins: " + err.Error())
	}
}

// Verify checks installed runtime files against the wheel RECORD SHA-256 hashes.
func (r *Runtimes) Verify() ([]string, error) {
	python, ok := r.Python()
	if !ok {
		return nil, errors.New("The NeMo Relay runtime is not installed.")
	}
	venv := filepath.Dir(filepath.Dir(python))
	records, _ := filepath.Glob(filepath.Join(venv, "lib", "python*", "site-packages", "nemo_relay-*.dist-info", "RECORD"))
	windows, _ := filepath.Glob(filepath.Join(venv, "Lib", "site-packages", "nemo_relay-*.dist-info", "RECORD"))
	records = append(records, windows...)
	if len(records) == 0 {
		return nil, errors.New("The NeMo Relay runtime RECORD file is missing, so the installation is incomplete.")
	}
	file, err := os.Open(records[0])
	if err != nil {
		return nil, err
	}
	defer file.Close()
	site := filepath.Dir(filepath.Dir(records[0]))
	var wrong []string
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		fields := strings.Split(lines.Text(), ",")
		if len(fields) < 2 || !strings.HasPrefix(fields[1], "sha256=") {
			continue
		}
		path := filepath.Join(site, filepath.FromSlash(fields[0]))
		if !fsx.Inside(path, site) {
			continue
		}
		want := strings.TrimPrefix(fields[1], "sha256=")
		got, err := digest(path)
		switch {
		case err != nil:
			wrong = append(wrong, fields[0]+": "+err.Error())
		case got != want:
			wrong = append(wrong, fields[0]+": file contents changed since installation")
		}
	}
	return wrong, lines.Err()
}

// digest computes the unpadded URL-safe base64 SHA-256 hash expected by wheel RECORD files.
func digest(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(sum.Sum(nil)), nil
}
