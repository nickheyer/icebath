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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Where the steps of an install are said: each line a person reads
type saying struct {
	say func(line string)
}

func (s saying) Line(text string, _ packages.Tone) {
	if text = strings.TrimSpace(text); text != "" && s.say != nil {
		s.say(text)
	}
}

func (s saying) Status(string) {}

func (s saying) Terminal() (bool, int) { return false, 0 }

// How the Python set of the runtime stands on this computer, and why it can't be installed here, empty when it can
func (r *Runtimes) Installed() (packages.Standing, string) {
	pm := r.packages.Host()
	if pm == nil {
		return packages.Absent, "The package manager is not part of this icebath."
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
	return packages.Absent, "No feature of this icebath declares the NeMo Relay runtime."
}

// Installs the Python set of the runtime when it is not, each step said: the interpreter of its environment
func (r *Runtimes) Install(ctx context.Context, cfg *config.Config, say func(line string)) (string, error) {
	pm := r.packages.Host()
	if pm == nil {
		return "", errors.New("This icebath has no package manager, so the NeMo Relay runtime can't be installed.")
	}
	if standing, _ := r.Installed(); standing == packages.Current {
		if python, ok := pm.ExtraPython(nemorelayconfig.Extra); ok {
			return python, nil
		}
	}
	return pm.ProvisionExtra(ctx, cfg, nemorelayconfig.Extra, saying{say: say})
}

// Installs the Python set of the runtime again from its pins, each step said, the runtimes running on it started again on the new one
func (r *Runtimes) Reinstall(ctx context.Context, cfg *config.Config, say func(line string)) error {
	pm := r.packages.Host()
	if pm == nil {
		return errors.New("This icebath has no package manager, so the NeMo Relay runtime can't be installed.")
	}
	for _, h := range r.Hosts() {
		h.Stop(ctx, "its runtime is being installed again")
	}
	if err := pm.RemoveExtra(ctx, nemorelayconfig.Extra); err != nil {
		return err
	}
	if _, err := pm.ProvisionExtra(ctx, cfg, nemorelayconfig.Extra, saying{say: say}); err != nil {
		return err
	}
	for _, h := range r.Hosts() {
		h.mu.Lock()
		h.phase, h.why, h.backoff, h.next = Stopped, "", 0, time.Time{}
		h.mu.Unlock()
	}
	return nil
}

// Turns Relay on for the profile, its runtime installed first with each step said and started with the profile's plugins; or off, its
// runtime stopped. Refused with words where the runtime can't be installed. The switch is written as it is, past the guard of its key,
// which runs this
func (r *Runtimes) Switch(ctx context.Context, cfg *config.Config, on bool, say func(line string)) error {
	if !on {
		if err := cfg.Set(nemorelayconfig.Enabled, false); err != nil {
			return err
		}
		if h := r.Host(cfg.Profile()); h != nil {
			h.Stop(ctx, "Relay was turned off for the profile")
		}
		return nil
	}
	if standing, unsupported := r.Installed(); standing == packages.Unsupported {
		return fmt.Errorf("NeMo Relay can't be installed on this computer: %s", strings.TrimSuffix(unsupported, ".")+".")
	}
	if say != nil {
		say("NeMo Relay plugins are code you choose. They see every prompt, reply and tool call of this profile, and can change them.")
	}
	if _, err := r.Install(ctx, cfg, say); err != nil {
		return err
	}
	if err := cfg.Set(nemorelayconfig.Enabled, true); err != nil {
		return err
	}
	h := r.Of(cfg)
	if h == nil {
		return errors.New("NeMo Relay is not on for this profile.")
	}
	h.mu.Lock()
	if h.phase == Broken {
		h.phase, h.why = Stopped, ""
	}
	h.mu.Unlock()
	if h.ready(ctx, cfg.GetDuration(nemorelayconfig.PluginTimeout)) == nil {
		standing := h.Standing()
		return fmt.Errorf("NeMo Relay is on, and its runtime did not start: %s", strings.TrimSuffix(standing.Why, ".")+".")
	}
	if say != nil {
		standing := h.Standing()
		say(fmt.Sprintf("NeMo Relay %s runs for this profile on Python %s. %s", standing.Relay, standing.Python, Plugged(standing.Plugins)))
	}
	return nil
}

// What a person reads of the plugins' activation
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
		said := fmt.Sprintf("%d plugins run.", on)
		if on == 1 {
			said = "One plugin runs."
		}
		if off > 0 {
			said += fmt.Sprintf(" %s kept off.", strs.Count(off, "plugin"))
		}
		return said
	case bridge.Disabled:
		return "No plugin is on, so it records scopes alone."
	case bridge.Foreign:
		return "Another plugin host holds its configuration, so no plugin of this profile runs."
	case bridge.Failed:
		return "Its plugins could not be activated: " + strings.TrimSuffix(activated.Failure, ".") + "."
	case bridge.Refused:
		return "It holds a plugin kept off for this profile, so it is not used: " + strings.TrimSuffix(activated.Failure, ".") + "."
	}
	return "Its plugins were not activated since it started."
}

// What the plugins of the profile's file resolve to, read by the runtime without running any plugin: of the file as it is, or of the text
// given in its place
func (r *Runtimes) Validate(ctx context.Context, cfg *config.Config, text *string) (bridge.Validated, error) {
	h := r.Of(cfg)
	if h == nil {
		return bridge.Validated{}, errors.New("NeMo Relay is off for this profile. Turn it on with /nemorelay on.")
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

// What the runtime of the profile saw since it started: the events its plugins saw by kind and the latest of them; false while none runs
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

// Keeps a plugin of the file off for the profile, or lets it run again: activated again at the next turn
func Keep(cfg *config.Config, kind string, off bool) error {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return errors.New("Name the plugin as the plugins file names it: a kind, or a dynamic plugin's id.")
	}
	kept := slices.DeleteFunc(slices.Clone(cfg.GetStringSlice(nemorelayconfig.Off)), func(each string) bool { return each == kind })
	if off {
		kept = append(kept, kind)
	}
	slices.Sort(kept)
	return cfg.Change(nemorelayconfig.Off, kept)
}

// The last lines of the log of the profile's runtime, every line for zero: its path and text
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

// Text of the profile's plugins file, empty when there is none
func Text(cfg *config.Config) (string, error) {
	data, err := os.ReadFile(PluginsFile(cfg))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return string(data), err
}

// Writes the profile's plugins file once the runtime read the text without an error, the plugins activated again from it at the next
// turn: what the runtime found of it
func (r *Runtimes) Save(ctx context.Context, cfg *config.Config, text string) (bridge.Validated, error) {
	validated, err := r.Validate(ctx, cfg, &text)
	if err != nil {
		return validated, err
	}
	var problems []string
	for _, diagnostic := range validated.Report.Config.Diagnostics {
		if diagnostic.Level == "error" {
			problems = append(problems, diagnostic.Message)
		}
	}
	if len(problems) > 0 {
		return validated, fmt.Errorf("The plugins file was not saved, as NeMo Relay can't use it: %s", strings.Join(problems, "; "))
	}
	if err := fsx.Write(PluginsFile(cfg), []byte(text), 0o600); err != nil {
		return validated, err
	}
	r.Apply(ctx, cfg)
	return validated, nil
}

// Starts the profile's runtime again when it runs, so a change of its plugins file or of the plugins kept off holds at once: a plugin kept
// off leaves, and a plugin new to the file is checked as every plugin is at a start
func (r *Runtimes) Apply(ctx context.Context, cfg *config.Config) {
	h := r.Host(cfg.Profile())
	if h == nil || h.alive() == nil {
		return
	}
	if err := h.Restart(ctx); err != nil {
		h.fail("NeMo Relay did not start again with the changed plugins: " + err.Error())
	}
}

// Files of the installed runtime whose contents are not what its install recorded, each with why, by the hashes of the record the wheel
// carries; an error when the runtime is not installed or its record can't be read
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
		return nil, errors.New("The record of the files of the NeMo Relay runtime is missing, so it is not installed whole.")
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
			wrong = append(wrong, fields[0]+": its contents changed since it was installed")
		}
	}
	return wrong, lines.Err()
}

// sha256 of a file as a wheel's record writes it: base64 for addresses without padding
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
