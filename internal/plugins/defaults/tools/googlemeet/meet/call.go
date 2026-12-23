package meet

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Matches supported Google Meet URLs (meeting code, lookup link, or /new).
var meetURL = lazyRegexp(`^https://meet\.google\.com/([a-z0-9]{3,}-[a-z0-9]{3,}-[a-z0-9]{3,}|lookup/[^/?#]+|new)(?:[/?#](?s:.*))?$`)

// Extracts the xxx-yyyy-zzz meeting code from a Google Meet URL.
var meetingCode = lazyRegexp(`meet\.google\.com/([a-z0-9]{3,}-[a-z0-9]{3,}-[a-z0-9]{3,})`)

// Matches call IDs formatted as <code_or_timestamp>-YYYYMMDDTHHMMSS.
var callID = lazyRegexp(`^[a-z0-9][a-z0-9-]{0,63}-[0-9]{8}T[0-9]{6}$`)

// ValidID reports whether id is a safe, well-formed call directory name.
func ValidID(id string) bool {
	return callID().MatchString(id)
}

// Allowed reports whether address is a permitted Google Meet URL.
func Allowed(address string) bool {
	return meetURL().MatchString(strings.TrimSpace(address))
}

// Returns the meeting code from address, or a timestamped fallback identifier.
func codeOf(address string) string {
	if m := meetingCode().FindStringSubmatch(address); m != nil {
		return m[1]
	}
	return "meet-" + strconv.FormatInt(time.Now().Unix(), 10)
}

// Ask specifies a requested Google Meet call configuration.
type Ask struct {
	// Call identifier combining meeting code and request timestamp.
	ID  string `json:"id"`
	URL string `json:"url"`
	// transcribe or speak
	Mode string `json:"mode"`
	// Display name used when joining as a guest.
	Name string `json:"name"`
	// Maximum call duration; zero uses no limit.
	Duration time.Duration `json:"duration,omitempty"`
	Headed   bool          `json:"headed,omitempty"`
	// Whether to generate and deliver a post-call summary.
	Summary bool   `json:"summary"`
	Deliver string `json:"deliver,omitempty"`
	// Requesting session ID used as the default summary destination.
	Session string    `json:"session,omitempty"`
	Asked   time.Time `json:"asked"`
	// True when requested by a peer so this host retains the summary for retrieval.
	Kept bool `json:"kept,omitempty"`
}

// Call lifecycle states.
const (
	// Queued and awaiting a runner.
	Waiting = "waiting"
	// Opening the meeting page and requesting entry.
	Joining = "joining"
	// Waiting in the meeting lobby for admission.
	Lobby = "lobby"
	// Admitted to the call and transcribing captions.
	InCall = "in_call"
	// Call ended with a recorded Reason.
	Left = "left"
)

// Call termination reasons.
const (
	ReasonAsked     = "asked"
	ReasonDuration  = "duration_expired"
	ReasonLobby     = "lobby_timeout"
	ReasonDenied    = "denied"
	ReasonRefused   = "join_refused"
	ReasonExpired   = "knock_expired"
	ReasonEnded     = "meeting_ended"
	ReasonRemoved   = "removed"
	ReasonPageLost  = "page_closed"
	ReasonFailed    = "failed"
	ReasonStopped   = "icebath_stopped"
	ReasonReplaced  = "replaced"
	ReasonForgotten = "forgotten"
)

// Reasons lists all valid termination reasons in monitoring metric order.
var Reasons = []string{ReasonAsked, ReasonDuration, ReasonLobby, ReasonDenied, ReasonRefused, ReasonExpired, ReasonEnded, ReasonRemoved,
	ReasonPageLost, ReasonFailed, ReasonStopped, ReasonReplaced, ReasonForgotten}

// Status records the persisted state of a Google Meet call.
type Status struct {
	Ask
	State string `json:"state"`
	// Local runner PID and whether it runs in icebath server.
	PID    int  `json:"pid,omitempty"`
	Server bool `json:"server,omitempty"`
	// Call lifecycle timestamps.
	Joined      time.Time `json:"joined,omitzero"`
	LastCaption time.Time `json:"last_caption,omitzero"`
	Ended       time.Time `json:"ended,omitzero"`
	// Number of transcript lines written.
	Lines int `json:"lines"`
	// Caption tracking and chat announcement flags.
	Captioning bool `json:"captioning,omitempty"`
	Announced  bool `json:"announced,omitempty"`
	// Microphone state: off, on, or unknown.
	Mic string `json:"mic,omitempty"`
	// Speech playback state and counters.
	SpeakReady bool      `json:"speak_ready,omitempty"`
	Route      string    `json:"route,omitempty"`
	Device     string    `json:"device,omitempty"`
	Spoken     int       `json:"spoken,omitempty"`
	LastSpoke  time.Time `json:"last_spoke,omitzero"`
	BargedIn   time.Time `json:"barged_in,omitzero"`
	// Termination reason and most recent error message.
	Reason string `json:"reason,omitempty"`
	Error  string `json:"error,omitempty"`
	// Number of times another process resumed this call.
	Resumed int `json:"resumed,omitempty"`
	// Pending summary flag and delivery outcome.
	SummaryOwed bool   `json:"summary_owed,omitempty"`
	SummarySaid string `json:"summary_said,omitempty"`
}

// Returns the profile's Google Meet data directory.
func folder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "meet")
}

// Returns the path to the active call request file.
func activePath(cfg *config.Config) string { return filepath.Join(folder(cfg), "active.json") }

// Returns the path to the active call lock file.
func lockPath(cfg *config.Config) string { return filepath.Join(folder(cfg), "bot.lock") }

// BrowserFolder returns the Chromium profile directory for signed-in sessions.
func BrowserFolder(cfg *config.Config) string { return filepath.Join(folder(cfg), "browser") }

// Returns the storage directory for a single call.
func callDir(cfg *config.Config, id string) string { return filepath.Join(folder(cfg), "calls", id) }

// Paths for a call's status, transcript, pending speech queue, and spoken history.
func statusPath(cfg *config.Config, id string) string {
	return filepath.Join(callDir(cfg, id), "status.json")
}
func TranscriptPath(cfg *config.Config, id string) string {
	return filepath.Join(callDir(cfg, id), "transcript.txt")
}
func queuePath(cfg *config.Config, id string) string {
	return filepath.Join(callDir(cfg, id), "say.jsonl")
}
func saidPath(cfg *config.Config, id string) string {
	return filepath.Join(callDir(cfg, id), "said.jsonl")
}

// Unmarshals JSON from path into out, returning false on missing or invalid files.
func readJSON(path string, out any) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return json.Unmarshal(data, out) == nil
}

// Atomically writes value as owner-only indented JSON.
func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(path, data, 0o600)
}

// Reads the active call request, returning false if none is active.
func active(cfg *config.Config) (Ask, bool) {
	var ask Ask
	ok := readJSON(activePath(cfg), &ask) && ValidID(ask.ID)
	return ask, ok
}

// Reads the saved status for call id, returning false if unavailable.
func status(cfg *config.Config, id string) (Status, bool) {
	if !ValidID(id) {
		return Status{}, false
	}
	var st Status
	ok := readJSON(statusPath(cfg, id), &st) && ValidID(st.ID)
	return st, ok
}

// Returns saved call IDs for the profile sorted newest first.
func calls(cfg *config.Config) []string {
	entries, err := os.ReadDir(filepath.Join(folder(cfg), "calls"))
	if err != nil {
		return nil
	}
	type kept struct {
		id string
		at time.Time
	}
	var all []kept
	for _, entry := range entries {
		if !entry.IsDir() || !ValidID(entry.Name()) {
			continue
		}
		at := time.Time{}
		if info, err := entry.Info(); err == nil {
			at = info.ModTime()
		}
		if st, ok := status(cfg, entry.Name()); ok {
			at = st.Asked
		}
		all = append(all, kept{id: entry.Name(), at: at})
	}
	slices.SortFunc(all, func(a, b kept) int { return b.at.Compare(a.at) })
	out := make([]string, len(all))
	for i, k := range all {
		out[i] = k.id
	}
	return out
}

// Removes old call directories beyond the retention limit, preserving any active call.
func prune(cfg *config.Config, keep int) {
	current, _ := active(cfg)
	for i, id := range calls(cfg) {
		if i < max(keep, 1) || id == current.ID {
			continue
		}
		os.RemoveAll(callDir(cfg, id))
	}
}

// UTF-8 byte order mark.
var byteOrderMark = string(rune(0xfeff))

// Reads non-empty lines from a transcript file.
func readLines(path string) ([]string, error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var out []string
	scan := bufio.NewScanner(file)
	scan.Buffer(make([]byte, 64<<10), 4<<20)
	for scan.Scan() {
		if line := strings.TrimSpace(strings.ToValidUTF8(strings.TrimPrefix(scan.Text(), byteOrderMark), string(utf8.RuneError))); line != "" {
			out = append(out, line)
		}
	}
	return out, scan.Err()
}

// Atomically writes body to a call file with 0600 permissions.
func writeFile(dir, name, body string) error {
	return fsx.Write(filepath.Join(dir, name), []byte(body), 0o600)
}

// Appends a single line to a call file (the transcript, the speech queue or the spoken log) with 0600 permissions, after closing off a
// line a process died partway through writing, so the line is read on its own.
func appendLine(path, line string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := fsx.OpenRecords(path, 0o600, '\n')
	if err != nil {
		return err
	}
	_, werr := fmt.Fprintln(file, line)
	return errors.Join(werr, file.Close())
}
