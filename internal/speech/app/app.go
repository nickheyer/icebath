// Package app implements the Voice settings screen and its Speech to text, Text to speech, Live voice, and Wake word subpages.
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
	// Voice is the Voice settings screen ID and area.
	Voice = "voice"
	// RecordAction is the key action that starts and stops recording.
	RecordAction = "tui.voice"
)

// Navigation targets within the Voice settings screen.
const (
	// AtInput opens Voice input focused on the Input toggle.
	AtInput = "input"
	// AtSpeaking opens Text to speech focused on the speaking status.
	AtSpeaking = "speaking"
	// AtRecognition opens the Speech to text page.
	AtRecognition = "recognition"
	// AtSpeech opens the Text to speech page.
	AtSpeech = "speech"
	// AtLive opens the Live voice page.
	AtLive = "live"
	// AtWake opens the Wake word page.
	AtWake = "wake"
	// AtWakeOn opens the Wake word page focused on the first missing setup step.
	AtWakeOn = "wake-on"
)

// keysScreen is the keyboard shortcuts screen ID.
const keysScreen = "keys"

// Screen returns the Voice settings screen backed by conn, sp, and mode.
func Screen(conn *connect.Client, sp *speech.Speech, mode *voice.Mode) tui.Screen {
	service := speechv1connect.NewSpeechServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	packages := packagesv1connect.NewPackageServiceClient(conn)
	return tui.Screen{
		ID:    Voice,
		Group: tui.GroupVoice,
		Order: 10,
		Title: "Voice",
		Short: "Talk to the agent and hear spoken replies",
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

// page stores state for the Voice settings screen and its subpages.
type page struct {
	kit      *tui.Kit
	sp       *speech.Speech
	mode     *voice.Mode
	service  speechv1connect.SpeechServiceClient
	settings configv1connect.ConfigServiceClient
	packages packagesv1connect.PackageServiceClient
	// Target profile name (empty uses the active profile).
	profile string
	hub     *cards.Hub
	root    *cards.List
	// options renders and updates setting rows consistently with Settings.
	options *configapp.Rows
	// views tracks open subpage lists to refresh on reload. wakeList is the open wake word list.
	views    cards.Watched
	wakeList *cards.List
	// voice and services store server state; hearing and wake store local device checks.
	voice    *speechv1.VoiceReply
	services *speechv1.ServicesReply
	hearing  voice.Hearing
	wake     voice.WakeCheck
	// listen stores local wake word listener status.
	listen listening
	// live stores the active wake word state for this app, or nil when following another profile.
	live   *voice.WakeState
	loaded bool
	err    error
	// reads tracks the latest load sequence so stale responses are ignored.
	reads uint64
	// phrase caches the decoded wake phrase setting value.
	phrase struct {
		value, own string
	}
}

// load fetches voice state, services, and options, refreshes all views, and runs then on success.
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
			order := headings()
			for _, offered := range [][]*speechv1.Service{services.GetRecognizers(), services.GetVoices(), services.GetTalkers()} {
				slices.SortStableFunc(offered, func(a, b *speechv1.Service) int { return order[heading(a)] - order[heading(b)] })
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

// refresh redraws every watched list.
func (p *page) refresh() {
	p.views.Refresh()
}

// watch registers a list to be refreshed on every reload.
func (p *page) watch(view *cards.List) {
	p.views.Add(view)
	p.options.Watch(view)
}

// write saves setting values (nil resets to default), shows note, and reloads.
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

// follow notifies listeners of changed settings when this app follows the page profile.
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
