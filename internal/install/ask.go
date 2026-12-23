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

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Reason identifies why an operation requests process coordination.
type Reason string

const (
	Updating     Reason = "update"
	Uninstalling Reason = "uninstall"
	// A person or a newer icebath asked the server of a settings folder to stop.
	Stopping Reason = "stop"
	// The server of a settings folder is asked to stop so that its service manager starts it again.
	Restarting Reason = "restart"
)

// Want specifies the action requested from a target process.
type Want string

const (
	// Finish active work within the deadline, report ready, and exit when Go is signaled.
	End Want = "end"
	// Continue running and receive the final message when Go is signaled.
	Notice Want = "notice"
	// Exempt from stopping itself. A supervised server still acknowledges an update.
	Spare Want = "spare"
	// Finish active work and then exit. A process still busy when Go is signaled holds the exit itself and takes it at its first idle
	// moment, so no reply or run is cut off; the update asks it of a server started by hand.
	Idle Want = "idle"
	// Report the active work under way and change nothing. The process tells nobody about the request, which only asks what stopping
	// it would interrupt.
	Report Want = "report"
	// Restart through the process's own service manager once its active work finishes, serving until then. A process that cannot
	// restart itself acks Noticed, and the requester restarts it from outside.
	Restart Want = "restart"
)

// Ask describes a coordination request to icebath processes matching Install and Settings (empty matches any; the requester is always spared).
type Ask struct {
	Reason   Reason
	Install  string
	Settings string
	// Default action for matching processes, overridden per PID by Wants.
	Want  Want
	Wants map[int]Want
	// Deadline for active work to finish when End is requested.
	Until time.Time
	// Status message shown by target processes while waiting, such as an update notice.
	Coming string
}

// Ack is a process acknowledgment for a coordination request.
type Ack struct {
	PID   int    `json:"pid"`
	Start int64  `json:"start,omitempty"`
	Want  Want   `json:"want"`
	State string `json:"state"`
	// Active work description while State is Busy.
	Doing string    `json:"doing,omitempty"`
	At    time.Time `json:"at"`
}

// Ack states.
const (
	// Process is finishing active work described by Doing.
	Busy = "busy"
	// Process is idle or waiting for the final signal.
	Ready = "ready"
	// Process is exiting because the requester signaled Go.
	Ending = "ending"
	// Process received the final Go or cancellation message.
	Noticed = "noticed"
	// Process heard Go for Idle while still busy and exits at its first idle moment.
	Draining = "draining"
	// Process heard Go for Restart and restarts through its service manager at its first idle moment.
	Restarts = "restarts"
)

// Told stores the latest coordination notice received by a process for display in its UI.
type Told struct {
	Reason Reason
	Want   Want
	// Waiting message, followed by the final Go or cancellation message.
	Words string
	Until time.Time
	// Done is true once the request completes; Off is true if it was canceled.
	Done, Off bool
}

// Internal request states.
const (
	asking = "asking"
	going  = "go"
	off    = "off"
)

// record is the serialized coordination request written to disk.
type record struct {
	ID       string          `json:"id"`
	Reason   Reason          `json:"reason"`
	Install  string          `json:"install,omitempty"`
	Settings string          `json:"settings,omitempty"`
	Want     Want            `json:"want"`
	Wants    map[string]Want `json:"wants,omitempty"`
	Until    time.Time       `json:"until"`
	Coming   string          `json:"coming,omitempty"`
	// Registry key of the requester; its file lock indicates whether it is still alive.
	By    string    `json:"by"`
	State string    `json:"state"`
	Words string    `json:"words,omitempty"`
	At    time.Time `json:"at"`
}

// wantOf returns the action requested for pid.
func (r record) wantOf(pid int) Want {
	if want, ok := r.Wants[strconv.Itoa(pid)]; ok {
		return want
	}
	return r.Want
}

// names reports whether the request targets p.
func (r record) names(p Process) bool {
	return (r.Install == "" || r.Install == p.Install) && (r.Settings == "" || folded(r.Settings) == folded(p.Settings))
}

// asksDir returns the directory storing active coordination requests.
func asksDir() string {
	return filepath.Join(folder(), "asks")
}

func answersDir(id string) string {
	return filepath.Join(asksDir(), id)
}

// readAsk loads the request record for id, returning false if missing or unreadable.
func readAsk(id string) (record, bool) {
	data, err := os.ReadFile(filepath.Join(asksDir(), id+".json"))
	if err != nil {
		return record{}, false
	}
	var r record
	return r, json.Unmarshal(data, &r) == nil
}

// writeAsk publishes the request record r without waiting for the disk. Targets act on a request only while its requester holds its
// registry lock, and only that live requester reads the acknowledgments. A crash or a reboot frees the lock, after which targets remove
// the request without acting on it, so neither file ever needs to be durable.
func writeAsk(r record) error {
	r.At = time.Now()
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return fsx.Publish(filepath.Join(asksDir(), r.ID+".json"), data, 0o600)
}

// removeAsk deletes the request record and its acknowledgments.
func removeAsk(id string) error {
	os.RemoveAll(answersDir(id))
	err := os.Remove(filepath.Join(asksDir(), id+".json"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// Asked tracks an active coordination request initiated by this process.
type Asked struct {
	p         *Presence
	record    record
	processes []Process
}

// sparedRestart reports whether an update spared a supervised server only because it restarts it through its service manager.
func sparedRestart(reason Reason, want Want, p Process) bool {
	return want == Spare && reason == Updating && p.Purpose == Server && p.Supervisor.Kind != ""
}

// Asking broadcasts to other matching processes, including supervised servers awaiting an external update restart.
func (p *Presence) Asking(ask Ask) (*Asked, error) {
	p.mu.Lock()
	recorded := p.release != nil
	p.mu.Unlock()
	if !recorded {
		return nil, errors.New("This icebath process is not in the process registry, so it cannot ask other processes to wait or exit.")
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
		want := r.wantOf(process.PID)
		if process.key != p.self.key && r.names(process) && (want != Spare || sparedRestart(r.Reason, want, process)) {
			a.processes = append(a.processes, process)
		}
	}
	if len(a.processes) == 0 {
		return a, nil
	}
	return a, writeAsk(r)
}

// Processes returns the targeted processes.
func (a *Asked) Processes() []Process {
	return a.processes
}

// Want returns the action requested from p.
func (a *Asked) Want(p Process) Want {
	return a.record.wantOf(p.PID)
}

// readAck loads the acknowledgment written for key under this request.
func (a *Asked) readAck(key string) (Ack, bool) {
	data, err := os.ReadFile(filepath.Join(answersDir(a.record.ID), key+".json"))
	if err != nil {
		return Ack{}, false
	}
	var ack Ack
	return ack, json.Unmarshal(data, &ack) == nil
}

// Acks returns the latest acknowledgment from each responding process.
func (a *Asked) Acks() []Ack {
	var out []Ack
	for _, p := range a.processes {
		if ack, ok := a.readAck(p.key); ok {
			out = append(out, ack)
		}
	}
	return out
}

// Ack returns the acknowledgment from p, or false if it has not responded.
func (a *Asked) Ack(p Process) (Ack, bool) {
	if p.key != "" {
		return a.readAck(p.key)
	}
	for _, target := range a.processes {
		if target.PID == p.PID {
			return a.readAck(target.key)
		}
	}
	return Ack{}, false
}

// Wait blocks until all processes requested to End are Ready, have exited, the deadline (plus a short grace period) passes, or ctx is canceled.
func (a *Asked) Wait(ctx context.Context) []Ack {
	if len(a.processes) == 0 {
		return nil
	}
	deadline := a.record.Until.Add(3 * askPoll)
	watch := fsx.NewWatch(answersDir(a.record.ID))
	defer watch.Close()
	for {
		acks := a.Acks()
		byPID := make(map[int]Ack, len(acks))
		for _, ack := range acks {
			byPID[ack.PID] = ack
		}
		settled := true
		for _, p := range a.processes {
			want := a.Want(p)
			if want != End && want != Idle && want != Report || !p.Live() {
				continue
			}
			// A report is settled by any answer, an end only once the process is ready to go.
			switch ack, ok := byPID[p.PID]; {
			case !ok:
				settled = false
			case want == Report:
			case ack.State != Ready && ack.State != Ending && ack.State != Draining:
				settled = false
			}
		}
		remaining := time.Until(deadline)
		if settled || remaining <= 0 {
			return acks
		}
		wait := remaining
		if !watch.Trusted() {
			wait = min(remaining, askPoll)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return a.Acks()
		case <-watch.Changed():
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Go commits the operation and broadcasts the completion message to all targeted processes; processes requested to End will exit.
func (a *Asked) Go(words string) error {
	return a.settle(going, words)
}

// Off cancels the request and sends the cancellation message so all processes continue running.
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

// WaitNoticed waits up to grace for live target processes to acknowledge a Go or Off transition before the request record is removed.
func (a *Asked) WaitNoticed(ctx context.Context, grace time.Duration) {
	if len(a.processes) == 0 || grace <= 0 {
		return
	}
	deadline := time.Now().Add(grace)
	watch := fsx.NewWatch(answersDir(a.record.ID))
	defer watch.Close()
	for {
		acks := a.Acks()
		byPID := make(map[int]Ack, len(acks))
		for _, ack := range acks {
			byPID[ack.PID] = ack
		}
		settled := true
		for _, p := range a.processes {
			if a.Want(p) == Report || !p.Live() {
				continue
			}
			ack, ok := byPID[p.PID]
			if !ok || ack.State != Ending && ack.State != Noticed && ack.State != Draining && ack.State != Restarts {
				settled = false
				break
			}
		}
		remaining := time.Until(deadline)
		if settled || remaining <= 0 {
			return
		}
		wait := remaining
		if !watch.Trusted() {
			wait = min(remaining, askPoll)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-watch.Changed():
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Gone returns the targeted processes that have exited.
func (a *Asked) Gone() []Process {
	var out []Process
	for _, p := range a.processes {
		if !p.Live() {
			out = append(out, p)
		}
	}
	return out
}

// Close removes the request and its acknowledgments.
func (a *Asked) Close() error {
	if len(a.processes) == 0 {
		return nil
	}
	return removeAsk(a.record.ID)
}

// MarkUpdateRestart marks a planned restart when a live update request spares this supervised server for an external restart.
func (p *Presence) MarkUpdateRestart() {
	if p == nil {
		return
	}
	entries, err := os.ReadDir(asksDir())
	if err != nil {
		return
	}
	self := p.Self()
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || entry.IsDir() {
			continue
		}
		r, ok := readAsk(id)
		if !ok || r.By == self.key || r.Reason != Updating || r.State != going || !held(r.By) {
			continue
		}
		if r.names(self) && sparedRestart(r.Reason, r.wantOf(self.PID), self) {
			p.restart(id)
		}
	}
}

// answer responds to active requests targeting this process and cleans up requests from exited requesters.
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
			// Requester exited before finishing; clean up the stale request.
			removeAsk(id)
			if had && prev.Want != Report {
				p.tell(Told{Reason: r.Reason, Want: prev.Want, Done: true, Off: true, Words: "The " + string(r.Reason) +
					" process stopped before finishing, so no changes were made."})
			}
			continue
		}
		want := r.wantOf(self.PID)
		spared := r.names(self) && sparedRestart(r.Reason, want, self)
		if !r.names(self) || want == Spare && !spared {
			continue
		}
		seen[id] = true
		ack := Ack{PID: self.PID, Start: self.Start, Want: want, At: time.Now()}
		switch r.State {
		case asking:
			ack.State = Ready
			if (want == End || want == Idle || want == Report || want == Restart) && p.busy != nil {
				if ack.Doing = p.busy(); ack.Doing != "" {
					ack.State = Busy
				}
			}
			if !had && want != Report && !spared {
				p.tell(Told{Reason: r.Reason, Want: want, Words: r.Coming, Until: r.Until})
			}
			if had && prev.State == ack.State && prev.Doing == ack.Doing {
				continue
			}
		case going:
			if want == Report || had && (prev.State == Ending || prev.State == Noticed || prev.State == Draining || prev.State == Restarts) {
				continue
			}
			ack.State = Noticed
			if !spared {
				switch {
				case want == End, want == Idle && !p.working():
					ack.State = Ending
				case want == Idle:
					// The end waits for the first idle moment and outlives the request, which the requester closes once its grace runs out.
					ack.State = Draining
					p.pend(r.Words)
				case want == Restart && p.restartsItself(r.Words):
					// The restart waits for the first idle moment in this process and goes through its own service manager.
					ack.State = Restarts
				}
				p.tell(Told{Reason: r.Reason, Want: want, Words: r.Words, Done: true})
			}
		case off:
			if want == Report || had && prev.State == Noticed {
				continue
			}
			ack.State = Noticed
			if had && !spared {
				p.tell(Told{Reason: r.Reason, Want: want, Words: r.Words, Done: true, Off: true})
			}
		default:
			continue
		}
		p.answered[id] = ack
		data, err := json.Marshal(ack)
		if err == nil {
			// Only the live requester reads the acknowledgment, so it is published without waiting for the disk like the request.
			err = fsx.Publish(filepath.Join(answersDir(id), self.key+".json"), data, 0o600)
		}
		if err != nil {
			log.Debug().Err(err).Msg("Failed to write coordination acknowledgment")
		}
		if ack.State == Ending {
			if r.Reason == Restarting {
				p.restart(id)
			}
			p.End(r.Words)
		}
	}
	for id := range p.answered {
		if !seen[id] {
			delete(p.answered, id)
		}
	}
}
