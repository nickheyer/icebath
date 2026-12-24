package packages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum operation receipts retained per profile.
const runsKept = 30

// Kind identifies the package operation recorded in a Receipt.
type Kind string

// Kinds of package operation a Receipt records.
const (
	KindInstall Kind = "install"
	KindRemove  Kind = "remove"
	KindCheck   Kind = "check"
	KindUpdate  Kind = "update"
	KindPin     Kind = "pin"
	KindClean   Kind = "clean"
)

// Receipt records the outcome, steps, warnings, and any refusal for a package operation.
type Receipt struct {
	Schema  int       `json:"schema"`
	Kind    Kind      `json:"kind"`
	Started time.Time `json:"started"`
	// Zero while the run is in progress, and for a run cut short when its server process stopped
	Finished time.Time `json:"finished,omitzero"`
	OK       bool      `json:"ok"`
	// Target names, or empty for operations over all packages.
	Names    []string `json:"names"`
	Steps    []Step   `json:"steps"`
	Warnings []string `json:"warnings"`
	// Refusal reason if on-demand installation was blocked.
	Refusal string `json:"refusal,omitempty"`
	// True while a server process still runs the run, which History reads from the lock the run holds until it ends
	Running bool `json:"-"`
	mu      sync.Mutex
	// The receiver of the run, told each step, warning and refusal as they are recorded when it is a Recorder
	told Recorder
	// The profile's receipts folder and this receipt's file in it, both empty when the receipt stays in memory
	dir, file string
	// Releases the lock the run holds until it ends, or nil when the run has not taken it
	held func()
}

// Step records the outcome of one package or Python set within a Receipt.
type Step struct {
	// Display name of the item.
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	// Status summary, new version, or failure reason.
	Detail string `json:"detail,omitempty"`
	// Path to full failure log file, if any.
	Log string    `json:"log,omitempty"`
	At  time.Time `json:"at"`
}

type receiptKey struct{}

// beginReceipt creates a Receipt and attaches it to ctx. A reporter that is a Recorder is told what the receipt records as it does.
func beginReceipt(ctx context.Context, kind Kind, names []string, rep Reporter) (context.Context, *Receipt) {
	r := &Receipt{Schema: 2, Kind: kind, Started: time.Now().UTC(), Names: slices.Clone(names), Steps: []Step{}, Warnings: []string{}}
	r.told, _ = rep.(Recorder)
	return context.WithValue(ctx, receiptKey{}, r), r
}

// begin starts a run's receipt for cfg's profile and writes it at once, unfinished, so History lists the run even when its server
// process stops before the run ends. Each step, warning and refusal writes it again, and finish writes it a last time.
func (h *Packages) begin(ctx context.Context, cfg *config.Config, kind Kind, names []string, rep Reporter) (context.Context, *Receipt) {
	ctx, r := beginReceipt(ctx, kind, names, rep)
	r.dir = h.receiptsDir(cfg)
	r.file = fmt.Sprintf("run-%s-%s-%d-%s.json", r.Started.Format("20060102T150405.000000Z"), r.Kind, os.Getpid(), strs.Random(8))
	r.save()
	return ctx, r
}

// receiptOf returns the Receipt attached to ctx, or nil.
func receiptOf(ctx context.Context) *Receipt {
	r, _ := ctx.Value(receiptKey{}).(*Receipt)
	return r
}

// step records the outcome of one program or Python set, and tells the receiver of the run.
func (r *Receipt) step(name string, ok bool, detail, log string) {
	if r == nil {
		return
	}
	step := Step{Name: name, OK: ok, Detail: detail, Log: log, At: time.Now().UTC()}
	r.mu.Lock()
	r.Steps = append(r.Steps, step)
	r.mu.Unlock()
	r.save()
	if r.told != nil {
		r.told.Stepped(step)
	}
}

// failed records a failed step and its associated log path if err is an InstallError.
func (r *Receipt) failed(name string, err error) {
	log := ""
	if ie, ok := errors.AsType[*InstallError](err); ok {
		log = ie.Log
	}
	r.step(name, false, err.Error(), log)
}

// warn records a problem that did not fail the run, and tells the receiver of the run.
func (r *Receipt) warn(message string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.Warnings = append(r.Warnings, message)
	r.mu.Unlock()
	r.save()
	if r.told != nil {
		r.told.Warned(message)
	}
}

// refuse records why the run refused to install a program, and tells the receiver of the run.
func (r *Receipt) refuse(detail string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.Refusal = detail
	r.mu.Unlock()
	r.save()
	if r.told != nil {
		r.told.Refused(detail)
	}
}

// receiptsDir returns the directory storing run receipts for the active profile.
func (h *Packages) receiptsDir(cfg *config.Config) string {
	return filepath.Join(h.own(cfg.Profile()), "runs")
}

// finish records whether the run succeeded and writes receipt r a last time.
func (r *Receipt) finish(ok bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.OK, r.Finished = ok, time.Now().UTC()
	r.mu.Unlock()
	r.save()
}

// settle ends receipt r when its run ended without finish, so the run's lock never outlives the run. When the run's function panicked
// and the server recovered the panic and kept running, settle records the run as failed, with a failed step that gives the panic, then
// panics again with the same value. After finish it does nothing.
func (r *Receipt) settle() {
	recovered := recover()
	if r != nil {
		r.mu.Lock()
		open := r.Finished.IsZero()
		if open && recovered != nil {
			// The step is kept without telling the run's receiver, which may be the code that panicked.
			about := strs.And(r.Names)
			if about == "" {
				about = "All programs"
			}
			detail := fmt.Sprintf("The run stopped unexpectedly: %v. This is an icebath bug.", recovered)
			r.Steps = append(r.Steps, Step{Name: about, Detail: detail, At: time.Now().UTC()})
		}
		r.mu.Unlock()
		if open {
			r.finish(false)
		}
	}
	if recovered != nil {
		panic(recovered)
	}
}

// save writes receipt r to the file named when its run began, then prunes the folder (prune). Until the run ends it holds a lock file
// beside the receipt, which it releases and deletes after the last write, so History tells a run in progress from one cut short when
// its server process stopped. The folder's lock serializes every save and prune in the folder. A save that cannot take it still writes
// the receipt and takes or releases the run's lock, and leaves the pruning to a later save. A receipt that stays in memory is never
// written.
func (r *Receipt) save() {
	if r.dir == "" {
		return
	}
	release, err := fsx.Lock(context.Background(), filepath.Join(r.dir, ".runs.lock"), -1)
	locked := err == nil
	if locked {
		defer release()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	lock := filepath.Join(r.dir, runLock(r.file))
	if r.held == nil && r.Finished.IsZero() {
		// Under the folder's lock, a prune never deletes the lock file between its creation and its lock. Without it, a prune elsewhere
		// that deleted the new file makes TryLock fail, and the next save tries again.
		r.held, _, _ = fsx.TryLock(lock)
	}
	err = writeJSON(filepath.Join(r.dir, r.file), r)
	if r.held != nil && !r.Finished.IsZero() {
		r.held()
		r.held = nil
		os.Remove(lock)
	}
	if locked && err == nil {
		prune(r.dir)
	}
}

// runLock returns the name of the lock file that the run with receipt file holds until it ends.
func runLock(file string) string {
	return "." + strings.TrimSuffix(file, ".json") + ".lock"
}

// prune deletes the oldest receipts in dir beyond runsKept, except a receipt for a run in progress, and deletes each run lock that is no
// longer held. The caller holds the folder's lock.
func prune(dir string) {
	runs := receiptFiles(dir)
	for _, stale := range runs[:max(0, len(runs)-runsKept)] {
		if _, running := fsx.Holding(filepath.Join(dir, runLock(stale))); !running {
			os.Remove(filepath.Join(dir, stale))
		}
	}
	locks, _ := filepath.Glob(filepath.Join(dir, ".run-*.lock"))
	for _, lock := range locks {
		if _, held := fsx.Holding(lock); !held {
			os.Remove(lock)
		}
	}
}

// receiptFiles returns sorted receipt filenames in dir, oldest first.
func receiptFiles(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var runs []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "run-") && strings.HasSuffix(e.Name(), ".json") {
			runs = append(runs, e.Name())
		}
	}
	slices.Sort(runs)
	return runs
}

// History returns recorded Receipts for the active profile, newest first. An unfinished run is Running while a server process still
// holds its run lock.
func (h *Packages) History(cfg *config.Config) []*Receipt {
	dir := h.receiptsDir(cfg)
	var out []*Receipt
	for _, name := range slices.Backward(receiptFiles(dir)) {
		r, ok := readReceipt(filepath.Join(dir, name))
		if !ok {
			continue
		}
		if r.Finished.IsZero() {
			if _, r.Running = fsx.Holding(filepath.Join(dir, runLock(name))); !r.Running {
				// A run writes its last record before it releases its lock, so a run that ended after the first read reads as ended now.
				if again, ok := readReceipt(filepath.Join(dir, name)); ok {
					r = again
				}
			}
		}
		out = append(out, r)
	}
	return out
}

// readReceipt reads the receipt at path, or reports false when the file cannot be read or holds another schema.
func readReceipt(path string) (*Receipt, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var r Receipt
	if json.Unmarshal(data, &r) != nil || r.Schema != 2 {
		return nil, false
	}
	return &r, true
}
