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
	// Action that starts and stops a recording
	voiceAction = speechapp.RecordAction
	// Lease that keeps the voice warm while this window speaks replies
	voiceLease = "tui:voice-tts"
)

// The key that records: one keymap binding, changed in Keyboard shortcuts like every other, which refuses a key a window can't give it
var voiceKeys = []keys.Action{
	{ID: voiceAction, Context: keys.Session, Label: "record", Doc: "Start or stop recording your voice", Refuse: refuseRecord},
}

// Key contexts besides the session context that also see the record key pressed in a window. A key bound in them can't be the record key
var voiceContexts = []string{keys.Text, keys.Global}

// Letters kept by the terminal with a modifier: ctrl everywhere, the command key and option on a Mac
const (
	reservedCtrl     = "cdlx"
	reservedSuper    = "cdlv"
	reservedAltOnMac = "cdl"
)

// Note for a recording that did not start because the voice settings could not be read
func unreadRecording(err error) string {
	return "The recording did not start, because the voice settings could not be read. The error was: " + strs.Sentence(lang.Reason(err))
}

// Why the record key can't be the chord: another key in a session window does something with it, or the terminal keeps it for itself
func refuseRecord(m *keys.Map, chord string) string {
	for _, holder := range m.Lookup(voiceContexts, keys.Press(chord)) {
		if holder != voiceAction {
			act, _ := m.Action(holder)
			return keys.Format(chord) + " already does “" + act.LabelText() + "” in a session"
		}
	}
	mod, key, _ := strings.Cut(chord, "+")
	if len([]rune(key)) != 1 {
		return ""
	}
	mac := runtime.GOOS == "darwin"
	switch {
	case mod == "ctrl" && strings.Contains(reservedCtrl, key):
		return "your terminal keeps " + keys.Format(chord) + " for itself"
	case mac && mod == "super" && strings.Contains(reservedSuper, key):
		return "macOS keeps " + keys.Format(chord) + " for itself"
	case mac && mod == "alt" && strings.Contains(reservedAltOnMac, key):
		return keys.Format(chord) + " types a character on a Mac"
	}
	return ""
}

// voicing is this app's voice: one microphone and one speaker. Voice input records into a window. Replies are read aloud by a separate
// rule, which does not need voice input in any window.
type voicing struct {
	desk   *desk
	mode   *voice.Mode
	client speechv1connect.SpeechServiceClient
	// Window recordings go to, the one voice input last recorded in, nil while voice input is off in this terminal. The voice input setting
	// was on, so the next window focused takes it
	owner *chat
	adopt bool
	// Windows tied to the reply read aloud: asked sent this terminal's last message and waits for its reply to start, sender is sending a
	// spoken message right now, and aloud has its reply read aloud, with turn the speech for that reply while its text is still written
	asked  *chat
	sender *chat
	aloud  *chat
	turn   *voice.Turn
	// Times a window came to the front, which numbers each window's last turn there in its frontSeen field
	seen int
	// Name of the profile used by a window without a profile name, from the last settings read for such a window
	homed string
	// listening, transcribing or idle, and the words a live transcription heard so far
	state   string
	partial string
	// The wake word listens here. The user stopped it with /wake off, which keeps it from arming on its own
	listening bool
	quiet     bool
	// The profile with its voice kept warm, empty while no voice is
	leased string
	// A settings read runs, and another was asked for meanwhile
	reading bool
	again   bool
	// Copies for the engine's goroutines, written on the app's goroutine: current is the profile the engine reads settings from, owned is
	// the window voice input is on
	current atomic.Value
	owned   atomic.Pointer[chat]

	// speaking is the window that reads its reply aloud, for the engine's goroutines
	speaking atomic.Pointer[chat]

	// Work on the microphone and the wake word, and the leases that keep the voice warm, each run off the app's loop in the order asked:
	// opening or closing a device takes time, and a recording stopped must stop before the next one starts
	devices, leases serial
	// Count of times the wake word was turned on or off, so the answer to a start that a later stop overtook is not taken
	waking int
	// Words a live transcription heard last, kept until the app's loop takes them at most once a frame
	words struct {
		sync.Mutex
		text   string
		queued bool
	}
}

// Least time between two updates showing the words a live transcription heard, so a recognizer that streams fast draws once a frame
const heardFrame = time.Second / 30

// Work run off the app's loop one piece at a time, in the order it was asked for, by a goroutine that runs only while work waits
type serial struct {
	mu      sync.Mutex
	waiting []func()
	// Closed once the goroutine that runs the work ends, nil while none runs
	done chan struct{}
	// No more work is taken, as the app exits
	shut bool
}

// Runs the work after the work asked for before it, never on the caller's goroutine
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

// Runs the work that waits until none does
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

// Takes no more work, drops what waits and waits for the piece that runs, at most the time given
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

// Voice input over the connection's speech service and this machine's speech host
func (d *desk) voicing(conn *connect.Client, sp *speech.Speech) *voicing {
	v := &voicing{desk: d, state: "idle", client: speechv1connect.NewSpeechServiceClient(conn)}
	// What voice hears is taken in on the UI loop, and the voice mark on the bar is asked again after it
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
		// A recognizer that streams says the words heard so far many times a second. Only the newest words reach the loop, at most once a
		// frame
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
					// Words from a recording that ended meanwhile are not shown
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
				return tea.Batch(v.note("Voice input turned off after three recordings in a row without speech."), v.off(true))
			})
		},
		Interrupted: func() {
			apply(func() tea.Cmd {
				if v.aloud == nil {
					return nil
				}
				return tea.Batch(toast(d.kit, "You talked over the reply, so it stopped."), v.aloud.interrupt())
			})
		},
		Woke: func(phrase, named string, routed, fresh bool) {
			apply(func() tea.Cmd { return v.woke(phrase, named, routed, fresh) })
		},
		// A refused install leaves voice off, with nothing said
		Refused: func(string) { apply(func() tea.Cmd { return v.off(true) }) },
	})
	// A missing program is asked about in the session voice works in, through the sheet a tool's install asks with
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

// Drops the words a live transcription heard that are not shown yet, once its recording ended or was turned into text
func (v *voicing) forget() {
	v.words.Lock()
	v.words.text = ""
	v.words.Unlock()
}

// Runs work on the microphone and the wake word off the app's loop, after the work asked for before it, and runs the function it returns
// on the loop. A device opening, closing or passing its recording over takes time, and voice input tells the loop what happens meanwhile,
// which the loop could not hear while it waited
func (v *voicing) device(work func() func() tea.Cmd) {
	v.devices.do(func() {
		apply := work()
		// A device that opened or closed changes the voice mark on the bar, which is asked again on the UI loop
		v.desk.kit.Apply(func() tea.Cmd {
			v.desk.restatus()
			if apply == nil {
				return nil
			}
			return apply()
		})
	})
}

// Ends a recording off the app's loop, after the work on the devices asked for before: the recording turned into text when asked, otherwise
// dropped
func (v *voicing) stop(transcribe bool) {
	ctx := v.desk.kit.Env.Ctx
	v.device(func() func() tea.Cmd {
		v.mode.Stop(ctx, transcribe)
		return nil
	})
}

// Silences the reply read aloud, both the speech playing and the speech still to come. The speakers are reached only while there is speech
// to say or speech playing. If not, the reply is only cut, which stops nothing that plays and tells the next message nothing
func (v *voicing) silence() {
	if v.mode.Speaking() {
		v.mode.Hush()
		return
	}
	v.mode.Cut()
}

// Keeps the profile voice input reads its settings from where the engine's goroutines read it, and has the bar ask for the voice mark again
func (v *voicing) track() {
	v.current.Store(v.profile())
	v.owned.Store(v.owner)
	v.desk.restatus()
}

// Profile voice reads its settings from: the owner window's profile while a recording runs or transcribes, otherwise the focused window's
// profile, otherwise the owner window's profile, otherwise the one in use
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

// Window that has the focus
func (d *desk) focused() (*chat, bool) {
	if d.kit == nil {
		return nil, false
	}
	c, ok := d.kit.Focused().(*chat)
	return c, ok
}

// Line in the owner's transcript, otherwise in the focused window's transcript, otherwise a notice while no window is open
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

// Line in the window, otherwise a notice while there is none
func (v *voicing) say(c *chat, text string) tea.Cmd {
	if c == nil {
		return toast(v.desk.kit, text)
	}
	c.log.note(text)
	return nil
}

// Opens the Voice page for the profile, at the place the target names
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

// Opens the Voice page for the profile an argument names, otherwise for the focused window's profile, or the owner's while it records or
// transcribes
func (v *voicing) pageOf(argument, target string) tea.Cmd {
	named, _ := profile.Split(argument)
	return v.page(cmp.Or(named, v.menuProfile()), target)
}

// Reads the settings of voice input again, one read at a time, then follows them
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

// The voice input setting changed, or the app started with it: on, the next window focused takes voice input; off, voice input ends here
func (v *voicing) follow(value string) tea.Cmd {
	// A toggle written as ${NAME} comes in as the text in its variable, and app.On reads that text the same way the server does
	on := app.On(value)
	v.adopt = on && v.owner == nil
	if !on && v.owner != nil {
		return tea.Batch(v.off(false), v.refresh())
	}
	return v.refresh()
}

// Applies the current settings: a window waiting to take voice input takes it, and the voice is kept warm while replies are read aloud on
// the profile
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

// A window came to the front: it is the last window to come to the front, it takes voice input when the voice input setting is on and no
// window has it yet, and voice reads its profile's settings when that profile is another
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

// A window closed: a recording into it ends with the voice input setting kept, reading its reply aloud stops, and the reply it waits for
// is not read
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

// The stop key in a window: reading its reply aloud stops, both the speech playing and the speech still to come, which is all the key does
// once that reply is fully written. true when there was speech to say or playing
func (v *voicing) hush(c *chat) bool {
	if v.aloud != c {
		return false
	}
	speaking := v.mode.Speaking()
	v.silence()
	v.turn, v.aloud = nil, nil
	return speaking
}

// Takes or releases the lease that keeps the profile's voice warm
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
	// In the order asked, so a lease released never lands after the lease that replaced it
	v.leases.do(func() {
		lease(ctx, v.client, before, false)
		lease(ctx, v.client, named, true)
	})
	return nil
}

// Takes or drops the lease on the profile, a failure only logged
func lease(ctx context.Context, client speechv1connect.SpeechServiceClient, named string, active bool) {
	if named == "" {
		return
	}
	if _, err := client.Lease(ctx, &speechv1.LeaseRequest{Profile: named, Lease: voiceLease, Active: active}); err != nil {
		said := "The profile's voice could not be preloaded for spoken replies"
		if !active {
			said = "The profile's preloaded voice could not be unloaded"
		}
		log.Debug().Err(err).Str("profile", named).Msg(said)
	}
}

// The wake word follows its setting: armed while it is on unless the user stopped it with /wake off, stopped once it is off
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

// keyLabel returns the keys that start a recording, spelled for a window.
func (v *voicing) keyLabel() string {
	return v.desk.kit.Env.Keys.Reach(voiceAction)
}

// Voice input moves to the window: a recording into the window that had it ends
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

// The text of the reply read aloud ended: what is queued is still said, and aloud keeps the window until the reply in another window
// is read
func (v *voicing) finish() {
	if v.turn != nil {
		v.turn.Finish()
	}
	v.turn = nil
}

// Looks up voice for a profile: its settings, and whether voice can hear you here with them and the record key spelled the way the app
// shows it. Runs off the app's goroutine
func (v *voicing) look(ctx context.Context, name, key string) (*speechv1.VoiceReply, voice.Hearing, error) {
	settings, err := v.client.Voice(ctx, &speechv1.VoiceRequest{Profile: name})
	if err != nil {
		return nil, voice.Hearing{}, err
	}
	return settings, voice.Hears(settings, key), nil
}

// The record key in a window: stops a recording that runs, otherwise starts one while voice can hear you there. Where voice can't hear you
// it opens the Voice page, which says why, and where voice input is off it opens the page on that switch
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

// Starts a recording in the window that holds voice input, with its profile's settings: one utterance a press, sent once its speaker
// falls silent. It starts after the work on the devices asked for before, such as the recording it replaces ending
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

// Handles the words a recording heard: sent at once in place of the prompt text, or added to the prompt to edit, following voice.submit_mode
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

// Whether a message typed in the window is only a stop phrase while voice input is on there, which turns voice input off instead of being
// sent
func (v *voicing) typedStop(c *chat, text string) bool {
	return v.owner == c && v.mode.Settings().GetMode().GetInput() && v.mode.StopPhrase(text)
}

// A stop phrase, spoken or typed, turned voice input off: the switch saved off
func (v *voicing) stopped(said string) tea.Cmd {
	said = strings.Trim(strings.TrimSpace(said), ".,!?;: ")
	return tea.Batch(v.note("You said “"+said+"”, so voice input is now off."), v.off(true))
}

// A message is sent from a window in this terminal, typed or spoken: speech still playing is cut, and the reply to this message is the one
// read aloud next. Answers whether the message cuts a spoken reply off or follows one that was, which every message tells the model
func (v *voicing) cut() bool {
	c := v.sender
	if c == nil {
		c, _ = v.desk.focused()
	}
	v.asked = c
	return v.mode.TakeInterrupted()
}

// Saves the profile's voice settings, reads the settings again and follows them, then runs after on what they came to. A failure said in
// the window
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
				return v.say(c, "The voice settings were not saved. The error was: "+strs.Sentence(lang.Reason(err)))
			}
			cmds := []tea.Cmd{v.settle()}
			if after != nil {
				cmds = append(cmds, after(settings))
			}
			return tea.Batch(cmds...)
		}
	})
}

// Voice input off in this window: a recording stopped with nothing sent, listening for talking over a reply ended. A reply being read aloud
// keeps playing, since that is Speak. The switch saved off when asked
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

// reply reads aloud the reply to the message you just sent, by a rule that does not need voice input in any window. It reads the
// reply that starts in the window where you sent your last message, typed or spoken, while that window is focused, in the voice and with
// the Speak setting from that window's profile, whether voice input is on or off. A reply that starts in an unfocused window is skipped,
// not saved for later: a voice reading another window over the current window, or reading a stale reply when you come back, is not what
// the user at the keyboard expects, and the reply waits in its window to be read. Once started, a reply is read to its end unless a new
// message, the stop key, a recording or talking over it cuts it off. A reply starts when the session accepts the message, or begins
// working. A reply to a message not sent here, such as a subagent reply or a background session reply, is not read, and a reply in
// another window where you sent a message follows this rule with the Speak setting from that window's profile. Only the reply's words
// are read, cleaned for speech: not its reasoning, its tool calls, their output, or the notes icebath prints.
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

// Words a live transcription heard so far in the window's recording, for its status line
func (v *voicing) status(c *chat) string {
	if c != v.owner || v.partial == "" {
		return ""
	}
	return v.partial
}

// Voice mark on the bar for the focused window, with each voice switch on its profile shown apart: the voice input mark dim while it is
// off, cool while on, warm while transcribing and the live mark while recording into this window. The speech mark follows it while Speak
// is on and a voice can read replies aloud, whether voice input is on or not. A click records while voice input is on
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

// Note for the window while the last recording is still being turned into text
const stillHearing = "Your last recording is still being turned into text. Try again in a moment."

// /voice: on, off and tts are shortcuts to the switches Input and Speak, saying what the switch says. Anything else opens the
// Voice page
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
			return v.say(c, "Input is now off.")
		}))
	case "tts":
		return v.speak(kit, c, named)
	}
	return v.page(named, "")
}

// /voice on: Input on and one line saying how to talk, when voice can hear you. If not, the Voice page opens, which says the one thing to
// do, and nothing changes
func (v *voicing) on(kit *tui.Kit, c *chat, named string) tea.Cmd {
	ctx, key := kit.Env.Ctx, v.keyLabel()
	return tui.Async(func() func() tea.Cmd {
		_, hearing, err := v.look(ctx, named, key)
		return func() tea.Cmd {
			switch {
			case err != nil:
				return v.say(c, "Input was not turned on, because the voice settings could not be read. The error was: "+
					strs.Sentence(lang.Reason(err)))
			case !hearing.Ready():
				return v.page(named, "")
			}
			if c != nil {
				v.claim(c)
			}
			return v.change(c, named, map[string]bool{speechconfig.Input: true}, func(*speechv1.VoiceReply) tea.Cmd {
				return v.say(c, "Input is on. Press "+v.keyLabel()+" to talk.")
			})
		}
	})
}

// /voice tts: Speak turned the other way, saying what the switch says. Turning it on while no voice can read replies aloud opens the
// Voice page on Text to speech, which says why, and changes nothing
func (v *voicing) speak(kit *tui.Kit, c *chat, named string) tea.Cmd {
	ctx := kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		settings, err := v.client.Voice(ctx, &speechv1.VoiceRequest{Profile: named})
		return func() tea.Cmd {
			if err != nil {
				return v.say(c, "Reading replies aloud was not changed, because the voice settings could not be read. The error was: "+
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

// Arms the wake word on this app the way its setting asks, quietly, after the work on the devices asked for before
func (v *voicing) arm() tea.Cmd {
	v.listening = true
	v.waking++
	waking, ctx := v.waking, v.desk.kit.Env.Ctx
	v.device(func() func() tea.Cmd {
		start := v.mode.StartWake(ctx, "tui", false)
		return func() tea.Cmd {
			// A stop asked for since overtook this start
			if waking == v.waking {
				v.listening = start.Started
			}
			return nil
		}
	})
	return nil
}

// /wake: on and off are shortcuts to the switch Listen, saying what the switch says. On while the wake word can't listen here
// opens its page, which says why, and changes nothing. Anything else opens its page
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
			// The same answer the switch on the wake word page follows: with a step missing, that page opens on the row that does it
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
					return v.note(cmp.Or(start.Hint, "The wake word did not start."))
				case err != nil:
					return v.note("The wake word was not turned on. The error was: " + strs.Sentence(lang.Reason(err)))
				}
				return v.note("The wake word listens now. Say “" + start.Phrase + "” to talk.")
			}
		})
		// Opening the microphone and the wake word engine takes a moment, so a toast shows it is starting until a line in the session gives
		// the outcome
		return toast(kit, "Starting the wake word...")
	case "off":
		v.quiet = true
		v.waking++
		v.device(func() func() tea.Cmd {
			v.mode.StopWake()
			err := save(false)
			return func() tea.Cmd {
				v.listening = false
				if err != nil {
					return v.note("The wake word was not turned off. The error was: " + strs.Sentence(lang.Reason(err)))
				}
				return v.note("The wake word no longer listens.")
			}
		})
		return toast(kit, "Stopping the wake word...")
	}
	return v.page(named, speechapp.AtWake)
}

// The wake phrase was heard, and a recording starts in the window it talks to: the focused window. When each profile has its own phrase and
// the phrase named a profile other than the focused window's profile, it talks to the window on that profile that was focused last. With no
// window focused, it talks to the window focused last. A new window opens only when New is on, or when no window (on the profile the phrase
// named) is open. A busy window gets the words just like typed words: queued, steering or stopping its reply, following the Busy input
// setting. One line in that window says what happened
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

// Outcome for the window the wake phrase talks to, worded for the line in it
const (
	wokeHere    = "this session is listening"
	wokeBrought = "this window came to the front and is listening"
	wokeNew     = "this new session is listening"
)

// The one line a window says once the wake phrase started a recording in it
func wokeNote(phrase, what string) string {
	return "You said “" + strings.Trim(strings.TrimSpace(phrase), ".,!?;: ") + "”, so " + what + "."
}

// The window the wake phrase talks to: the focused window when it is on the profile named, or none is named. If not, the open window on
// that profile that was focused last. nil when none is open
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

// Name of the profile used by a window without a profile name: the profile from the last settings read while voice followed such a window
func (v *voicing) home() string {
	if current, _ := v.current.Load().(string); current == "" {
		return v.mode.Settings().GetProfile()
	}
	return v.homed
}

// Records in the window after the wake phrase with its profile's settings, and says in it what happened. Where voice can't hear you,
// the Voice page opens, which says why. A recording that did not start leaves the wake word listening again. It starts after the work on
// the devices asked for before, such as the recording of the window that held voice input ending
func (v *voicing) listen(c *chat, phrase, what string) tea.Cmd {
	ctx := v.desk.kit.Env.Ctx
	name, key := c.on(), v.keyLabel()
	// Voice follows the window it records into from now, before that window is focused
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

// Upper bound on how long the app waits at exit for the running piece of work on the devices or the leases to end
const closeWait = 3 * time.Second

// Frees the microphone and speakers as the app exits and stops keeping the voice warm. Work on them that still waits is dropped and the
// running piece gets a moment to end, so nothing opens a device again once they are released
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

// Sends a message the user spoke on the voice mode route, just like a typed message
func (c *chat) sendSpoken(text string) tea.Cmd {
	c.voiced = true
	defer func() { c.voiced = false }()
	return c.submit(text)
}

// Line that shows for a few seconds in place of the folder
func toast(kit *tui.Kit, text string) tea.Cmd {
	return kit.WM.Toast(text, wm.Info, 6*time.Second)
}
