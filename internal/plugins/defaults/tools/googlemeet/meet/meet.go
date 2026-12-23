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

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	meetconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Timeout for acquiring the speech queue lock.
const queueWait = 5 * time.Second

// Missing indicates that a requested call or session does not exist.
type Missing struct {
	Text string
}

func (m *Missing) Error() string { return m.Text }

// Helpers provides dependencies for generating post-call summaries.
type Helpers struct {
	Tasks       *auxiliary.Registry
	Providers   *provider.Registry
	Transports  *transport.Registry
	Credentials *credentials.Registry
}

// Happened describes a call lifecycle event emitted to monitoring.
type Happened struct {
	// Event kind: joined, left, or caption.
	Kind    string
	Profile string
	// Termination reason when Kind is HappenedLeft.
	Reason string
}

// Event kinds emitted via Happened.
const (
	HappenedJoined  = "joined"
	HappenedLeft    = "left"
	HappenedCaption = "caption"
)

// Meet manages Google Meet bot calls, transcripts, speech, and summaries across profiles.
type Meet struct {
	config  *config.Config
	browser *browser.Browser
	speech  *speech.Speech
	host    *runner.Runner
	peers   *peers.Peers
	helpers Helpers
	chats   *gateway.Registry

	mu sync.Mutex
	// Active calls keyed by profile and in-flight summaries keyed by profile/call.
	bots        map[string]*running
	summarizing map[string]bool
	// Tracks background call and summary tasks during shutdown.
	work sync.WaitGroup
	// Open sign-in browser DevTools endpoints keyed by profile.
	signins map[string]string
	told    atomic.Pointer[func(Happened)]
	// Per-profile call and caption counters since process start.
	counts map[string]*Counts
}

// Counts tracks per-profile call and transcript line totals.
type Counts struct {
	Joined, Left, Lines int64
}

// Tracks an active bot runner, its cancellation handle, and its file lock.
type running struct {
	bot      *bot
	cancel   context.CancelFunc
	done     chan struct{}
	release  func()
	handover atomic.Bool
}

func New(cfg *config.Config, web *browser.Browser, voices *speech.Speech, host *runner.Runner, others *peers.Peers, helpers Helpers) *Meet {
	return &Meet{config: cfg, browser: web, speech: voices, host: host, peers: others, helpers: helpers,
		bots: map[string]*running{}, summarizing: map[string]bool{}, signins: map[string]string{}, counts: map[string]*Counts{}}
}

// Telling registers the callback invoked on call lifecycle events.
func (m *Meet) Telling(tell func(Happened)) {
	m.told.Store(&tell)
}

// Updates per-profile counters and notifies the registered event callback.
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

// Counted returns a snapshot of per-profile call and line counts.
func (m *Meet) Counted() map[string]Counts {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]Counts, len(m.counts))
	for profile, counts := range m.counts {
		out[profile] = *counts
	}
	return out
}

// Driving returns the profile names with active bot calls in this process.
func (m *Meet) Driving() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.bots))
	for profile := range m.bots {
		out = append(out, profile)
	}
	return out
}

// Invite specifies parameters for joining a Google Meet call.
type Invite struct {
	URL  string `json:"url"`
	Mode string `json:"mode,omitempty"`
	Name string `json:"name,omitempty"`
	// Call duration limit; zero uses the configured default, negative disables the limit.
	Duration time.Duration `json:"duration,omitempty"`
	Headed   *bool         `json:"headed,omitempty"`
	Summary  *bool         `json:"summary,omitempty"`
	Deliver  string        `json:"deliver,omitempty"`
	// Requesting session ID used when Deliver is omitted.
	Session string `json:"session,omitempty"`
	// True when requested via peer API so the summary is retained for remote retrieval.
	Kept bool `json:"-"`
}

// Join schedules a Google Meet call for the profile, replacing any active call.
func (m *Meet) Join(cfg *config.Config, joining Invite) (Status, string, error) {
	address := strings.TrimSpace(joining.URL)
	if !Allowed(address) {
		return Status{}, "", errors.New("Only Google Meet URLs are supported, such as https://meet.google.com/abc-defg-hij. The bot " +
			"never joins calls automatically.")
	}
	mode := cmp.Or(strings.ToLower(strings.TrimSpace(joining.Mode)), cfg.GetString(meetconfig.Mode))
	if mode != meetconfig.Transcribe && mode != meetconfig.Speak {
		return Status{}, "", fmt.Errorf("%s is not a valid mode. Use transcribe or speak.", strs.Typed(mode))
	}
	duration := joining.Duration
	switch {
	case duration == 0:
		duration = cfg.GetDuration(meetconfig.Duration)
	case duration < 0:
		duration = 0
	}
	ask := Ask{ID: codeOf(address) + "-" + time.Now().UTC().Format("20060102T150405"), URL: address, Mode: mode,
		Name:   cmp.Or(strings.TrimSpace(joining.Name), strings.TrimSpace(cfg.GetString(meetconfig.Name))),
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
	// Write active.json before status.json so no runner sees a status file for an unscheduled call.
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
		note = "This window runs the bot, so the call ends if the window closes. Run icebath server to keep calls active in the background."
	}
	return st, note, nil
}

// Ready reports whether the bot can join calls locally or via a configured peer.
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

// Returns a user notice if no local process is running the Meet service.
func (m *Meet) unserved() string {
	if m.host == nil {
		return "Meet service is unavailable in this process."
	}
	for _, standing := range m.host.Services() {
		if standing.Name == Name && standing.Up {
			return ""
		}
	}
	return "No local Google Meet service is running; the bot will join once started. Run icebath server or /services up meet."
}

// Status returns the active or most recent call status for the profile.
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

// Transcript contains lines from a call transcript.
type Transcript struct {
	ID    string   `json:"id"`
	Lines []string `json:"lines"`
	Total int      `json:"total"`
	Path  string   `json:"path"`
	// True while the call has not ended.
	Live bool `json:"live"`
}

// Transcript returns lines from the specified call, or the current/last call when id is empty.
func (m *Meet) Transcript(cfg *config.Config, id string, last int) (Transcript, error) {
	live := false
	if id == "" {
		st, ok := m.Status(cfg)
		if !ok {
			return Transcript{}, &Missing{Text: "The bot has not been in a call for this profile yet."}
		}
		id, live = st.ID, st.State != Left
	} else if st, ok := status(cfg, id); !ValidID(id) || !ok {
		return Transcript{}, &Missing{Text: fmt.Sprintf("Call %s was not found.", strs.Typed(id))}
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

// Calls returns saved call statuses for the profile, newest first.
func (m *Meet) Calls(cfg *config.Config) []Status {
	var out []Status
	for _, id := range calls(cfg) {
		if st, ok := status(cfg, id); ok {
			out = append(out, st)
		}
	}
	return out
}

// Pending speech queue entry.
type queued struct {
	ID   string    `json:"id"`
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

// Say queues text to be spoken aloud in the profile's active speak-mode call.
func (m *Meet) Say(ctx context.Context, cfg *config.Config, text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("Enter the text the bot should read aloud.")
	}
	ask, ok := active(cfg)
	if !ok {
		return "", &Missing{Text: "The bot is not in a call for this profile."}
	}
	if ask.Mode != meetconfig.Speak {
		return "", errors.New("The bot joined in transcribe mode and cannot speak. Rejoin with mode speak.")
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
		return "Queued; the bot will say it once admitted to the call.", nil
	}
	return "Queued; the bot will say it shortly.", nil
}

// Dequeues the next pending speech item and appends it to the spoken log.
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

// Leave cancels the profile's active call and returns its updated status.
func (m *Meet) Leave(cfg *config.Config) (Status, error) {
	ask, ok := active(cfg)
	if !ok {
		return Status{}, &Missing{Text: "The bot is not in a call for this profile."}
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
		// Mark ended immediately when no runner owns the call lock.
		st.State, st.Reason, st.Ended = Left, ReasonAsked, time.Now()
		st.SummaryOwed = st.Summary && st.Lines > 0
		if err := writeJSON(statusPath(cfg, ask.ID), st); err != nil {
			return st, err
		}
	}
	return st, nil
}

// Signed reports whether the profile's bot browser has a saved Google sign-in and its verification timestamp.
func Signed(cfg *config.Config) (bool, time.Time) {
	var mark struct {
		Signed bool      `json:"signed"`
		At     time.Time `json:"at"`
	}
	ok := readJSON(signedPath(cfg), &mark)
	return ok && mark.Signed && fsx.IsDir(BrowserFolder(cfg)), mark.At
}

// Returns the path to the sign-in state marker file.
func signedPath(cfg *config.Config) string {
	return folder(cfg) + string(os.PathSeparator) + "signed.json"
}

// Returns the browser launch key for interactive sign-in.
func signinKey(cfg *config.Config) string { return "meet-signin-" + cfg.Profile() }

// SigningSaid tells the user what to do after the Google sign-in browser window opened on the server's computer.
const SigningSaid = "Opened Google sign-in in a browser window on the server's computer. Sign in to the bot's account, then run /meet signed."

// SignedSaid formats the message returned after checking sign-in status.
func SignedSaid(signed bool) string {
	if signed {
		return "The bot's browser is signed in to Google, so future calls will join with that account."
	}
	return "The bot's browser is not signed in to Google, so calls will join as a guest. Sign in again with /meet signin."
}

// SignedOutSaid is shown after clearing the bot's saved Google sign-in.
const SignedOutSaid = "Cleared the bot's Google sign-in; future calls will join as a guest."

// Rejects sign-in changes while the signed-in browser profile is active in a call.
func (m *Meet) busyBrowser(cfg *config.Config) error {
	m.mu.Lock()
	_, driving := m.bots[cfg.Profile()]
	m.mu.Unlock()
	st, ok := m.Status(cfg)
	if (driving || ok && st.State != Left && st.State != Waiting) && cfg.GetString(meetconfig.Identity) == meetconfig.SignedIn {
		return errors.New("The bot is currently in a call using its signed-in browser. Leave the call first with /meet leave.")
	}
	return nil
}

// SignIn launches a visible browser window at Google's sign-in page for the bot profile.
func (m *Meet) SignIn(ctx context.Context, cfg *config.Config) error {
	if err := m.busyBrowser(cfg); err != nil {
		return err
	}
	if !m.browser.Launches() {
		return errors.New("Cannot start a browser in this process. Enable browser tools first.")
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

// SignedIn verifies Google sign-in cookies, closes any open sign-in browser, and updates identity config.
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
			return false, errors.New("No bot browser profile exists yet. Run /meet signin first.")
		}
		launched, err := m.browser.Launch(ctx, cfg, browser.Launch{Key: signinKey(cfg), Folder: BrowserFolder(cfg), Timeout: startLimit})
		if err != nil {
			return false, err
		}
		endpoint = launched.Endpoint
	}
	// Preserve existing identity setting if inspecting cookies fails.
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

// SignOut deletes the bot's browser profile and resets identity config to guest.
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
