package meet

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/peers"
	meetconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest a writer of what the bot is to say waits for the queue
const queueWait = 5 * time.Second

// A call asked of the bot that is not there, in words a person reads
type Missing struct {
	Text string
}

func (m *Missing) Error() string { return m.Text }

// What a summary of a call is made with: the helper models of the profile
type Helpers struct {
	Tasks       *auxiliary.Registry
	Providers   *provider.Registry
	Transports  *transport.Registry
	Credentials *credentials.Registry
}

// Something that happened to the calls of a profile, as monitoring is told it
type Happened struct {
	// joined, left or caption
	Kind    string
	Profile string
	// Why a call ended, for left
	Reason string
}

// Kinds of what happened
const (
	HappenedJoined  = "joined"
	HappenedLeft    = "left"
	HappenedCaption = "caption"
)

// The Google Meet calls of the profiles: the verbs that ask for them, read them and end them, and the calls this icebath drives
type Meet struct {
	config  *config.Config
	browser *browser.Browser
	speech  *speech.Speech
	host    *runner.Runner
	peers   *peers.Peers
	helpers Helpers
	learned *auxiliary.State
	chats   *gateway.Registry

	mu sync.Mutex
	// Calls this icebath drives, by profile, and the summaries it makes now, by call
	bots        map[string]*running
	summarizing map[string]bool
	// Work the service started and waits for as it stops
	work sync.WaitGroup
	// Browsers open for a person to sign in to Google, by profile
	signins map[string]string
	told    atomic.Pointer[func(Happened)]
	// Lines written down and calls joined since this process started, by profile
	counts map[string]*Counts
}

// What the calls of a profile came to since this process started
type Counts struct {
	Joined, Left, Lines int64
}

// A call this icebath drives: its bot, how to end it, closed once it ended, and the lock of the profile's call it holds
type running struct {
	bot      *bot
	cancel   context.CancelFunc
	done     chan struct{}
	release  func()
	handover atomic.Bool
}

func New(cfg *config.Config, web *browser.Browser, voices *speech.Speech, host *runner.Runner, others *peers.Peers, helpers Helpers) *Meet {
	return &Meet{config: cfg, browser: web, speech: voices, host: host, peers: others, helpers: helpers, learned: auxiliary.NewState(),
		bots: map[string]*running{}, summarizing: map[string]bool{}, signins: map[string]string{}, counts: map[string]*Counts{}}
}

// Hands over what tells monitoring what happened to the calls
func (m *Meet) Telling(tell func(Happened)) {
	m.told.Store(&tell)
}

// Tells monitoring what happened and counts it
func (m *Meet) tell(happened Happened) {
	m.mu.Lock()
	counts := m.counts[happened.Profile]
	if counts == nil {
		counts = &Counts{}
		m.counts[happened.Profile] = counts
	}
	switch happened.Kind {
	case HappenedJoined:
		counts.Joined++
	case HappenedLeft:
		counts.Left++
	case HappenedCaption:
		counts.Lines++
	}
	m.mu.Unlock()
	if tell := m.told.Load(); tell != nil {
		(*tell)(happened)
	}
}

// What the calls of each profile came to since this process started
func (m *Meet) Counted() map[string]Counts {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]Counts, len(m.counts))
	for profile, counts := range m.counts {
		out[profile] = *counts
	}
	return out
}

// Profiles whose calls this icebath drives now
func (m *Meet) Driving() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.bots))
	for profile := range m.bots {
		out = append(out, profile)
	}
	return out
}

// What a person or another icebath asks the bot to join, each part the profile's setting when the asker names none
type Invite struct {
	URL  string `json:"url"`
	Mode string `json:"mode,omitempty"`
	Name string `json:"name,omitempty"`
	// Longest it lasts, zero for the setting, below zero for no limit
	Duration time.Duration `json:"duration,omitempty"`
	Headed   *bool         `json:"headed,omitempty"`
	Summary  *bool         `json:"summary,omitempty"`
	Deliver  string        `json:"deliver,omitempty"`
	// Session that asks for it, which its summary goes to when it names no place
	Session string `json:"session,omitempty"`
	// Another icebath asks for it, which fetches the summary and delivers it
	Kept bool `json:"-"`
}

// Asks for the call: the profile's call in place of any it had, run by an icebath of this computer as soon as one takes it. How it stands,
// and words for the person when nothing runs the bot now
func (m *Meet) Join(cfg *config.Config, joining Invite) (Status, string, error) {
	address := strings.TrimSpace(joining.URL)
	if !Allowed(address) {
		return Status{}, "", errors.New("Only an address of Google Meet can be joined, such as https://meet.google.com/abc-defg-hij. The bot " +
			"never joins a call by itself.")
	}
	mode := cmp.Or(strings.ToLower(strings.TrimSpace(joining.Mode)), cfg.GetString(meetconfig.Mode))
	if mode != meetconfig.Transcribe && mode != meetconfig.Speak {
		return Status{}, "", fmt.Errorf("%s is no mode of the bot. Give transcribe or speak.", strs.Typed(mode))
	}
	duration := joining.Duration
	switch {
	case duration == 0:
		duration = cfg.GetDuration(meetconfig.Duration)
	case duration < 0:
		duration = 0
	}
	ask := Ask{ID: codeOf(address) + "-" + time.Now().UTC().Format("20060102T150405"), URL: address, Mode: mode,
		Name:   cmp.Or(strings.TrimSpace(joining.Name), strings.TrimSpace(cfg.GetString(meetconfig.Name)), meetconfig.DefaultName),
		Headed: cfg.GetBool(meetconfig.Headed), Summary: cfg.GetBool(meetconfig.Summary), Duration: duration,
		Deliver: strings.TrimSpace(joining.Deliver), Session: joining.Session, Asked: time.Now()}
	if joining.Headed != nil {
		ask.Headed = *joining.Headed
	}
	if joining.Summary != nil {
		ask.Summary = *joining.Summary
	}
	if joining.Kept {
		ask.Kept, ask.Deliver, ask.Session = true, "", ""
	}
	if ask.Deliver != "" && m.host != nil {
		if err := m.host.Check(cfg, ask.Deliver); err != nil {
			return Status{}, "", err
		}
	}
	// The call is wanted before it is written down, so no icebath takes a call written down ahead of its wish for one nothing wants
	st := Status{Ask: ask, State: Waiting}
	if err := writeJSON(activePath(cfg), ask); err != nil {
		return Status{}, "", err
	}
	if err := writeJSON(statusPath(cfg, ask.ID), st); err != nil {
		return Status{}, "", err
	}
	prune(cfg, cfg.GetInt(meetconfig.Keep))
	note := m.unserved()
	if note == "" && m.host != nil && !m.serving() && !m.serverRuns() {
		note = "This window runs the bot, so the call ends once the window closes. Start icebath server for calls that go on without it."
	}
	return st, note, nil
}

// Whether the bot can sit in a call for the profile: here, with a browser this icebath starts, or on a peer of the profile
func (m *Meet) Ready(cfg *config.Config) bool {
	if m.browser.Launches() {
		return true
	}
	if m.peers == nil {
		return false
	}
	list, err := m.peers.List(cfg)
	return err == nil && len(list) > 0
}

// Words for the person when no icebath of this computer runs the service that drives calls now, empty when one does
func (m *Meet) unserved() string {
	if m.host == nil {
		return "Nothing in this icebath drives calls."
	}
	for _, standing := range m.host.Services() {
		if standing.Name == Name && standing.Up {
			return ""
		}
	}
	return "No icebath of this computer runs the Google Meet service now, so the bot joins once one does: start icebath server, or bring the " +
		"service up with /services up meet."
}

// How the profile's call stands: the one it wants now, else the last it had; false for none
func (m *Meet) Status(cfg *config.Config) (Status, bool) {
	if ask, ok := active(cfg); ok {
		if st, ok := status(cfg, ask.ID); ok {
			return st, true
		}
		return Status{Ask: ask, State: Waiting}, true
	}
	for _, id := range calls(cfg) {
		if st, ok := status(cfg, id); ok {
			return st, true
		}
	}
	return Status{}, false
}

// What was said in a call: its lines, the last ones alone when last is above zero, and how many there are in all
type Transcript struct {
	ID    string   `json:"id"`
	Lines []string `json:"lines"`
	Total int      `json:"total"`
	Path  string   `json:"path"`
	// The call still goes on
	Live bool `json:"live"`
}

// What was said in the call of the id, the profile's current or last call for none
func (m *Meet) Transcript(cfg *config.Config, id string, last int) (Transcript, error) {
	live := false
	if id == "" {
		st, ok := m.Status(cfg)
		if !ok {
			return Transcript{}, &Missing{Text: "The bot has not been in a call of this profile yet."}
		}
		id, live = st.ID, st.State != Left
	} else if st, ok := status(cfg, id); !ValidID(id) || !ok {
		return Transcript{}, &Missing{Text: fmt.Sprintf("There is no call %s.", strs.Typed(id))}
	} else {
		live = st.State != Left
	}
	path := TranscriptPath(cfg, id)
	lines, err := readLines(path)
	if err != nil {
		return Transcript{}, err
	}
	out := Transcript{ID: id, Lines: lines, Total: len(lines), Path: path, Live: live}
	if last > 0 && last < len(lines) {
		out.Lines = lines[len(lines)-last:]
	}
	if out.Lines == nil {
		out.Lines = []string{}
	}
	return out, nil
}

// Calls the profile keeps, newest first
func (m *Meet) Calls(cfg *config.Config) []Status {
	var out []Status
	for _, id := range calls(cfg) {
		if st, ok := status(cfg, id); ok {
			out = append(out, st)
		}
	}
	return out
}

// One thing the bot was asked to say
type queued struct {
	ID   string    `json:"id"`
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

// Queues text for the bot to say in the profile's call, which must speak: what the person is told
func (m *Meet) Say(ctx context.Context, cfg *config.Config, text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("Say what the bot is to say.")
	}
	ask, ok := active(cfg)
	if !ok {
		return "", &Missing{Text: "The bot is in no call of this profile."}
	}
	if ask.Mode != meetconfig.Speak {
		return "", errors.New("The bot joined this call to listen, so it can't speak in it. Join again with the mode speak.")
	}
	release, err := fsx.Lock(ctx, queuePath(cfg, ask.ID)+".lock", queueWait)
	if err != nil {
		return "", err
	}
	defer release()
	line, err := json.Marshal(queued{ID: strs.Random(12), Text: text, At: time.Now()})
	if err != nil {
		return "", err
	}
	if err := appendLine(queuePath(cfg, ask.ID), string(line)); err != nil {
		return "", err
	}
	if st, ok := status(cfg, ask.ID); ok && st.State != InCall {
		return "The bot says it once it is let into the call.", nil
	}
	return "The bot says it in the call in a moment.", nil
}

// Takes the next thing the bot is to say off the queue of the call, keeping it among what was said
func nextSay(ctx context.Context, cfg *config.Config, id string) (string, bool) {
	release, err := fsx.Lock(ctx, queuePath(cfg, id)+".lock", queueWait)
	if err != nil {
		return "", false
	}
	defer release()
	data, err := os.ReadFile(queuePath(cfg, id))
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return "", false
	}
	var rest []string
	var next queued
	found := false
	scan := bufio.NewScanner(bytes.NewReader(data))
	scan.Buffer(make([]byte, 64<<10), 4<<20)
	for scan.Scan() {
		line := strings.TrimSpace(scan.Text())
		if line == "" {
			continue
		}
		if !found && json.Unmarshal([]byte(line), &next) == nil && strings.TrimSpace(next.Text) != "" {
			found = true
			continue
		}
		rest = append(rest, line)
	}
	body := strings.Join(rest, "\n")
	if body != "" {
		body += "\n"
	}
	if err := fsx.Write(queuePath(cfg, id), []byte(body), 0o600); err != nil || !found {
		return "", false
	}
	if line, err := json.Marshal(next); err == nil {
		appendLine(saidPath(cfg, id), string(line))
	}
	return next.Text, true
}

// Asks the bot to leave the profile's call: how the call stands as it goes
func (m *Meet) Leave(cfg *config.Config) (Status, error) {
	ask, ok := active(cfg)
	if !ok {
		return Status{}, &Missing{Text: "The bot is in no call of this profile."}
	}
	if err := os.Remove(activePath(cfg)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return Status{}, err
	}
	st, known := status(cfg, ask.ID)
	if !known {
		st = Status{Ask: ask, State: Waiting}
	}
	unheld := false
	if release, free, err := fsx.TryLock(lockPath(cfg)); err == nil && free {
		release()
		unheld = true
	}
	if st.State != Left && (st.State == Waiting || unheld) {
		// Nothing runs it, so nothing else ends it
		st.State, st.Reason, st.Ended = Left, ReasonAsked, time.Now()
		st.SummaryOwed = st.Summary && st.Lines > 0
		if err := writeJSON(statusPath(cfg, ask.ID), st); err != nil {
			return st, err
		}
	}
	return st, nil
}

// Whether the profile's own browser of the bot holds a Google sign-in, as the last sign-in found it
func Signed(cfg *config.Config) (bool, time.Time) {
	var mark struct {
		Signed bool      `json:"signed"`
		At     time.Time `json:"at"`
	}
	ok := readJSON(signedPath(cfg), &mark)
	return ok && mark.Signed && fsx.IsDir(BrowserFolder(cfg)), mark.At
}

// File that says whether the bot's browser holds a sign-in
func signedPath(cfg *config.Config) string {
	return folder(cfg) + string(os.PathSeparator) + "signed.json"
}

// Key of the browser a person signs in to Google with for the bot
func signinKey(cfg *config.Config) string { return "meet-signin-" + cfg.Profile() }

// What a person is told as the browser to sign in with opens
const SigningSaid = "A browser opened at Google's sign-in page. Sign in to the account the bot is to join calls as, then say done with " +
	"/meet signed, or Done on the Google Meet screen."

// What a person is told once the browser to sign in with closed
func SignedSaid(signed bool) string {
	if signed {
		return "The bot's browser holds a Google sign-in, so the bot joins calls as that account from now on."
	}
	return "The bot's browser holds no Google sign-in, so the bot joins calls as a guest. Sign in again with /meet signin."
}

// What a person is told once the sign-in was forgotten
const SignedOutSaid = "The bot's Google sign-in is forgotten, and the bot joins calls as a guest from now on."

// Refused while the bot's own browser is in a call of the profile, which holds that browser's folder
func (m *Meet) busyBrowser(cfg *config.Config) error {
	m.mu.Lock()
	_, driving := m.bots[cfg.Profile()]
	m.mu.Unlock()
	st, ok := m.Status(cfg)
	if (driving || ok && st.State != Left && st.State != Waiting) && cfg.GetString(meetconfig.Identity) == meetconfig.SignedIn {
		return errors.New("The bot is in a call with its signed-in browser now. Have it leave first, with /meet leave.")
	}
	return nil
}

// Opens the bot's own browser, its window shown, at Google's sign-in page for the person to sign in to the account the bot joins as
func (m *Meet) SignIn(ctx context.Context, cfg *config.Config) error {
	if err := m.busyBrowser(cfg); err != nil {
		return err
	}
	if !m.browser.Launches() {
		return errors.New("No browser can be started by this icebath. Turn the browser tools on first.")
	}
	launched, err := m.browser.Launch(ctx, cfg, browser.Launch{Key: signinKey(cfg), Folder: BrowserFolder(cfg), Headed: true,
		Args: []string{"--lang=en-US"}, Timeout: startLimit})
	if err != nil {
		return err
	}
	dt, err := browser.Dial(ctx, cfg.Getenv, launched.Endpoint, messageLimit)
	if err != nil {
		m.browser.Halt(cfg, signinKey(cfg))
		return err
	}
	defer dt.Close()
	if _, err := dt.Call(ctx, "Target.createTarget", map[string]any{"url": "https://accounts.google.com/"}, ""); err != nil {
		m.browser.Halt(cfg, signinKey(cfg))
		return err
	}
	m.mu.Lock()
	m.signins[cfg.Profile()] = launched.Endpoint
	m.mu.Unlock()
	return nil
}

// Closes the browser a person signed in with and notes whether the bot's browser holds a Google sign-in now: whether it does. With no
// browser open for it, the bot's browser is started unseen to look
func (m *Meet) SignedIn(ctx context.Context, cfg *config.Config) (bool, error) {
	m.mu.Lock()
	endpoint, opened := m.signins[cfg.Profile()]
	delete(m.signins, cfg.Profile())
	m.mu.Unlock()
	if !opened {
		if err := m.busyBrowser(cfg); err != nil {
			return false, err
		}
		if !fsx.IsDir(BrowserFolder(cfg)) {
			return false, errors.New("The bot has no browser of its own yet. Start with /meet signin.")
		}
		launched, err := m.browser.Launch(ctx, cfg, browser.Launch{Key: signinKey(cfg), Folder: BrowserFolder(cfg), Timeout: startLimit})
		if err != nil {
			return false, err
		}
		endpoint = launched.Endpoint
	}
	// A browser that could not be asked says nothing of a sign-in, so the sign-in the bot joins with stays as it was
	dt, err := browser.Dial(ctx, cfg.Getenv, endpoint, messageLimit)
	if err != nil {
		m.browser.Halt(cfg, signinKey(cfg))
		return false, err
	}
	signed, err := signedIn(ctx, dt)
	dt.Close()
	m.browser.Halt(cfg, signinKey(cfg))
	if err != nil {
		return false, err
	}
	if err := writeJSON(signedPath(cfg), map[string]any{"signed": signed, "at": time.Now()}); err != nil {
		return signed, err
	}
	identity := meetconfig.Guest
	if signed {
		identity = meetconfig.SignedIn
	}
	if cfg.GetString(meetconfig.Identity) != identity {
		if err := cfg.Set(meetconfig.Identity, identity); err != nil {
			return signed, err
		}
	}
	return signed, nil
}

// Forgets the Google sign-in of the bot: its browser profile removed, and the bot joins as a guest from then on
func (m *Meet) SignOut(cfg *config.Config) error {
	if err := m.busyBrowser(cfg); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.signins, cfg.Profile())
	m.mu.Unlock()
	m.browser.Halt(cfg, signinKey(cfg))
	if err := os.RemoveAll(BrowserFolder(cfg)); err != nil {
		return err
	}
	if err := os.Remove(signedPath(cfg)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return cfg.Set(meetconfig.Identity, meetconfig.Guest)
}
