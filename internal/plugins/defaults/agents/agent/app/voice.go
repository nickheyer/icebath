package app

import (
	"cmp"
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechapp "github.com/nickheyer/icebath/v2/internal/speech/app"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/speech/voice"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const (
	// voiceAction starts and stops voice recording.
	voiceAction = speechapp.RecordAction
	// voiceLease retains preloaded TTS models while this window reads replies aloud.
	voiceLease = "tui:voice-tts"
)

// voiceKeys binds the voice recording shortcut and rejects keys reserved by session controls or the terminal.
var voiceKeys = []keys.Action{
	{ID: voiceAction, Context: keys.Session, Label: "record", Doc: "Start or stop recording your voice", Refuse: refuseRecord},
}

// voiceContexts are contexts with existing bindings that the record shortcut cannot override.
var voiceContexts = []string{keys.Text, keys.Global}

// Terminal-reserved modifier keys: Ctrl globally, and Command/Option on macOS.
const (
	reservedCtrl     = "cdlx"
	reservedSuper    = "cdlv"
	reservedAltOnMac = "cdl"
)

// unreadRecording formats the error shown when recording fails because voice settings cannot be read.
func unreadRecording(err error) string {
	return "Recording could not start because voice settings could not be read: " + strs.Sentence(lang.Reason(err))
}

// refuseRecord rejects chords that conflict with session bindings or terminal-reserved keys.
func refuseRecord(m *keys.Map, chord string) string {
	for _, holder := range m.Lookup(voiceContexts, keys.Press(chord)) {
		if holder != voiceAction {
			act, _ := m.Action(holder)
			return keys.Format(chord) + " already triggers “" + act.LabelText() + "” in a session"
		}
	}
	mod, key, _ := strings.Cut(chord, "+")
	if len([]rune(key)) != 1 {
		return ""
	}
	mac := runtime.GOOS == "darwin"
	switch {
	case mod == "ctrl" && strings.Contains(reservedCtrl, key):
		return "your terminal reserves " + keys.Format(chord)
	case mac && mod == "super" && strings.Contains(reservedSuper, key):
		return "macOS reserves " + keys.Format(chord)
	case mac && mod == "alt" && strings.Contains(reservedAltOnMac, key):
		return keys.Format(chord) + " types a character on a Mac"
	}
	return ""
}

// voicing manages microphone input, wake-word detection, and TTS reply playback across chat windows.
type voicing struct {
	desk   *desk
	mode   *voice.Mode
	client speechv1connect.SpeechServiceClient
	// owner is the window receiving voice input (nil when off), and adopt assigns it on the next focused window.
	owner *chat
	adopt bool
	// asked is the window awaiting a spoken reply, sender is sending a spoken message, and aloud is the window reading a turn aloud.
	asked  *chat
	sender *chat
	aloud  *chat
	turn   *voice.Turn
	// seen increments on window focus to track the most recently focused window (chat.frontSeen).
	seen int
	// homed caches the resolved profile name for windows using the default profile.
	homed string
	// state is "listening", "transcribing", or "idle", and partial stores live transcription text.
	state   string
	partial string
	// listening tracks wake-word state, and quiet records manual suppression via /wake off.
	listening bool
	quiet     bool
	// leased is the profile currently holding a warm TTS lease, or "" if none.
	leased string
	// reading and again coalesce concurrent voice settings refreshes.
	reading bool
	again   bool
	// Atomic snapshots shared with engine goroutines: current profile and voice-input owner window.
	current atomic.Value
	owned   atomic.Pointer[chat]

	// speaking is the window currently reading a reply aloud, visible to engine goroutines.
	speaking atomic.Pointer[chat]

	// devices and leases serialize microphone/wake-word and TTS-lease operations off the UI loop.
	devices, leases serial
	// waking increments on wake-word state changes to discard stale start results.
	waking int
	// words throttles live transcription updates to at most one per frame.
	words struct {
		sync.Mutex
		text   string
		queued bool
	}
}

// heardFrame caps live transcription UI updates to ~30 fps.
const heardFrame = time.Second / 30

// serial runs queued tasks sequentially on a dedicated background goroutine while work is pending.
type serial struct {
	mu      sync.Mutex
	waiting []func()
	// done closes when the worker goroutine exits, or nil when idle.
	done chan struct{}
	// shut rejects new work during shutdown.
	shut bool
}

// do enqueues work to run sequentially off the caller's goroutine.
func (s *serial) do(work func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shut {
		return
	}
	s.waiting = append(s.waiting, work)
	if s.done == nil {
		s.done = make(chan struct{})
		go s.drain(s.done)
	}
}

// drain executes queued tasks until the queue is empty.
func (s *serial) drain(done chan struct{}) {
	defer close(done)
	for {
		s.mu.Lock()
		if len(s.waiting) == 0 {
			s.done = nil
			s.mu.Unlock()
			return
		}
		work := s.waiting[0]
		s.waiting[0] = nil
		s.waiting = s.waiting[1:]
		s.mu.Unlock()
		work()
	}
}

// stop rejects new tasks, clears queued tasks, and waits up to wait for the active task to finish.
func (s *serial) stop(wait time.Duration) {
	s.mu.Lock()
	s.shut, s.waiting = true, nil
	done := s.done
	s.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(wait):
	}
}

// voicing initializes voice input and TTS playback over the speech service.
func (d *desk) voicing(conn *connect.Client, sp *speech.Speech) *voicing {
	v := &voicing{desk: d, state: "idle", client: speechv1connect.NewSpeechServiceClient(conn)}
	// Marshal voice events onto the UI loop and refresh the status bar dial.
	apply := func(fn func() tea.Cmd) {
		if d.kit != nil {
			d.kit.Apply(func() tea.Cmd {
				cmd := fn()
				d.restatus()
				return cmd
			})
		}
	}
	v.mode = voice.New(sp, v.client, func() string { name, _ := v.current.Load().(string); return name }, voice.Events{
		Status: func(state string) {
			if state != "listening" {
				v.forget()
			}
			apply(func() tea.Cmd {
				if v.state = state; state != "listening" {
					v.partial = ""
				}
				return nil
			})
		},
		// Throttle streaming partial transcripts to at most once per heardFrame.
		Partial: func(text string) {
			v.words.Lock()
			v.words.text = text
			queued := v.words.queued
			v.words.queued = true
			v.words.Unlock()
			if queued {
				return
			}
			time.AfterFunc(heardFrame, func() {
				apply(func() tea.Cmd {
					v.words.Lock()
					text := v.words.text
					v.words.queued = false
					v.words.Unlock()
					// Ignore stale partials if listening stopped before the timer fired.
					if v.state == "listening" {
						v.partial = text
					}
					return nil
				})
			})
		},
		Transcript: func(text string) {
			v.forget()
			apply(func() tea.Cmd { v.partial = ""; return v.heard(text) })
		},
		Stopped: func(said string) { apply(func() tea.Cmd { return v.stopped(said) }) },
		Silent: func() {
			apply(func() tea.Cmd {
				return tea.Batch(v.note("Voice input turned off after three consecutive silent recordings."), v.off(true))
			})
		},
		Interrupted: func() {
			apply(func() tea.Cmd {
				if v.aloud == nil {
					return nil
				}
				return tea.Batch(toast(d.kit, "Voice interruption detected; playback stopped."), v.aloud.interrupt())
			})
		},
		Woke: func(phrase, named string, routed, fresh bool) {
			apply(func() tea.Cmd { return v.woke(phrase, named, routed, fresh) })
		},
		// Turn voice input off silently if an install prompt is declined.
		Refused: func(string) { apply(func() tea.Cmd { return v.off(true) }) },
	})
	// Route missing-tool install prompts to the active voice session.
	v.mode.SessionOf(func() string {
		if c := v.owned.Load(); c != nil {
			return c.Session()
		}
		if c := v.speaking.Load(); c != nil {
			return c.Session()
		}
		return ""
	})
	v.mode.Busy(func() bool {
		c := v.owned.Load()
		return c != nil && c.working.Load()
	})
	return v
}

// forget clears pending live-transcription text.
func (v *voicing) forget() {
	v.words.Lock()
	v.words.text = ""
	v.words.Unlock()
}

// device runs audio/wake-word work sequentially off the UI loop and applies the returned command on the UI loop.
func (v *voicing) device(work func() func() tea.Cmd) {
	v.devices.do(func() {
		apply := work()
		// Refresh the status bar dial after device state changes.
		v.desk.kit.Apply(func() tea.Cmd {
			v.desk.restatus()
			if apply == nil {
				return nil
			}
			return apply()
		})
	})
}

// stop ends the active recording off the UI loop, transcribing if transcribe is true.
func (v *voicing) stop(transcribe bool) {
	ctx := v.desk.kit.Env.Ctx
	v.device(func() func() tea.Cmd {
		v.mode.Stop(ctx, transcribe)
		return nil
	})
}

// silence stops active TTS playback and discards any queued speech.
func (v *voicing) silence() {
	if v.mode.Speaking() {
		v.mode.Hush()
		return
	}
	v.mode.Cut()
}

// track publishes the active profile and owner window to engine goroutines and updates the status bar.
func (v *voicing) track() {
	v.current.Store(v.profile())
	v.owned.Store(v.owner)
	v.desk.restatus()
}

// profile returns the active profile for voice settings: the owner profile while recording or transcribing, otherwise the focused window profile.
func (v *voicing) profile() string {
	if v.owner != nil && (v.mode.Recording() || v.mode.Transcribing()) {
		return v.owner.on()
	}
	if c, ok := v.desk.focused(); ok {
		return c.on()
	}
	if v.owner != nil {
		return v.owner.on()
	}
	return ""
}

// focused returns the currently focused chat window, if any.
func (d *desk) focused() (*chat, bool) {
	if d.kit == nil {
		return nil, false
	}
	c, ok := d.kit.Focused().(*chat)
	return c, ok
}

// note writes a status line to the owner or focused transcript, falling back to a toast if no window is open.
func (v *voicing) note(text string) tea.Cmd {
	c := v.owner
	if c == nil {
		c, _ = v.desk.focused()
	}
	if c == nil {
		return toast(v.desk.kit, text)
	}
	c.log.note(text)
	return nil
}

// say writes a status line to window c, falling back to a toast if c is nil.
func (v *voicing) say(c *chat, text string) tea.Cmd {
	if c == nil {
		return toast(v.desk.kit, text)
	}
	c.log.note(text)
	return nil
}

// page opens the Voice settings page for profile name at target.
func (v *voicing) page(name, target string) tea.Cmd {
	return v.desk.kit.Open(speechapp.Voice, strings.TrimSpace(profile.Join(name, target)))
}

func (v *voicing) menuProfile() string {
	if v.owner != nil && (v.mode.Recording() || v.mode.Transcribing()) {
		return v.owner.menuProfile()
	}
	if c, ok := v.desk.focused(); ok {
		return c.menuProfile()
	}
	if v.owner != nil {
		return v.owner.menuProfile()
	}
	return ""
}

// pageOf opens the Voice settings page for the profile named in argument, or the active window's profile.
func (v *voicing) pageOf(argument, target string) tea.Cmd {
	named, _ := profile.Split(argument)
	return v.page(cmp.Or(named, v.menuProfile()), target)
}

// refresh reloads voice settings asynchronously, coalescing concurrent requests.
func (v *voicing) refresh() tea.Cmd {
	if v.reading {
		v.again = true
		return nil
	}
	v.reading = true
	v.track()
	from, _ := v.current.Load().(string)
	return tui.Async(func() func() tea.Cmd {
		reply, err := v.mode.Refresh(v.desk.kit.Env.Ctx)
		return func() tea.Cmd {
			v.reading = false
			if err == nil && from == "" {
				v.homed = reply.GetProfile()
			}
			if v.again {
				v.again = false
				return v.refresh()
			}
			if err != nil {
				log.Debug().Err(err).Msg("Voice settings could not be read")
				return nil
			}
			return tea.Batch(v.settle(), v.awake())
		}
	})
}

// follow updates voice input state when the voice input setting changes or on startup.
func (v *voicing) follow(value string) tea.Cmd {
	// Evaluate ${NAME} values consistently with the server via app.On.
	on := app.On(value)
	v.adopt = on && v.owner == nil
	if !on && v.owner != nil {
		return tea.Batch(v.off(false), v.refresh())
	}
	return v.refresh()
}

// settle adopts voice input for the focused window if requested and manages the warm TTS lease.
func (v *voicing) settle() tea.Cmd {
	settings := v.mode.Settings()
	mode := settings.GetMode()
	v.desk.restatus()
	if v.adopt && v.owner == nil && mode.GetInput() {
		if c, ok := v.desk.focused(); ok {
			v.owner, v.adopt = c, false
			v.track()
		}
	}
	return v.warm(mode.GetSpeak() && settings.GetSpeaking().GetReady())
}

// focused updates focus history, adopts voice input if pending, and refreshes settings on profile changes.
func (v *voicing) focused(c *chat) tea.Cmd {
	v.seen++
	c.frontSeen = v.seen
	before, _ := v.current.Load().(string)
	v.track()
	if v.adopt && v.owner == nil && v.mode.Settings().GetMode().GetInput() {
		v.owner, v.adopt = c, false
		v.track()
	}
	if now, _ := v.current.Load().(string); now != before {
		return v.refresh()
	}
	return v.settle()
}

// closed cleans up recording and TTS playback state when window c closes.
func (v *voicing) closed(c *chat) tea.Cmd {
	if v.asked == c {
		v.asked = nil
	}
	if v.aloud == c {
		v.silence()
		v.turn, v.aloud = nil, nil
		v.speaking.Store(nil)
	}
	if v.owner == c {
		return v.off(false)
	}
	return nil
}

// hush stops active or queued TTS playback for window c, returning whether audio was playing.
func (v *voicing) hush(c *chat) bool {
	if v.aloud != c {
		return false
	}
	speaking := v.mode.Speaking()
	v.silence()
	v.turn, v.aloud = nil, nil
	return speaking
}

// warm acquires or releases the TTS preload lease for the active profile.
func (v *voicing) warm(on bool) tea.Cmd {
	named := ""
	if on {
		named = v.mode.Settings().GetProfile()
	}
	before := v.leased
	if named == before {
		return nil
	}
	v.leased = named
	ctx := v.desk.kit.Env.Ctx
	// Run lease changes sequentially so a release never overtakes a newer acquisition.
	v.leases.do(func() {
		lease(ctx, v.client, before, false)
		lease(ctx, v.client, named, true)
	})
	return nil
}

// lease updates a profile's TTS preload lease, logging errors at debug level.
func lease(ctx context.Context, client speechv1connect.SpeechServiceClient, named string, active bool) {
	if named == "" {
		return
	}
	if _, err := client.Lease(ctx, &speechv1.LeaseRequest{Profile: named, Lease: voiceLease, Active: active}); err != nil {
		said := "Could not preload profile voice for spoken replies"
		if !active {
			said = "Could not unload preloaded profile voice"
		}
		log.Debug().Err(err).Str("profile", named).Msg(said)
	}
}

// awake starts or stops wake-word listening according to settings and manual suppression.
func (v *voicing) awake() tea.Cmd {
	enabled := v.mode.Settings().GetWake().GetEnabled()
	switch {
	case enabled && !v.quiet && !v.listening:
		return v.arm()
	case !enabled && v.listening:
		v.listening = false
		v.waking++
		v.device(func() func() tea.Cmd {
			v.mode.StopWake()
			return nil
		})
	}
	return nil
}

// keyLabel returns the formatted shortcut for starting a voice recording.
func (v *voicing) keyLabel() string {
	return v.desk.kit.Env.Keys.Reach(voiceAction)
}

// claim transfers voice input ownership to window c, stopping any prior recording.
func (v *voicing) claim(c *chat) {
	if v.owner == c {
		return
	}
	if v.owner != nil {
		v.stop(false)
	}
	v.owner, v.adopt = c, false
	v.track()
}

// finish closes the active TTS turn once reply text streaming ends.
func (v *voicing) finish() {
	if v.turn != nil {
		v.turn.Finish()
	}
	v.turn = nil
}

// look fetches voice settings and checks input readiness for profile name off the UI goroutine.
func (v *voicing) look(ctx context.Context, name, key string) (*speechv1.VoiceReply, voice.Hearing, error) {
	settings, err := v.client.Voice(ctx, &speechv1.VoiceRequest{Profile: name})
	if err != nil {
		return nil, voice.Hearing{}, err
	}
	return settings, voice.Hears(settings, key), nil
}

// toggle starts or stops recording in window c, or opens Voice settings if voice input is unready or disabled.
func (v *voicing) toggle(c *chat) tea.Cmd {
	ctx := v.desk.kit.Env.Ctx
	if v.owner == c && v.mode.Recording() {
		v.stop(true)
		return nil
	}
	if v.owner == c && v.mode.Transcribing() {
		c.log.note(stillHearing)
		return nil
	}
	name, key := c.on(), v.keyLabel()
	return tui.Async(func() func() tea.Cmd {
		settings, hearing, err := v.look(ctx, name, key)
		return func() tea.Cmd {
			switch {
			case err != nil:
				c.log.note(unreadRecording(err))
				return nil
			case !hearing.Ready():
				return v.page(name, "")
			case !settings.GetMode().GetInput():
				return v.page(name, speechapp.AtInput)
			}
			v.claim(c)
			return v.record(c)
		}
	})
}

// record starts a single-utterance recording in window c after queued device operations complete.
func (v *voicing) record(c *chat) tea.Cmd {
	ctx := v.desk.kit.Env.Ctx
	v.device(func() func() tea.Cmd {
		_, err := v.mode.Refresh(ctx)
		started := false
		if err != nil {
			err = errors.New(unreadRecording(err))
		} else {
			started, err = v.mode.Record(ctx, false)
		}
		return func() tea.Cmd {
			switch {
			case err != nil:
				c.log.note(lang.Reason(err))
			case !started:
				c.log.note(stillHearing)
			}
			return v.settle()
		}
	})
	return nil
}

// heard dispatches transcribed text either as a draft or an immediate submission per voice.submit_mode.
func (v *voicing) heard(text string) tea.Cmd {
	c := v.owner
	if c == nil {
		c, _ = v.desk.focused()
	}
	if text = strings.TrimSpace(text); c == nil || text == "" {
		return nil
	}
	if v.mode.Settings().GetMode().GetSubmitMode() == speechconfig.SubmitDraft {
		if typed := strings.TrimRight(c.composer.Value(), " \t\n"); strings.TrimSpace(typed) != "" {
			text = typed + " " + text
		}
		return c.composer.SetValue(text)
	}
	v.sender = c
	defer func() { v.sender = nil }()
	return tea.Batch(c.composer.SetValue(""), c.sendSpoken(text))
}

// typedStop reports whether text matches a voice-stop phrase while voice input is active in window c.
func (v *voicing) typedStop(c *chat, text string) bool {
	return v.owner == c && v.mode.Settings().GetMode().GetInput() && v.mode.StopPhrase(text)
}

// stopped disables and persists voice input after a stop phrase is recognized.
func (v *voicing) stopped(said string) tea.Cmd {
	said = strings.Trim(strings.TrimSpace(said), ".,!?;: ")
	return tea.Batch(v.note("You said “"+said+"”, so voice input is now off."), v.off(true))
}

// cut records the sending window as the target for TTS playback and returns whether a spoken reply was interrupted.
func (v *voicing) cut() bool {
	c := v.sender
	if c == nil {
		c, _ = v.desk.focused()
	}
	v.asked = c
	return v.mode.TakeInterrupted()
}

// change updates boolean voice settings for profile name, refreshes mode state, and runs after on success.
func (v *voicing) change(c *chat, name string, values map[string]bool, after func(settings *speechv1.VoiceReply) tea.Cmd) tea.Cmd {
	v.track()
	ctx := v.desk.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		var err error
		for key, on := range values {
			value, _ := yaml.Marshal(on)
			if _, err = v.desk.settings.Set(ctx, &configv1.SetRequest{Key: key, Value: string(value), Profile: name}); err != nil {
				break
			}
		}
		var settings *speechv1.VoiceReply
		if err == nil {
			settings, err = v.client.Voice(ctx, &speechv1.VoiceRequest{Profile: name})
		}
		if err == nil {
			_, err = v.mode.Refresh(ctx)
		}
		return func() tea.Cmd {
			if err != nil {
				return v.say(c, "Could not save voice settings: "+strs.Sentence(lang.Reason(err)))
			}
			cmds := []tea.Cmd{v.settle()}
			if after != nil {
				cmds = append(cmds, after(settings))
			}
			return tea.Batch(cmds...)
		}
	})
}

// off disables voice input locally, optionally persisting input=false to settings.
func (v *voicing) off(persist bool) tea.Cmd {
	c := v.owner
	v.stop(false)
	v.forget()
	v.owner, v.adopt, v.state, v.partial = nil, false, "idle", ""
	v.track()
	if persist && c != nil {
		return v.change(c, c.on(), map[string]bool{speechconfig.Input: false}, nil)
	}
	return nil
}

// reply streams spoken reply text to TTS if c is the focused window that sent the prompt.
// Unfocused replies, subagent replies, reasoning, tool calls, and system notes are not spoken.
func (v *voicing) reply(c *chat, response *agentv1.WatchResponse, before, after bool) {
	ctx := v.desk.kit.Env.Ctx
	took := response.GetMessage().GetRole() == sessionsv1.Role_ROLE_USER || !before && after
	if c == v.asked && took {
		v.asked = nil
		if front, _ := v.desk.focused(); front == c {
			v.turn, v.aloud = v.mode.Reply(ctx, c.on()), c
			v.speaking.Store(c)
		}
	}
	if c != v.aloud || v.turn == nil {
		return
	}
	if response.GetDelta().GetRestart() {
		v.turn = v.mode.Reply(ctx, c.on())
	}
	if text := response.GetDelta().GetText(); text != "" {
		v.turn.Delta(text)
	}
	if before && !after {
		v.finish()
	}
}

// status returns the live partial transcription for c's status line, or "" if inactive.
func (v *voicing) status(c *chat) string {
	if c != v.owner || v.partial == "" {
		return ""
	}
	return v.partial
}

// dial updates the status-bar voice indicators for the focused window.
func (v *voicing) dial(status *wm.Status) {
	glyphs := v.desk.kit.Env.Theme.Glyphs
	c, _ := v.desk.focused()
	settings := v.mode.Settings()
	mode := settings.GetMode()
	on := c != nil && mode.GetInput()
	speak := c != nil && mode.GetSpeak() && settings.GetSpeaking().GetReady()
	recording := v.mode.Recording()
	transcribing := v.mode.Transcribing() || v.state == "transcribing"
	if !on && !speak && !recording && !transcribing {
		return
	}
	into := c != nil && c == v.owner
	mark, style := cmp.Or(glyphs.Voice, "~"), wm.Dim
	switch {
	case into && recording:
		mark, style = glyphs.Live, wm.Bad
	case into && transcribing:
		style = wm.Warm
	case on:
		style = wm.Cool
	}
	if speak {
		mark += glyphs.Speak
	}
	segment := wm.Segment{Text: mark, Style: style}
	if on {
		segment.Action = voiceAction
	}
	status.Dials = append(status.Dials, segment)
}

// stillHearing is shown when starting a recording while the previous one is still transcribing.
const stillHearing = "Still transcribing the previous recording. Try again in a moment."

// command handles /voice [profile] [on|off|tts], opening the Voice settings page for any other arguments.
func (v *voicing) command(kit *tui.Kit, argument string) tea.Cmd {
	named, action := profile.Split(argument)
	c, _ := v.desk.focused()
	if named == "" && c != nil {
		named = c.on()
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "on":
		return v.on(kit, c, named)
	case "off":
		return tea.Batch(v.off(false), v.change(c, named, map[string]bool{speechconfig.Input: false}, func(*speechv1.VoiceReply) tea.Cmd {
			return v.say(c, "Voice input is now off.")
		}))
	case "tts":
		return v.speak(kit, c, named)
	}
	return v.page(named, "")
}

// on enables voice input if ready, or opens the Voice settings page to finish setup.
func (v *voicing) on(kit *tui.Kit, c *chat, named string) tea.Cmd {
	ctx, key := kit.Env.Ctx, v.keyLabel()
	return tui.Async(func() func() tea.Cmd {
		_, hearing, err := v.look(ctx, named, key)
		return func() tea.Cmd {
			switch {
			case err != nil:
				return v.say(c, "Could not turn on voice input: "+
					strs.Sentence(lang.Reason(err)))
			case !hearing.Ready():
				return v.page(named, "")
			}
			if c != nil {
				v.claim(c)
			}
			return v.change(c, named, map[string]bool{speechconfig.Input: true}, func(*speechv1.VoiceReply) tea.Cmd {
				return v.say(c, "Voice input is on. Press "+v.keyLabel()+" to talk.")
			})
		}
	})
}

// speak toggles spoken replies, opening Text-to-speech settings if no voice is configured.
func (v *voicing) speak(kit *tui.Kit, c *chat, named string) tea.Cmd {
	ctx := kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		settings, err := v.client.Voice(ctx, &speechv1.VoiceRequest{Profile: named})
		return func() tea.Cmd {
			if err != nil {
				return v.say(c, "Could not toggle spoken replies: "+
					strs.Sentence(lang.Reason(err)))
			}
			speak := !settings.GetMode().GetSpeak()
			if speak && !settings.GetSpeaking().GetReady() {
				return v.page(named, speechapp.AtSpeaking)
			}
			if !speak {
				v.silence()
			}
			return v.change(c, named, map[string]bool{speechconfig.SpeakReplies: speak}, func(now *speechv1.VoiceReply) tea.Cmd {
				if now.GetMode().GetSpeak() {
					return v.say(c, "Replies are now read aloud.")
				}
				return v.say(c, "Replies are no longer read aloud.")
			})
		}
	})
}

// arm starts wake-word listening in the background, ignoring stale completions if superseded.
func (v *voicing) arm() tea.Cmd {
	v.listening = true
	v.waking++
	waking, ctx := v.waking, v.desk.kit.Env.Ctx
	v.device(func() func() tea.Cmd {
		start := v.mode.StartWake(ctx, "tui", false)
		return func() tea.Cmd {
			// Ignore stale results if a newer wake state change happened.
			if waking == v.waking {
				v.listening = start.Started
			}
			return nil
		}
	})
	return nil
}

// wake handles /wake [profile] [on|off], opening Wake word settings for any other arguments or incomplete setup.
func (v *voicing) wake(kit *tui.Kit, argument string) tea.Cmd {
	named, action := profile.Split(argument)
	if named == "" {
		named = v.profile()
	}
	ctx := kit.Env.Ctx
	save := func(on bool) error {
		value, _ := yaml.Marshal(on)
		_, err := v.desk.settings.Set(ctx, &configv1.SetRequest{Key: speechconfig.WakeEnabled, Value: string(value), Profile: named})
		if err == nil {
			_, err = v.mode.Refresh(ctx)
		}
		return err
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "on":
		v.quiet = false
		v.waking++
		waking := v.waking
		v.device(func() func() tea.Cmd {
			v.mode.Refresh(ctx)
			// Open the wake-word switch row if prerequisites are missing.
			check := v.mode.WakeCheck()
			if !check.Available {
				return func() tea.Cmd { return v.page(named, speechapp.AtWakeOn) }
			}
			start := v.mode.StartWake(ctx, "tui", true)
			var err error
			if start.Started {
				err = save(true)
			}
			return func() tea.Cmd {
				if waking == v.waking {
					v.listening = start.Started
				}
				switch {
				case start.Reason == voice.WakeElsewhere:
					return v.page(named, speechapp.AtWake)
				case !start.Started:
					return v.note(cmp.Or(start.Hint, "Wake word failed to start."))
				case err != nil:
					return v.note("Could not turn on wake word: " + strs.Sentence(lang.Reason(err)))
				}
				return v.note("Wake word is listening. Say “" + start.Phrase + "” to talk.")
			}
		})
		// Show a progress toast while the microphone and wake-word engine initialize.
		return toast(kit, "Starting wake word...")
	case "off":
		v.quiet = true
		v.waking++
		v.device(func() func() tea.Cmd {
			v.mode.StopWake()
			err := save(false)
			return func() tea.Cmd {
				v.listening = false
				if err != nil {
					return v.note("Could not turn off wake word: " + strs.Sentence(lang.Reason(err)))
				}
				return v.note("Wake word stopped.")
			}
		})
		return toast(kit, "Stopping wake word...")
	}
	return v.page(named, speechapp.AtWake)
}

// woke routes a detected wake phrase to the target window (or a new one when fresh or none exists) and starts recording.
func (v *voicing) woke(phrase, owner string, routed, fresh bool) tea.Cmd {
	named := ""
	if routed {
		named = owner
	}
	c := v.chatFor(named)
	if fresh || c == nil {
		c = v.desk.start(nil, owner)
		v.claim(c)
		return tea.Batch(v.desk.kit.WM.OpenHere(c), v.listen(c, phrase, wokeNew))
	}
	v.claim(c)
	if front, _ := v.desk.focused(); front != c {
		return tea.Batch(v.desk.kit.WM.Focus(c), v.listen(c, phrase, wokeBrought))
	}
	return v.listen(c, phrase, wokeHere)
}

// Wake-phrase status suffixes appended to the wake confirmation note.
const (
	wokeHere    = "this session is listening"
	wokeBrought = "this window came to the front and is listening"
	wokeNew     = "this new session is listening"
)

// wokeNote formats the transcript notice after a wake phrase triggers recording.
func wokeNote(phrase, what string) string {
	return "You said “" + strings.Trim(strings.TrimSpace(phrase), ".,!?;: ") + "”, so " + what + "."
}

// chatFor returns the focused window matching profile named, or the most recently focused matching window, or nil.
func (v *voicing) chatFor(named string) *chat {
	on := func(c *chat) bool { return named == "" || cmp.Or(c.on(), v.home()) == named }
	if c, ok := v.desk.focused(); ok && on(c) {
		return c
	}
	var last *chat
	for _, c := range v.desk.chats {
		if on(c) && (last == nil || c.frontSeen > last.frontSeen) {
			last = c
		}
	}
	return last
}

// home returns the resolved default profile name.
func (v *voicing) home() string {
	if current, _ := v.current.Load().(string); current == "" {
		return v.mode.Settings().GetProfile()
	}
	return v.homed
}

// listen starts recording in window c after a wake phrase, resuming wake-word listening if recording fails to start.
func (v *voicing) listen(c *chat, phrase, what string) tea.Cmd {
	ctx := v.desk.kit.Env.Ctx
	name, key := c.on(), v.keyLabel()
	// Point voice settings at the target window before focusing it.
	v.current.Store(name)
	v.device(func() func() tea.Cmd {
		_, hearing, err := v.look(ctx, name, key)
		ready := err == nil && hearing.Ready()
		started := false
		if err != nil {
			err = errors.New(unreadRecording(err))
		} else if ready {
			if _, err = v.mode.Refresh(ctx); err == nil {
				started, err = v.mode.Record(ctx, false)
			}
		}
		if !started {
			v.mode.ResumeWake()
		}
		return func() tea.Cmd {
			cmds := []tea.Cmd{v.settle()}
			switch {
			case err != nil:
				c.log.note(lang.Reason(err))
			case !ready:
				cmds = append(cmds, v.page(name, ""))
			case !started:
				c.log.note(stillHearing)
			default:
				c.log.note(wokeNote(phrase, what))
			}
			return tea.Batch(cmds...)
		}
	})
	return nil
}

// closeWait bounds how long shutdown waits for active device or lease work to finish.
const closeWait = 3 * time.Second

// close shuts down voice devices, queued operations, and any active TTS preload lease.
func (v *voicing) close() {
	v.devices.stop(closeWait)
	v.leases.stop(closeWait)
	v.mode.Close()
	v.listening = false
	if v.desk.kit != nil && v.leased != "" {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(v.desk.kit.Env.Ctx), 2*time.Second)
		defer cancel()
		lease(ctx, v.client, v.leased, false)
	}
	v.leased = ""
}

// sendSpoken submits transcribed voice text through the normal chat submission path.
func (c *chat) sendSpoken(text string) tea.Cmd {
	c.voiced = true
	defer func() { c.voiced = false }()
	return c.submit(text)
}

// toast displays a temporary informational notification.
func toast(kit *tui.Kit, text string) tea.Cmd {
	return kit.WM.Toast(text, wm.Info, 6*time.Second)
}
