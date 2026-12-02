package install

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Why processes are asked
type Reason string

const (
	Updating     Reason = "update"
	Uninstalling Reason = "uninstall"
)

// What an ask wants of one process
type Want string

const (
	// Finish what is under way within the deadline, answer ready, and end once the asker says Go
	End Want = "end"
	// Go on running, told the words once the asker says Go
	Notice Want = "notice"
	// Nothing: the asker, a window the asker spares, a server its service manager restarts
	Spare Want = "spare"
)

// One ask of the icebath processes of an install and of a settings folder, either empty for any, the asker always spared
type Ask struct {
	Reason   Reason
	Install  string
	Settings string
	// What every process asked wants, but those Wants names by their pid
	Want  Want
	Wants map[int]Want
	// Deadline of the work under way that an ask to end waits for
	Until time.Time
	// What the processes asked say while they wait, such as that icebath is updating to 1.5.0
	Coming string
}

// How one process answered an ask
type Ack struct {
	PID   int    `json:"pid"`
	Start int64  `json:"start,omitempty"`
	Want  Want   `json:"want"`
	State string `json:"state"`
	// What is under way that the process finishes first, while Busy
	Doing string    `json:"doing,omitempty"`
	At    time.Time `json:"at"`
}

// States of an answer
const (
	// Something is under way, which Doing names
	Busy = "busy"
	// Nothing is under way, or the process only waits to be told
	Ready = "ready"
	// The process ends now, as the asker said Go
	Ending = "ending"
	// The process was told the words of Go, or that the ask was called off
	Noticed = "noticed"
)

// What asks of others told a process, for its windows
type Told struct {
	Reason Reason
	Want   Want
	// What the ask said while it waited, then the words of Go or Off
	Words string
	Until time.Time
	// The asker said Go, or called the ask off when Off
	Done, Off bool
}

// States of an ask
const (
	asking = "asking"
	going  = "go"
	off    = "off"
)

// An ask as the processes read it
type record struct {
	ID       string          `json:"id"`
	Reason   Reason          `json:"reason"`
	Install  string          `json:"install,omitempty"`
	Settings string          `json:"settings,omitempty"`
	Want     Want            `json:"want"`
	Wants    map[string]Want `json:"wants,omitempty"`
	Until    time.Time       `json:"until"`
	Coming   string          `json:"coming,omitempty"`
	// Record of the asker, whose lock says whether it still asks
	By    string    `json:"by"`
	State string    `json:"state"`
	Words string    `json:"words,omitempty"`
	At    time.Time `json:"at"`
}

// What the ask wants of the process of the pid
func (r record) wantOf(pid int) Want {
	if want, ok := r.Wants[strconv.Itoa(pid)]; ok {
		return want
	}
	return r.Want
}

// Whether the ask names the process
func (r record) names(p Process) bool {
	return (r.Install == "" || r.Install == p.Install) && (r.Settings == "" || folded(r.Settings) == folded(p.Settings))
}

// Folder of the asks, and of the answers to one
func asksDir() string {
	return filepath.Join(folder(), "asks")
}

func answersDir(id string) string {
	return filepath.Join(asksDir(), id)
}

// The ask of the id as it is written, false when it is gone or can't be read
func readAsk(id string) (record, bool) {
	data, err := os.ReadFile(filepath.Join(asksDir(), id+".json"))
	if err != nil {
		return record{}, false
	}
	var r record
	return r, json.Unmarshal(data, &r) == nil
}

func writeAsk(r record) error {
	r.At = time.Now()
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return fsx.Write(filepath.Join(asksDir(), r.ID+".json"), data, 0o600)
}

// Removes the ask and its answers
func removeAsk(id string) error {
	os.RemoveAll(answersDir(id))
	err := os.Remove(filepath.Join(asksDir(), id+".json"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// An ask this process made of others, which it follows and settles
type Asked struct {
	p         *Presence
	record    record
	processes []Process
}

// Asks the processes the ask names, every one but this process, and those it spares left out
func (p *Presence) Asking(ask Ask) (*Asked, error) {
	p.mu.Lock()
	recorded := p.release != nil
	p.mu.Unlock()
	if !recorded {
		return nil, errors.New("This icebath is not in the record of the icebath processes, so it can't ask the others to wait or end.")
	}
	var suffix [8]byte
	rand.Read(suffix[:])
	r := record{ID: hex.EncodeToString(suffix[:]), Reason: ask.Reason, Install: ask.Install, Settings: ask.Settings, Want: ask.Want,
		Wants: map[string]Want{}, Until: ask.Until, Coming: ask.Coming, By: p.self.key, State: asking}
	for pid, want := range ask.Wants {
		r.Wants[strconv.Itoa(pid)] = want
	}
	a := &Asked{p: p, record: r}
	for _, process := range Processes() {
		if process.key != p.self.key && r.names(process) && r.wantOf(process.PID) != Spare {
			a.processes = append(a.processes, process)
		}
	}
	if len(a.processes) == 0 {
		return a, nil
	}
	return a, writeAsk(r)
}

// The processes asked, the asker and those spared left out
func (a *Asked) Processes() []Process {
	return a.processes
}

// What the ask wants of the process
func (a *Asked) Want(p Process) Want {
	return a.record.wantOf(p.PID)
}

// The latest answer of each process asked that answered
func (a *Asked) Acks() []Ack {
	var out []Ack
	for _, p := range a.processes {
		data, err := os.ReadFile(filepath.Join(answersDir(a.record.ID), p.key+".json"))
		if err != nil {
			continue
		}
		var ack Ack
		if json.Unmarshal(data, &ack) == nil {
			out = append(out, ack)
		}
	}
	return out
}

// The answer of the process, false while it gave none
func (a *Asked) Ack(p Process) (Ack, bool) {
	for _, ack := range a.Acks() {
		if ack.PID == p.PID {
			return ack, true
		}
	}
	return Ack{}, false
}

// Waits until every process asked to end answered ready or is gone, the deadline passed with a few seconds more for the last looks, or
// the context ended; the answers then
func (a *Asked) Wait(ctx context.Context) []Ack {
	deadline := a.record.Until.Add(3 * askPoll)
	for {
		settled := true
		for _, p := range a.processes {
			if a.Want(p) != End || !p.Live() {
				continue
			}
			if ack, ok := a.Ack(p); !ok || ack.State != Ready && ack.State != Ending {
				settled = false
			}
		}
		if settled || time.Now().After(deadline) {
			return a.Acks()
		}
		select {
		case <-ctx.Done():
			return a.Acks()
		case <-time.After(askPoll / 2):
		}
	}
}

// Says the change was made: those asked to end end saying the words, the others are told them
func (a *Asked) Go(words string) error {
	return a.settle(going, words)
}

// Calls the ask off, nothing changed: every process goes on, told the words where it was told something
func (a *Asked) Off(words string) error {
	return a.settle(off, words)
}

func (a *Asked) settle(state, words string) error {
	if len(a.processes) == 0 {
		return nil
	}
	a.record.State, a.record.Words = state, words
	return writeAsk(a.record)
}

// The processes asked whose lock is free now
func (a *Asked) Gone() []Process {
	var out []Process
	for _, p := range a.processes {
		if !p.Live() {
			out = append(out, p)
		}
	}
	return out
}

// Removes the ask once it is settled and the processes had their look at it
func (a *Asked) Close() error {
	if len(a.processes) == 0 {
		return nil
	}
	return removeAsk(a.record.ID)
}

// Answers every ask of another process that names this one, settles the asks of askers that are gone, and forgets those removed
func (p *Presence) answer() {
	entries, err := os.ReadDir(asksDir())
	if err != nil {
		return
	}
	self := p.Self()
	seen := map[string]bool{}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || entry.IsDir() {
			continue
		}
		r, ok := readAsk(id)
		if !ok || r.By == self.key {
			continue
		}
		prev, had := p.answered[id]
		if !held(r.By) {
			// The asker ended without settling its ask, so nothing it asked for came to pass
			removeAsk(id)
			if had {
				p.tell(Told{Reason: r.Reason, Want: prev.Want, Done: true, Off: true, Words: "The " + string(r.Reason) +
					" that asked this icebath to wait stopped before it finished, so nothing changed."})
			}
			continue
		}
		want := r.wantOf(self.PID)
		if !r.names(self) || want == Spare {
			continue
		}
		seen[id] = true
		ack := Ack{PID: self.PID, Start: self.Start, Want: want, At: time.Now()}
		switch r.State {
		case asking:
			ack.State = Ready
			if want == End && p.busy != nil {
				if ack.Doing = p.busy(); ack.Doing != "" {
					ack.State = Busy
				}
			}
			if !had {
				p.tell(Told{Reason: r.Reason, Want: want, Words: r.Coming, Until: r.Until})
			}
			if had && prev.State == ack.State && prev.Doing == ack.Doing {
				continue
			}
		case going:
			if had && (prev.State == Ending || prev.State == Noticed) {
				continue
			}
			ack.State = Noticed
			if want == End {
				ack.State = Ending
			}
			p.tell(Told{Reason: r.Reason, Want: want, Words: r.Words, Done: true})
		case off:
			if had && prev.State == Noticed {
				continue
			}
			ack.State = Noticed
			if had {
				p.tell(Told{Reason: r.Reason, Want: want, Words: r.Words, Done: true, Off: true})
			}
		default:
			continue
		}
		p.answered[id] = ack
		data, err := json.Marshal(ack)
		if err == nil {
			err = fsx.Write(filepath.Join(answersDir(id), self.key+".json"), data, 0o600)
		}
		if err != nil {
			log.Debug().Err(err).Msg("The answer of this icebath process to an ask could not be written")
		}
		if ack.State == Ending {
			p.End(r.Words)
		}
	}
	for id := range p.answered {
		if !seen[id] {
			delete(p.answered, id)
		}
	}
}
