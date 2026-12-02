package update

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Receipts of updates kept, the newest
const receiptsKept = 20

// How an update ended
const (
	// Under way, or ended with no word, which a later look marks interrupted
	Going = "running"
	// The new program is in place and nothing is owed
	Success = "success"
	// The new program is in place and something is owed: a step after it, or what the person does
	Partial = "partial"
	// Nothing changed, or only what the reason says
	FailedOutcome = "failed"
	// The install does not update itself
	Refused = "refused"
	// The process ended part way
	Interrupted = "interrupted"
	// The channel's build can't read what this build wrote, so the install stays on this build
	Held = "held"
	// There was nothing newer to put in place
	Current = "current"
)

// One step of an update and how it went
type Step struct {
	Name   string    `json:"name"`
	OK     bool      `json:"ok"`
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
}

// Step of what an update asks of the person or owes when a process of the install runs the old version until it is started again
const StepRestart = "restart"

// Something an update owes after its change, and what retries it
type Followup struct {
	Step   string    `json:"step"`
	Reason string    `json:"reason"`
	Retry  string    `json:"retry,omitempty"`
	At     time.Time `json:"at"`
}

// One other icebath process of the install and what became of it in the update
type Handed struct {
	PID        int    `json:"pid"`
	Purpose    string `json:"purpose"`
	Profile    string `json:"profile"`
	Supervisor string `json:"supervisor,omitempty"`
	// What the update wanted of it, how it answered, and what came of it in the end
	Want    string `json:"want"`
	Answer  string `json:"answer,omitempty"`
	Outcome string `json:"outcome,omitempty"`
}

// What was kept before the update
type Backed struct {
	Snapshot string   `json:"snapshot,omitempty"`
	Archive  string   `json:"archive,omitempty"`
	Problems []string `json:"problems,omitempty"`
}

// One update of an install as its receipt keeps it, written as it begins and again at each step, so one killed part way shows how far it
// got
type Receipt struct {
	ID      string `json:"id"`
	Install string `json:"install"`
	Program string `json:"program"`
	PID     int    `json:"pid"`
	// How it was asked for: the screen, a slash command in a session or a chat, or a program over the service
	By      string    `json:"by"`
	Profile string    `json:"profile"`
	Started time.Time `json:"started"`
	// When it ended, and when the new program first ran and settled what the update owed
	Finished  time.Time `json:"finished,omitzero"`
	Completed time.Time `json:"completed,omitzero"`
	Outcome   string    `json:"outcome"`
	// Why it ended as it did, in a sentence
	Reason  string         `json:"reason,omitempty"`
	Route   string         `json:"route,omitempty"`
	Channel string         `json:"channel,omitempty"`
	From    install.Build  `json:"from"`
	To      *install.Build `json:"to,omitempty"`
	// Release or commit it put in place
	Target string `json:"target,omitempty"`
	// How the new program was checked
	Checked   string     `json:"checked,omitempty"`
	Backup    *Backed    `json:"backup,omitempty"`
	Steps     []Step     `json:"steps"`
	Followups []Followup `json:"followups,omitempty"`
	// What the person has to do, such as start a server again that no service manager runs
	Actions   []Followup `json:"actions,omitempty"`
	Processes []Handed   `json:"processes,omitempty"`
}

// Records the step and how it went
func (r *Receipt) step(name string, ok bool, detail string) {
	r.Steps = append(r.Steps, Step{Name: name, OK: ok, Detail: detail, At: time.Now()})
}

// Records what the update still owes
func (r *Receipt) owe(step, reason, retry string) {
	r.Followups = append(r.Followups, Followup{Step: step, Reason: reason, Retry: retry, At: time.Now()})
}

// Records what the person has to do
func (r *Receipt) ask(step, reason string) {
	r.Actions = append(r.Actions, Followup{Step: step, Reason: reason, At: time.Now()})
}

// Ends the receipt, partial when a change was made and something is owed
func (r *Receipt) finish(outcome, reason string) {
	if outcome == Success && (len(r.Followups) > 0 || len(r.Actions) > 0) {
		outcome = Partial
	}
	r.Outcome, r.Reason, r.Finished = outcome, cmp.Or(reason, r.Reason), time.Now()
}

// File of the receipt in the folder of receipts
func (r *Receipt) file(dir string) string {
	return filepath.Join(dir, "update-"+r.Started.UTC().Format("20060102-150405")+"-"+r.ID+".json")
}

// Folder of the receipts of the settings folder's updates
func (u *Updater) receipts() string {
	return filepath.Join(u.records(), "receipts")
}

// Serializes the writes of receipts in this process
var receiptWrites sync.Mutex

// Writes the receipt whole, with the copy of the newest beside it, and keeps the newest receipts alone
func writeReceipt(dir string, r *Receipt) error {
	receiptWrites.Lock()
	defer receiptWrites.Unlock()
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := fsx.Write(r.file(dir), data, 0o600); err != nil {
		return err
	}
	files := receiptFiles(dir)
	if len(files) > 0 && files[0] == r.file(dir) {
		if err := fsx.Write(filepath.Join(dir, "latest.json"), data, 0o600); err != nil {
			return err
		}
	}
	for len(files) > receiptsKept {
		os.Remove(files[len(files)-1])
		files = files[:len(files)-1]
	}
	return nil
}

// Files of the receipts in the folder, newest first
func receiptFiles(dir string) []string {
	found, _ := filepath.Glob(filepath.Join(dir, "update-*.json"))
	slices.Sort(found)
	slices.Reverse(found)
	return found
}

// Receipts in the folder, newest first, of every install or of the one named
func readReceipts(dir, id string) []Receipt {
	var out []Receipt
	for _, path := range receiptFiles(dir) {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var r Receipt
		if json.Unmarshal(data, &r) == nil && (id == "" || r.Install == id) {
			out = append(out, r)
		}
	}
	return out
}

// The receipt of the id, or whose id starts with it; false when there is none, or several
func readReceipt(dir, id string) (Receipt, bool) {
	var found []Receipt
	for _, r := range readReceipts(dir, "") {
		if r.ID == id {
			return r, true
		}
		if id != "" && strings.HasPrefix(r.ID, id) {
			found = append(found, r)
		}
	}
	if len(found) == 1 {
		return found[0], true
	}
	return Receipt{}, false
}

// Writes the receipt, a failure to write it said in the log and never ending the update
func (u *Updater) keep(r *Receipt) {
	if err := writeReceipt(u.receipts(), r); err != nil {
		log.Warn().Err(err).Str("update", r.ID).Msg("The receipt of the update could not be written")
	}
}

// File of the log of the updates of the settings folder
func (u *Updater) Log() string {
	return filepath.Join(u.records(), "update.log")
}

// Serializes the writes of the update log in this process
var logWrites sync.Mutex

// Adds a line of an update to the update log, each line of it masked, written as every log of icebath is: turned over past the size the
// settings give, several processes writing it safely
func (u *Updater) note(update, line string) {
	logWrites.Lock()
	defer logWrites.Unlock()
	var text strings.Builder
	for _, part := range strings.Split(strings.TrimRight(line, "\n"), "\n") {
		fmt.Fprintf(&text, "%s [%s] %s\n", time.Now().UTC().Format(time.RFC3339), update, redact.Logged(part))
	}
	file := logs.File(u.config, u.Log())
	defer file.Close()
	file.Write([]byte(text.String()))
}

// Marks the receipts of updates of the install still under way as interrupted, with the last step they reached, the lock of the install's
// updates held so none of them runs; those marked
func (u *Updater) interrupted(id string) []Receipt {
	var marked []Receipt
	for _, r := range readReceipts(u.receipts(), id) {
		if r.Outcome != Going {
			continue
		}
		last := "its start"
		if len(r.Steps) > 0 {
			last = r.Steps[len(r.Steps)-1].Name
		}
		r.finish(Interrupted, "The process running the update ended part way, after "+last+".")
		u.keep(&r)
		marked = append(marked, r)
	}
	return marked
}
