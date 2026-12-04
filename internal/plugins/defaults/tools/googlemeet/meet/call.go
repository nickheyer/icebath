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
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Addresses of Google Meet the bot joins, as alpha allowed them: a meeting code, a lookup or a new meeting, nothing else
var meetURL = regexp.MustCompile(`^https://meet\.google\.com/([a-z0-9]{3,}-[a-z0-9]{3,}-[a-z0-9]{3,}|lookup/[^/?#]+|new)(?:[/?#](?s:.*))?$`)

// The meeting code of an address
var meetingCode = regexp.MustCompile(`meet\.google\.com/([a-z0-9]{3,}-[a-z0-9]{3,}-[a-z0-9]{3,})`)

// Shape of the id of a call: the meeting code, or meet and a time, then when it was asked for
var callID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}-[0-9]{8}T[0-9]{6}$`)

// Whether the text is the id of a call, which names a folder of the profile and nothing outside it
func ValidID(id string) bool {
	return callID.MatchString(id)
}

// Whether the address is one of Google Meet the bot may open
func Allowed(address string) bool {
	return meetURL.MatchString(strings.TrimSpace(address))
}

// Code of the meeting of the address, otherwise the start of a lookup or new meeting stamped with the time
func codeOf(address string) string {
	if m := meetingCode.FindStringSubmatch(address); m != nil {
		return m[1]
	}
	return "meet-" + strconv.FormatInt(time.Now().Unix(), 10)
}

// What a call is asked to be: written when it is asked for, read by the icebath that runs it
type Ask struct {
	// Id of the call: the meeting code and when it was asked for
	ID  string `json:"id"`
	URL string `json:"url"`
	// transcribe or speak
	Mode string `json:"mode"`
	// Name the bot joins under
	Name string `json:"name"`
	// Longest it stays, zero for no limit
	Duration time.Duration `json:"duration,omitempty"`
	Headed   bool          `json:"headed,omitempty"`
	// A summary is made once it ends, and the places it goes
	Summary bool   `json:"summary"`
	Deliver string `json:"deliver,omitempty"`
	// Session that asked for it, which a summary goes to when it names no place
	Session string    `json:"session,omitempty"`
	Asked   time.Time `json:"asked"`
	// Another icebath asked for it over the API: its summary is kept here for that icebath to fetch and deliver
	Kept bool `json:"kept,omitempty"`
}

// States of a call
const (
	// Asked for, and no icebath runs it yet
	Waiting = "waiting"
	// The browser opens the meeting and asks to join
	Joining = "joining"
	// In the lobby, waiting to be let in
	Lobby = "lobby"
	// Let in: captions are written down
	InCall = "in_call"
	// Ended, for the reason it gives
	Left = "left"
)

// Why a call ended, as alpha named the reasons and more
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

// Reasons a call ends for, in the order monitoring lists them
var Reasons = []string{ReasonAsked, ReasonDuration, ReasonLobby, ReasonDenied, ReasonRefused, ReasonExpired, ReasonEnded, ReasonRemoved,
	ReasonPageLost, ReasonFailed, ReasonStopped, ReasonReplaced, ReasonForgotten}

// How a call stands, as the icebath that runs it writes it
type Status struct {
	Ask
	State string `json:"state"`
	// Process of this computer that runs it, and whether that is icebath server
	PID    int  `json:"pid,omitempty"`
	Server bool `json:"server,omitempty"`
	// When it was let in, when the last caption came, when it ended
	Joined      time.Time `json:"joined,omitzero"`
	LastCaption time.Time `json:"last_caption,omitzero"`
	Ended       time.Time `json:"ended,omitzero"`
	// Lines written down so far
	Lines int `json:"lines"`
	// Captions were turned on, and the bot said in the chat who it is
	Captioning bool `json:"captioning,omitempty"`
	Announced  bool `json:"announced,omitempty"`
	// How the microphone stands: off, on or unknown
	Mic string `json:"mic,omitempty"`
	// Speaking: ready, through what, into which device, what was said and when, when a person cut it short last
	SpeakReady bool      `json:"speak_ready,omitempty"`
	Route      string    `json:"route,omitempty"`
	Device     string    `json:"device,omitempty"`
	Spoken     int       `json:"spoken,omitempty"`
	LastSpoke  time.Time `json:"last_spoke,omitzero"`
	BargedIn   time.Time `json:"barged_in,omitzero"`
	// Why it ended, and the last problem it met, a sentence
	Reason string `json:"reason,omitempty"`
	Error  string `json:"error,omitempty"`
	// The icebath that runs it now took it over from another, so many times
	Resumed int `json:"resumed,omitempty"`
	// The summary is owed, and what became of it once made
	SummaryOwed bool   `json:"summary_owed,omitempty"`
	SummarySaid string `json:"summary_said,omitempty"`
}

// Folder of the calls of the profile
func folder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "meet")
}

// File of the call the profile wants now
func activePath(cfg *config.Config) string { return filepath.Join(folder(cfg), "active.json") }

// Lock the icebath that runs the profile's call holds while it does
func lockPath(cfg *config.Config) string { return filepath.Join(folder(cfg), "bot.lock") }

// Folder of the Chromium profile the bot signs in to Google with
func BrowserFolder(cfg *config.Config) string { return filepath.Join(folder(cfg), "browser") }

// Folder of one call
func callDir(cfg *config.Config, id string) string { return filepath.Join(folder(cfg), "calls", id) }

// Files of a call: how it stands, what was said, what waits to be spoken and what was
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

// Reads JSON of a file into out, false when it is missing or does not read
func readJSON(path string, out any) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return json.Unmarshal(data, out) == nil
}

// Writes JSON into a file whole, owner-only
func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(path, data, 0o600)
}

// The call the profile wants now, false for none
func active(cfg *config.Config) (Ask, bool) {
	var ask Ask
	ok := readJSON(activePath(cfg), &ask) && ask.ID != ""
	return ask, ok
}

// How the call of the id stands, false when it was never written
func status(cfg *config.Config, id string) (Status, bool) {
	var st Status
	ok := readJSON(statusPath(cfg, id), &st) && st.ID != ""
	return st, ok
}

// Ids of the calls the profile keeps, newest first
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
		if !entry.IsDir() {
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

// Drops the oldest calls past the number the profile keeps, never the one it wants now
func prune(cfg *config.Config, keep int) {
	current, _ := active(cfg)
	for i, id := range calls(cfg) {
		if i < max(keep, 1) || id == current.ID {
			continue
		}
		os.RemoveAll(callDir(cfg, id))
	}
}

// Mark some editors put at the start of a text file
var byteOrderMark = string(rune(0xfeff))

// Lines of a transcript, blank ones left out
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

// Writes a file of a call whole, owner-only
func writeFile(dir, name, body string) error {
	return fsx.Write(filepath.Join(dir, name), []byte(body), 0o600)
}

// Appends one line to a transcript, owner-only
func appendLine(path, line string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := fmt.Fprintln(file, line)
	return errors.Join(werr, file.Close())
}
