// Package app draws the Voice page in the settings menu: voice input and spoken replies, and the Speech to text, Text to speech and
// wake word pages with their services, listeners, setup and options.
package app

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/speech/voice"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1/packagesv1connect"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

const (
	// Voice is the Voice page and its settings menu area
	Voice = "voice"
	// RecordAction is the key action that starts and stops a recording. The Voice page shows the key, and Keyboard shortcuts changes it
	RecordAction = "tui.voice"
)

// The word after the profile in the Voice argument picks where the Voice page opens
const (
	// On Voice input, saying how to talk once it is on
	AtInput = "input"
	// On Text to speech, under the line that says what keeps replies from being read aloud
	AtSpeaking = "speaking"
	// The Speech to text page
	AtRecognition = "recognition"
	// The Text to speech page
	AtSpeech = "speech"
	// The wake word page
	AtWake = "wake"
	// The wake word page after the user turns the wake word on with a step missing: the cursor sits on the row for that step, with a
	// note on what to do first
	AtWakeOn = "wake-on"
)

// keysScreen is the keyboard shortcuts screen, where the user changes the record key.
const keysScreen = "keys"

// Screen returns the Voice page as the screen for its settings area. It uses the speech service on conn, the speech on this machine in
// sp, and this app's voice input in mode, with a wake word that listens for the profile that mode follows.
func Screen(conn *connect.Client, sp *speech.Speech, mode *voice.Mode) tui.Screen {
	service := speechv1connect.NewSpeechServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	packages := packagesv1connect.NewPackageServiceClient(conn)
	return tui.Screen{
		ID:    Voice,
		Group: tui.GroupVoice,
		Order: 10,
		Title: "Voice",
		Short: "Talk to the agent and hear its replies",
		Area:  speechconfig.Voice,
		Pages: func(kit *tui.Kit, name string) []tui.Page { return voicePages(kit, service, sp, name) },
		Pickers: map[string]tui.Picker{
			speechconfig.Microphone: {Open: func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd { return microphones(kit, hub, ask) }},
		},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, target := profile.Split(argument)
			p := &page{kit: kit, sp: sp, mode: mode, service: service, settings: settings, packages: packages, profile: name}
			return p.open(strings.ToLower(strings.TrimSpace(target)))
		},
	}
}

// page is the Voice page for one profile, with the state that every page inside it reads.
type page struct {
	kit      *tui.Kit
	sp       *speech.Speech
	mode     *voice.Mode
	service  speechv1connect.SpeechServiceClient
	settings configv1connect.ConfigServiceClient
	packages packagesv1connect.PackageServiceClient
	// profile is the page profile. Empty selects the profile in use.
	profile string
	hub     *cards.Hub
	root    *cards.List
	// options draws and changes the option rows the same way Settings does
	options *configapp.Rows
	// views lists the lists over the hub that every page read refreshes. wakeList is the wake word page while it is open.
	views    cards.Watched
	wakeList *cards.List
	// voice and services are the server answers for voice and its services. hearing and wake add what this machine knows: whether voice
	// can hear the user and whether the wake word can listen here.
	voice    *speechv1.VoiceReply
	services *speechv1.ServicesReply
	hearing  voice.Hearing
	wake     voice.WakeCheck
	// listen is the wake word listener state on this machine, found with the voice answer and the local profile settings
	listen listening
	// live is the current wake word state for this app, or nil while this app follows another profile
	live   *voice.WakeState
	loaded bool
	err    error
	// reads counts the requested voice reads, so an answer for an older read does not replace the result from the last read
	reads uint64
	// phrase caches the wake phrase setting value from the last read, and own, the phrase that the profile set in that value
	phrase struct {
		value, own string
	}
}

// load reads voice, its services and the option rows, then draws every list again and runs then after both are read, so the rows it goes
// to are the rows shown. Whatever this machine adds, such as its listeners' state, is found off the UI loop with the answer. A failed
// read raises one toast with the reason when the failure is new or a change waits on it, unless the option rows failed too and raised it.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	ctx := p.kit.Env.Ctx
	key := p.kit.Env.Keys.Reach(RecordAction)
	p.reads++
	asked := p.reads
	waiting, noted, fresh := 2, p.hub.Waiting(), false
	done := func() tea.Cmd {
		if waiting--; waiting > 0 {
			return nil
		}
		switch {
		case p.err != nil && (fresh || noted) && p.options.Err() == nil:
			return p.hub.Fail(lang.Reason(p.err))
		case p.err != nil, then == nil:
			return nil
		}
		return then()
	}
	read := tui.Async(func() func() tea.Cmd {
		reply, err := p.service.Voice(ctx, &speechv1.VoiceRequest{Profile: p.profile})
		var services *speechv1.ServicesReply
		if err == nil {
			services, err = p.service.Services(ctx, &speechv1.ServicesRequest{Profile: p.profile})
		}
		var hearing voice.Hearing
		var wake voice.WakeCheck
		var live *voice.WakeState
		var here *config.Config
		var heard listening
		if err == nil {
			for _, offered := range [][]*speechv1.Service{services.GetRecognizers(), services.GetVoices()} {
				slices.SortStableFunc(offered, func(a, b *speechv1.Service) int { return headings[heading(a)] - headings[heading(b)] })
			}
			hearing, wake, here = voice.Hears(reply, key), voice.CheckWake(p.sp, reply), voice.Here(p.sp, reply.GetProfile())
			heard = listen(p.sp, here, reply.GetWake())
			if p.mode != nil && p.mode.Settings().GetProfile() == reply.GetProfile() {
				state := p.mode.WakeStatus()
				live = &state
			}
		}
		return func() tea.Cmd {
			if asked != p.reads {
				return done()
			}
			fresh = err != nil && (p.err == nil || lang.Reason(err) != lang.Reason(p.err))
			p.loaded, p.err = true, err
			if err == nil {
				p.voice, p.services, p.hearing, p.wake, p.live, p.listen = reply, services, hearing, wake, live, heard
			}
			p.refresh()
			return done()
		}
	})
	return tea.Batch(read, p.options.Load(done))
}

// Draws every list of the page again
func (p *page) refresh() {
	p.views.Refresh()
}

// Keeps a list among those drawn again on every read
func (p *page) watch(view *cards.List) {
	p.views.Add(view)
	p.options.Watch(view)
}

// Saves values of settings by key, a nil value putting the default back, then says the note and reads the page again
func (p *page) write(note string, values map[string]any) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (bool, error) {
		ctx := p.kit.Env.Ctx
		for key, value := range values {
			if value == nil {
				if _, err := p.settings.Unset(ctx, &configv1.UnsetRequest{Key: key, Profile: p.profile}); err != nil {
					return false, err
				}
				continue
			}
			text, err := encode(value)
			if err != nil {
				return false, err
			}
			if _, err := p.settings.Set(ctx, &configv1.SetRequest{Key: key, Value: text, Profile: p.profile}); err != nil {
				return false, err
			}
		}
		return true, nil
	}, func(bool) tea.Cmd {
		return tea.Batch(p.hub.Done(note), p.load(nil), p.follow(values))
	})
}

// follow sends the new key values to the screens that follow the settings, when this app's voice input follows the page profile.
func (p *page) follow(values map[string]any) tea.Cmd {
	if p.mode == nil || p.voice == nil || p.mode.Settings().GetProfile() != p.voice.GetProfile() {
		return nil
	}
	var cmds []tea.Cmd
	for key, value := range values {
		text := "null"
		if value != nil {
			text, _ = encode(value)
		}
		cmds = append(cmds, p.kit.Changed(key, text))
	}
	return tea.Batch(cmds...)
}
