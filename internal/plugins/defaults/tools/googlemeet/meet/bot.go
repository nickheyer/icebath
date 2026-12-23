package meet

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	meetconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Interval for polling the call page, captions, and control state.
const tick = time.Second

// Delay after a caption stops updating before writing it to the transcript.
const settled = 4 * time.Second

// Timeouts for browser launch, page load, and joining a call.
const (
	startLimit = time.Minute
	loadLimit  = 30 * time.Second
	joinLimit  = 30 * time.Second
)

// Maximum DevTools message size in bytes.
const messageLimit = 64 << 20

// Active Google Meet call driven by this process.
type bot struct {
	m      *Meet
	cfg    *config.Config
	ask    Ask
	key    string
	dt     *browser.DevTools
	page   *page
	voice  *voice
	bridge *bridge
	mu     sync.Mutex
	st     Status
	// Recorded "speaker: text" lines for deduplicating repeated captions.
	seen map[string]bool
	// Active in-progress caption per speaker with first and last update timestamps.
	growing map[string]*caption
	// Tracks in-flight speech playback before leaving the call.
	speaking sync.WaitGroup
}

// In-progress caption buffer for a speaker.
type caption struct {
	text        string
	first, last time.Time
}

// Returns a snapshot of the call status.
func (b *bot) status() Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.st
}

// Updates the call status and persists it to disk.
func (b *bot) set(change func(st *Status)) {
	b.mu.Lock()
	change(&b.st)
	st := b.st
	b.mu.Unlock()
	if err := writeJSON(statusPath(b.cfg, st.ID), st); err != nil {
		log.Warn().Err(err).Str("call", st.ID).Msg("Failed to save Google Meet call status")
	}
}

// Runs the call lifecycle until it ends or the context is canceled, resuming any existing transcript.
func (b *bot) run(ctx context.Context, server bool) string {
	previous, known := status(b.cfg, b.ask.ID)
	resumed := previous.Resumed
	if known && previous.State != Waiting && previous.State != Left && previous.PID != 0 && previous.PID != os.Getpid() {
		resumed++
	}
	b.mu.Lock()
	b.st = previous
	b.st.Ask = b.ask
	b.st.State, b.st.PID, b.st.Server, b.st.Error, b.st.Reason, b.st.Resumed = Joining, os.Getpid(), server, "", "", resumed
	b.st.Captioning, b.st.SpeakReady = false, false
	b.mu.Unlock()
	b.set(func(*Status) {})
	b.seen, b.growing = map[string]bool{}, map[string]*caption{}
	if lines, err := readLines(TranscriptPath(b.cfg, b.ask.ID)); err == nil {
		for _, line := range lines {
			if _, spoken, ok := strings.Cut(line, "] "); ok {
				b.seen[spoken] = true
			}
		}
	}
	reason := b.drive(ctx)
	b.leave()
	return reason
}

// Records the failure message on the call status and returns ReasonFailed.
func (b *bot) fail(err error) string {
	b.set(func(st *Status) { st.Error = strs.Full(err.Error()) })
	return ReasonFailed
}

// Launches the browser, sets up audio, joins the call, enables captions, and watches until exit.
func (b *bot) drive(ctx context.Context) string {
	cfg := b.cfg
	speaking := b.ask.Mode == meetconfig.Speak
	route := ""
	if speaking {
		route = routeOf(ctx, cfg.GetString(meetconfig.VoiceRoute))
	}
	args := []string{"--use-fake-ui-for-media-stream", "--disable-blink-features=AutomationControlled", "--lang=en-US",
		"--autoplay-policy=no-user-gesture-required"}
	env := map[string]string{}
	if route == meetconfig.Device {
		bridged, err := setUp(ctx, cfg.Profile())
		if err != nil {
			b.set(func(st *Status) {
				st.Error = "Virtual microphone setup failed; falling back to call page audio: " + strs.Full(err.Error())
			})
			route = meetconfig.Page
		} else {
			b.bridge = bridged
			if runtime.GOOS == "linux" {
				env["PULSE_SOURCE"] = bridged.source
			}
		}
	}
	if route != meetconfig.Device {
		args = append(args, "--use-fake-device-for-media-stream")
	}
	// Guest sessions use an ephemeral browser; signed-in sessions reuse the saved profile directory.
	ownProfile := ""
	if cfg.GetString(meetconfig.Identity) == meetconfig.SignedIn {
		ownProfile = BrowserFolder(cfg)
	}
	b.key = "meet-" + cfg.Profile()
	launched, err := b.m.browser.Launch(ctx, cfg, browser.Launch{Key: b.key, Folder: ownProfile, Headed: b.ask.Headed, Args: args,
		Env: env, Timeout: startLimit})
	if err != nil {
		return b.fail(err)
	}
	if b.dt, err = browser.Dial(ctx, cfg.Getenv, launched.Endpoint, messageLimit); err != nil {
		return b.fail(err)
	}
	var before []string
	if route == meetconfig.Page {
		before = append(before, voiceJS)
	}
	if b.page, err = open(b.dt, before); err != nil {
		return b.fail(err)
	}
	if speaking {
		job := b.m.speech.Job(cfg)
		b.voice = &voice{job: job, route: route, page: b.page, bridge: b.bridge, ffmpeg: job.FFmpeg(ctx)}
		b.set(func(st *Status) {
			st.Route, st.SpeakReady = route, true
			if b.bridge != nil {
				st.Device = b.bridge.source
			}
		})
	}
	if err := b.page.navigate(b.ask.URL, loadLimit); err != nil {
		return b.fail(err)
	}
	// Join muted with camera off; unmute after admission if speech mode is enabled.
	b.microphone(false)
	b.join(ctx)
	b.captionsOn()
	return b.watch(ctx)
}

// Fills the guest name if prompted and clicks the join button until admitted, timed out, or canceled.
func (b *bot) join(ctx context.Context) {
	deadline := time.Now().Add(joinLimit)
	for {
		for _, selector := range []string{`input[aria-label*="name" i]`, `input[jsname][type="text"]`, `input[type="text"][aria-label="Your name"]`} {
			if box := b.page.css(selector); box.visible() {
				box.fill(b.ask.Name, 2*time.Second)
				break
			}
		}
		for _, label := range []string{"Join now", "Ask to join", "Switch here"} {
			if button := b.page.role("button", label); button.visible() && button.click(3*time.Second) == nil {
				if label == "Ask to join" {
					b.set(func(st *Status) { st.State = Lobby })
				}
				return
			}
		}
		if !time.Now().Before(deadline) || b.page.gone() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// Sets the microphone state, ensures the camera is off, and records the microphone status.
func (b *bot) microphone(on bool) {
	turnOn, turnOff := b.page.css(`button[aria-label*="Turn on microphone" i]`), b.page.css(`button[aria-label*="Turn off microphone" i]`)
	mic := "unknown"
	switch {
	case on && turnOn.visible() && turnOn.click(3*time.Second) == nil, on && turnOff.visible():
		mic = "on"
	case !on && turnOff.visible() && turnOff.click(3*time.Second) == nil, !on && turnOn.visible():
		mic = "off"
	}
	if camera := b.page.css(`button[aria-label*="Turn off camera" i]`); camera.visible() {
		camera.click(3 * time.Second)
	}
	b.set(func(st *Status) { st.Mic = mic })
}

// Enables live captions and installs the caption DOM observer.
func (b *bot) captionsOn() {
	b.page.probe(enableCaptionsJS)
	if button := b.page.role("button", "Turn on captions"); button.visible() {
		button.click(3 * time.Second)
	}
	if _, err := b.page.evaluate(captionObserverJS); err != nil {
		b.set(func(st *Status) {
			st.Error = "Failed to read call captions: " + strs.Full(err.Error())
		})
		return
	}
	b.set(func(st *Status) { st.Captioning = true })
}

// Polls control state, page status, captions, and speech queue until the call ends.
func (b *bot) watch(ctx context.Context) string {
	started := time.Now()
	lobby := b.cfg.GetDuration(meetconfig.LobbyTimeout)
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ReasonStopped
		case <-ticker.C:
		}
		switch wanted, ok := active(b.cfg); {
		case !ok:
			return ReasonAsked
		case wanted.ID != b.ask.ID:
			return ReasonReplaced
		}
		if b.ask.Duration > 0 && time.Since(started) > b.ask.Duration {
			return ReasonDuration
		}
		if b.page.gone() {
			return ReasonPageLost
		}
		st := b.status()
		switch b.page.word(standingJS) {
		case "expired":
			return ReasonExpired
		case "refused":
			return ReasonRefused
		case "denied":
			return ReasonDenied
		case "removed":
			return ReasonRemoved
		case "ended":
			return ReasonEnded
		case "lobby":
			if st.State == Joining {
				b.set(func(st *Status) { st.State = Lobby })
			}
		case "in":
			if st.State != InCall {
				b.admitted()
			}
		}
		if b.status().State != InCall {
			b.page.probe(noticeJS)
			if time.Since(started) > lobby {
				return ReasonLobby
			}
		}
		b.captions()
		b.speak(ctx)
	}
}

// Transitions the call to InCall, configures audio and captions, and posts the chat announcement.
func (b *bot) admitted() {
	b.set(func(st *Status) {
		st.State = InCall
		if st.Joined.IsZero() {
			st.Joined = time.Now()
		}
	})
	b.microphone(b.voice != nil)
	b.captionsOn()
	if !b.status().Announced && b.cfg.GetBool(meetconfig.Announce) {
		b.announce()
	}
	b.m.tell(Happened{Kind: HappenedJoined, Profile: b.cfg.Profile()})
}

// Posts the configured announcement message in the call chat and logs it to the transcript.
func (b *bot) announce() {
	text := strings.ReplaceAll(strings.TrimSpace(b.cfg.GetString(meetconfig.Announcement)), "{name}", b.ask.Name)
	for range 6 {
		value, err := b.page.evaluate(chatJS)
		found, _ := value.(map[string]any)
		if err == nil && found["composer"] == true && b.page.css("[data-icebath-chat]").fill(text, 3*time.Second) == nil {
			if found["send"] != true || b.page.css("[data-icebath-send]").click(3*time.Second) != nil {
				b.page.enter()
			}
			b.set(func(st *Status) { st.Announced = true })
			b.write(b.ask.Name+" (this bot, in the chat)", text, time.Now())
			return
		}
		time.Sleep(time.Second)
	}
	b.set(func(st *Status) {
		st.Error = "Could not post the introduction in the call chat. Inform participants that the bot is taking notes."
	})
}

// Drains queued captions, commits finished lines, and interrupts bot speech if a participant talks.
func (b *bot) captions() {
	value, err := b.page.evaluate(drainJS)
	if err != nil {
		return
	}
	items, _ := value.([]any)
	now := time.Now()
	for _, item := range items {
		entry, _ := item.(map[string]any)
		speaker, _ := entry["speaker"].(string)
		text, _ := entry["text"].(string)
		speaker, text = strings.TrimSpace(speaker), strings.TrimSpace(text)
		if text == "" {
			continue
		}
		if b.voice != nil && b.voice.busy.Load() && human(speaker, b.ask.Name) {
			b.voice.stop()
			b.set(func(st *Status) { st.BargedIn = now })
		}
		if grown := b.growing[speaker]; grown != nil {
			if strings.HasPrefix(text, grown.text) || strings.HasPrefix(grown.text, text) {
				if len(text) > len(grown.text) {
					grown.text = text
				}
				grown.last = now
				continue
			}
			b.write(speaker, grown.text, grown.first)
		}
		b.growing[speaker] = &caption{text: text, first: now, last: now}
	}
	for speaker, grown := range b.growing {
		if now.Sub(grown.last) >= settled {
			b.write(speaker, grown.text, grown.first)
			delete(b.growing, speaker)
		}
	}
}

// Reports whether speaker is an identified human participant rather than the bot or an unnamed speaker.
func human(speaker, name string) bool {
	lowered := strings.ToLower(strings.TrimSpace(speaker))
	return lowered != "" && lowered != "unknown" && lowered != "you" && lowered != strings.ToLower(strings.TrimSpace(name))
}

// Appends a single deduplicated caption line to the transcript.
func (b *bot) write(speaker, text string, at time.Time) {
	// Omit speaker prefix when the speaker name is empty.
	said := text
	if speaker != "" {
		said = speaker + ": " + text
	}
	if b.seen[said] {
		return
	}
	b.seen[said] = true
	if err := appendLine(TranscriptPath(b.cfg, b.ask.ID), fmt.Sprintf("[%s] %s", at.Format("15:04:05"), said)); err != nil {
		b.set(func(st *Status) { st.Error = "Failed to write transcript: " + strs.Full(err.Error()) })
		return
	}
	b.set(func(st *Status) { st.Lines, st.LastCaption = st.Lines+1, at })
	b.m.tell(Happened{Kind: HappenedCaption, Profile: b.cfg.Profile()})
}

// Dequeues and plays the next queued utterance when idle and in the call.
func (b *bot) speak(ctx context.Context) {
	if b.voice == nil || b.voice.busy.Load() || b.status().State != InCall {
		return
	}
	text, ok := nextSay(ctx, b.cfg, b.ask.ID)
	if !ok {
		return
	}
	b.voice.busy.Store(true)
	b.write(b.ask.Name+" (this bot)", text, time.Now())
	b.speaking.Go(func() {
		err := b.voice.say(ctx, text)
		b.set(func(st *Status) {
			st.Spoken, st.LastSpoke = st.Spoken+1, time.Now()
			if err != nil {
				st.Error = "Failed to speak queued message: " + strs.Full(err.Error())
			}
		})
	})
}

// Flushes pending captions, stops speech, leaves the call, closes the browser, and tears down audio.
func (b *bot) leave() {
	for speaker, grown := range b.growing {
		b.write(speaker, grown.text, grown.first)
	}
	b.growing = map[string]*caption{}
	if b.voice != nil {
		b.voice.stop()
	}
	b.speaking.Wait()
	if b.page != nil {
		if !b.page.gone() && b.page.probe(leaveJS) {
			// Click leave again if Meet shows a confirmation dialog.
			time.Sleep(time.Second)
			b.page.probe(leaveJS)
		}
		b.page.close()
	}
	if b.dt != nil {
		b.dt.Close()
	}
	if b.key != "" {
		b.m.browser.Halt(b.cfg, b.key)
	}
	b.bridge.tearDown()
}
