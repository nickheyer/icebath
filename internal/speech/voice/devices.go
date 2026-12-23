package voice

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/speech/portaudio"
	"github.com/lotekrelay/icebath/v2/pkg/audio"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
)

// AudioDevice is a microphone or a speaker of this computer and the value a device setting stores for it.
type AudioDevice struct {
	Name, Host string
	// Default is true for the system default device of its direction
	Default bool
	// Value is the device name, qualified with its host API when several devices share the name
	Value string
	// Index is the PortAudio device index
	Index int
}

// Microphones returns the input devices of this computer in system order.
func Microphones() ([]AudioDevice, error) {
	return listed(portaudio.Input)
}

// Speakers returns the output devices of this computer in system order.
func Speakers() ([]AudioDevice, error) {
	return listed(portaudio.Output)
}

// listed returns the devices of direction dir.
func listed(dir portaudio.Direction) ([]AudioDevice, error) {
	pa, err := portaudio.Open()
	if err != nil {
		if p := audio.CaptureMissing(); p != nil {
			return nil, errors.New(p.Sentence())
		}
		return nil, err
	}
	devices, err := pa.Devices()
	if err != nil {
		return nil, err
	}
	fallback := -1
	if d, err := pa.Device(nil, dir); err == nil {
		fallback = d.Index
	}
	names := map[string]int{}
	var out []AudioDevice
	for _, d := range devices {
		if dir == portaudio.Input && d.MaxInputChannels < 1 || dir == portaudio.Output && d.MaxOutputChannels < 1 {
			continue
		}
		host := ""
		if api, err := pa.HostAPI(d.HostAPI); err == nil {
			host = api.Name
		}
		names[d.Name]++
		out = append(out, AudioDevice{Name: d.Name, Host: host, Default: d.Index == fallback, Value: d.Name, Index: d.Index})
	}
	for i, m := range out {
		if names[m.Name] > 1 && m.Host != "" {
			out[i].Value = m.Name + ", " + m.Host
		}
	}
	return out, nil
}

// Selection is the device a device setting picks among the listed ones, and what may be wrong with the setting.
type Selection struct {
	// At is the position of the picked device in the list, or -1 when the setting picks none of them
	At int
	// Warning says why the setting may not pick what the user meant, or is empty
	Warning string
}

// Select resolves the selector held, as PortAudio resolves it, against the listed devices. written is the setting's value as stored,
// which the warnings quote, title names the setting, and needs says what requires a valid device.
func Select(found []AudioDevice, held, written, title, needs string) Selection {
	held = strings.TrimSpace(held)
	written = strings.TrimSpace(written)
	if written == "" {
		written = held
	}
	if held == "" {
		for i, d := range found {
			if d.Default {
				return Selection{At: i}
			}
		}
		return Selection{At: -1}
	}
	if index, err := strconv.Atoi(held); err == nil {
		at := -1
		for i, d := range found {
			if d.Index == index {
				at = i
			}
		}
		return Selection{At: at, Warning: "The " + title + " setting uses device index " + written + ", which changes when devices come " +
			"and go. Set it to a device name from the list."}
	}
	words := strings.Fields(strings.ToLower(held))
	var hits, exact []int
	for i, d := range found {
		rest, all := strings.ToLower(d.Name+", "+d.Host), true
		for _, word := range words {
			at := strings.Index(rest, word)
			if at < 0 {
				all = false
				break
			}
			rest = rest[at+len(word):]
		}
		if !all {
			continue
		}
		hits = append(hits, i)
		if strings.EqualFold(d.Name, held) {
			exact = append(exact, i)
		}
	}
	switch {
	case len(hits) == 1:
		return Selection{At: hits[0]}
	case len(exact) == 1:
		return Selection{At: exact[0]}
	case len(hits) == 0:
		return Selection{At: -1, Warning: "The " + title + " setting is “" + written + "”, which does not match any listed device. " + needs +
			" requires a valid device."}
	}
	return Selection{At: -1, Warning: "The " + title + " setting “" + written + "” matches " + strconv.Itoa(len(hits)) +
		" devices. Set it to an exact device name from the list."}
}

// selector parses a device setting into a PortAudio selector: nil for the system default, a device index, or a name.
func selector(text string) any {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if index, err := strconv.Atoi(text); err == nil {
		return index
	}
	return text
}

// Device describes an audio device resolved from a selector.
type Device struct {
	Selector  any
	Error     string
	Name      string
	Channels  int
	Rate      float64
	HostIndex int
	HostAPI   string
}

// Text returns the device selector as text: an index, a name, "client", or empty for the system default.
func (d Device) Text() string {
	if d.Selector == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(d.Selector))
}

// describe inspects the device of direction dir that selector picks, opening PortAudio when pa is nil.
func describe(selector any, dir portaudio.Direction, pa *portaudio.Audio) Device {
	d := Device{Selector: selector}
	var a portaudio.Audio
	if pa != nil {
		a = *pa
	} else {
		var err error
		if a, err = portaudio.Open(); err != nil {
			d.Error = err.Error()
			return d
		}
	}
	info, err := a.Device(selector, dir)
	if err != nil {
		d.Error = err.Error()
		return d
	}
	d.Name, d.Rate, d.HostIndex = info.Name, info.DefaultSampleRate, info.HostAPI
	d.Channels = info.MaxInputChannels
	if dir == portaudio.Output {
		d.Channels = info.MaxOutputChannels
	}
	if host, err := a.HostAPI(info.HostAPI); err == nil {
		d.HostAPI = host.Name
	}
	return d
}

// Microphone resolves the microphone a device setting holds.
func Microphone(setting string) Device {
	return describe(selector(setting), portaudio.Input, nil)
}

// Speaker resolves the speaker a device setting holds.
func Speaker(setting string) Device {
	return describe(selector(setting), portaudio.Output, nil)
}

// InputDevice returns the proto form of a resolved microphone.
func (d Device) InputDevice() *speechv1.InputDevice {
	return &speechv1.InputDevice{Selector: d.Text(), Name: d.Name, Host: d.HostAPI, Channels: int32(d.Channels), Rate: d.Rate, Error: d.Error}
}

// OutputDevice returns the proto form of a resolved speaker.
func (d Device) OutputDevice() *speechv1.OutputDevice {
	return &speechv1.OutputDevice{Selector: d.Text(), Name: d.Name, Host: d.HostAPI, Channels: int32(d.Channels), Rate: d.Rate, Error: d.Error}
}

// Fix returns the sentence that fixes hindrance h of a voice or a recognizer. command is the slash command that picks that kind of
// service, such as /speech or /recognition.
func Fix(h *speechv1.Hindrance, command string) string {
	other := ", or pick another service with " + command + " <service>."
	switch h.GetLack() {
	case speechv1.Lack_LACK_INSTALL:
		if install := h.GetInstall(); install != "" {
			return "Install it with " + install + other
		}
		return "Install what it needs with /programs install <program>" + other
	case speechv1.Lack_LACK_KEY:
		return "Add its API key in the settings of your icebath client" + other
	case speechv1.Lack_LACK_SIGN_IN:
		return "Sign in to its provider from your icebath client" + other
	case speechv1.Lack_LACK_PROGRAM:
		return "Install it with " + h.GetInstall() + "."
	case speechv1.Lack_LACK_BUILD:
		return "Pick another service with " + command + " <service>."
	case speechv1.Lack_LACK_SETUP:
		return "Set it up in the settings of your icebath client" + other
	case speechv1.Lack_LACK_SWITCH:
		if command == "/recognition" {
			return "Turn it on with /recognition on."
		}
		return "Turn it on in the settings of your icebath client."
	case speechv1.Lack_LACK_SERVICE:
		return "Pick a service with " + command + " <service>."
	}
	return ""
}
