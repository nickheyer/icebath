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

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// receiptsKept is the maximum number of update receipts retained.
const receiptsKept = 20

// Update outcome constants.
const (
	// Update is in progress or crashed without finalizing.
	Going = "running"
	// New binary installed with no remaining tasks.
	Success = "success"
	// New binary installed with pending follow-up tasks or user actions.
	Partial = "partial"
	// Update failed before completing.
	FailedOutcome = "failed"
	// Installation is not eligible for self-update.
	Refused = "refused"
	// Update process terminated before completion.
	Interrupted = "interrupted"
	// Target uses an older data format, so the update was deferred.
	Held = "held"
	// Already on the latest version.
	Current = "current"
)

// Step records a single update phase and its result.
type Step struct {
	Name   string    `json:"name"`
	OK     bool      `json:"ok"`
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
}

// StepRestart identifies restart follow-ups or user actions.
const StepRestart = "restart"

// Followup records a pending post-update task or required user action.
type Followup struct {
	Step   string    `json:"step"`
	Reason string    `json:"reason"`
	Retry  string    `json:"retry,omitempty"`
	At     time.Time `json:"at"`
}

// Action taken on another installation process during an update.
type Handed struct {
	PID        int    `json:"pid"`
	Purpose    string `json:"purpose"`
	Profile    string `json:"profile"`
	Supervisor string `json:"supervisor,omitempty"`
	// Requested action, process response, and final outcome.
	Want    string `json:"want"`
	Answer  string `json:"answer,omitempty"`
	Outcome string `json:"outcome,omitempty"`
}

// Backed records the pre-update backup snapshot and archive paths.
type Backed struct {
	Snapshot string   `json:"snapshot,omitempty"`
	Archive  string   `json:"archive,omitempty"`
	Problems []string `json:"problems,omitempty"`
}

// Receipt persists the state and steps of an update run.
type Receipt struct {
	ID      string `json:"id"`
	Install string `json:"install"`
	Program string `json:"program"`
	PID     int    `json:"pid"`
	// Trigger source: client, slash, chat, or service.
	By      string    `json:"by"`
	Profile string    `json:"profile"`
	Started time.Time `json:"started"`
	// Completion and post-update task timestamps.
	Finished  time.Time `json:"finished,omitzero"`
	Completed time.Time `json:"completed,omitzero"`
	Outcome   string    `json:"outcome"`
	// Short summary explaining the final outcome.
	Reason  string         `json:"reason,omitempty"`
	Route   string         `json:"route,omitempty"`
	Channel string         `json:"channel,omitempty"`
	From    install.Build  `json:"from"`
	To      *install.Build `json:"to,omitempty"`
	// Installed release tag or commit.
	Target string `json:"target,omitempty"`
	// Verification method used for the new binary.
	Checked   string     `json:"checked,omitempty"`
	Backup    *Backed    `json:"backup,omitempty"`
	Steps     []Step     `json:"steps"`
	Followups []Followup `json:"followups,omitempty"`
	// Required user actions, such as restarting an unsupervised server.
	Actions   []Followup `json:"actions,omitempty"`
	Processes []Handed   `json:"processes,omitempty"`
}

// step appends a completed step to the receipt.
func (r *Receipt) step(name string, ok bool, detail string) {
	r.Steps = append(r.Steps, Step{Name: name, OK: ok, Detail: detail, At: time.Now()})
}

// owe appends a pending follow-up task to the receipt.
func (r *Receipt) owe(step, reason, retry string) {
	r.Followups = append(r.Followups, Followup{Step: step, Reason: reason, Retry: retry, At: time.Now()})
}

// ask appends a required user action to the receipt.
func (r *Receipt) ask(step, reason string) {
	r.Actions = append(r.Actions, Followup{Step: step, Reason: reason, At: time.Now()})
}

// finish sets the final outcome, promoting Success to Partial when follow-ups remain.
func (r *Receipt) finish(outcome, reason string) {
	if outcome == Success && (len(r.Followups) > 0 || len(r.Actions) > 0) {
		outcome = Partial
	}
	r.Outcome, r.Reason, r.Finished = outcome, cmp.Or(reason, r.Reason), time.Now()
}

// clone returns an independent deep copy of r.
func (r *Receipt) clone() Receipt {
	out := *r
	if r.To != nil {
		to := *r.To
		out.To = &to
	}
	if r.Backup != nil {
		backed := *r.Backup
		backed.Problems = slices.Clone(r.Backup.Problems)
		out.Backup = &backed
	}
	out.Steps = slices.Clone(r.Steps)
	out.Followups = slices.Clone(r.Followups)
	out.Actions = slices.Clone(r.Actions)
	out.Processes = slices.Clone(r.Processes)
	return out
}

// file returns the receipt file path in dir.
func (r *Receipt) file(dir string) string {
	return filepath.Join(dir, "update-"+r.Started.UTC().Format("20060102-150405")+"-"+r.ID+".json")
}

// receipts returns the receipts directory path.
func (u *Updater) receipts() string {
	return filepath.Join(u.records(), "receipts")
}

// receiptWrites serializes receipt writes within this process.
var receiptWrites sync.Mutex

// writeReceipt writes the receipt, updates latest.json if newest, and prunes old receipts.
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

// receiptFiles returns receipt file paths in dir, newest first.
func receiptFiles(dir string) []string {
	found, _ := filepath.Glob(filepath.Join(dir, "update-*.json"))
	slices.Sort(found)
	slices.Reverse(found)
	return found
}

// readReceipts loads receipts in dir, newest first, optionally filtered by install ID.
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

// readReceipt finds a single receipt by exact ID or unique prefix.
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

// keep saves the receipt and logs any write error without failing the update.
func (u *Updater) keep(r *Receipt) {
	if err := writeReceipt(u.receipts(), r); err != nil {
		log.Warn().Err(err).Str("update", r.ID).Msg("Failed to write update receipt")
	}
}

// Log returns the update log file path.
func (u *Updater) Log() string {
	return filepath.Join(u.records(), "update.log")
}

// logWrites serializes update log writes within this process.
var logWrites sync.Mutex

// note appends redacted lines to the rotating update log.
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

// interrupted marks any in-progress receipts for id as Interrupted while holding the update lock.
func (u *Updater) interrupted(id string) []Receipt {
	var marked []Receipt
	for _, r := range readReceipts(u.receipts(), id) {
		if r.Outcome != Going {
			continue
		}
		last := "startup"
		if len(r.Steps) > 0 {
			last = r.Steps[len(r.Steps)-1].Name
		}
		r.finish(Interrupted, "The update process exited unexpectedly after "+last+".")
		u.keep(&r)
		marked = append(marked, r)
	}
	return marked
}
