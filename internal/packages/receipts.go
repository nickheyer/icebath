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
	// Zero if the operation did not complete.
	Finished time.Time `json:"finished,omitzero"`
	OK       bool      `json:"ok"`
	// Target names, or empty for operations over all packages.
	Names    []string `json:"names"`
	Steps    []Step   `json:"steps"`
	Warnings []string `json:"warnings"`
	// Refusal reason if on-demand installation was blocked.
	Refusal string `json:"refusal,omitempty"`
	mu      sync.Mutex
	// The receiver of the run, told each step, warning and refusal as they are recorded when it is a Recorder
	told Recorder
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
	if r.told != nil {
		r.told.Refused(detail)
	}
}

// receiptsDir returns the directory storing run receipts for the active profile.
func (h *Packages) receiptsDir(cfg *config.Config) string {
	return filepath.Join(h.own(cfg.Profile()), "runs")
}

// finish finalizes receipt r, writes it under the directory lock, and prunes old receipts beyond runsKept.
func (h *Packages) finish(cfg *config.Config, r *Receipt, ok bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.OK, r.Finished = ok, time.Now().UTC()
	r.mu.Unlock()
	dir := h.receiptsDir(cfg)
	release, err := fsx.Lock(context.Background(), filepath.Join(dir, ".runs.lock"), -1)
	if err != nil {
		return
	}
	defer release()
	name := fmt.Sprintf("run-%s-%s-%d-%s.json", r.Started.Format("20060102T150405.000000Z"), r.Kind, os.Getpid(), strs.Random(8))
	if writeJSON(filepath.Join(dir, name), r) != nil {
		return
	}
	runs := receiptFiles(dir)
	for _, stale := range runs[:max(0, len(runs)-runsKept)] {
		os.Remove(filepath.Join(dir, stale))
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

// History returns recorded Receipts for the active profile, newest first.
func (h *Packages) History(cfg *config.Config) []*Receipt {
	dir := h.receiptsDir(cfg)
	var out []*Receipt
	for _, name := range slices.Backward(receiptFiles(dir)) {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var r Receipt
		if json.Unmarshal(data, &r) == nil && r.Schema == 2 {
			out = append(out, &r)
		}
	}
	return out
}
