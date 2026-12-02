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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Runs kept of past operations
const runsKept = 30

// What a run changed
type Kind string

const (
	KindInstall Kind = "install"
	KindRemove  Kind = "remove"
	KindCheck   Kind = "check"
	KindUpdate  Kind = "update"
	KindPin     Kind = "pin"
	KindClean   Kind = "clean"
)

// Record of one run of the package manager: what it was about, each step, the warnings, any refusal and how it ended
type Receipt struct {
	Schema  int       `json:"schema"`
	Kind    Kind      `json:"kind"`
	Started time.Time `json:"started"`
	// Zero when it did not finish
	Finished time.Time `json:"finished,omitzero"`
	OK       bool      `json:"ok"`
	// Programs it was about, every one when empty
	Names    []string `json:"names"`
	Steps    []Step   `json:"steps"`
	Warnings []string `json:"warnings"`
	// Why it refused to install something, empty when it did not
	Refusal string `json:"refusal,omitempty"`
	mu      sync.Mutex
}

// One thing a run did to one program or Python set
type Step struct {
	// What a person calls what it was about
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	// What happened, such as the version it moved to, or why it failed
	Detail string `json:"detail,omitempty"`
	// File holding the whole output of what failed, empty when there is none
	Log string    `json:"log,omitempty"`
	At  time.Time `json:"at"`
}

type receiptKey struct{}

// Context recording into a new receipt of the kind, about the names given
func beginReceipt(ctx context.Context, kind Kind, names []string) (context.Context, *Receipt) {
	r := &Receipt{Schema: 2, Kind: kind, Started: time.Now().UTC(), Names: slices.Clone(names), Steps: []Step{}, Warnings: []string{}}
	return context.WithValue(ctx, receiptKey{}, r), r
}

// Receipt the context records into, nil outside an operation
func receiptOf(ctx context.Context) *Receipt {
	r, _ := ctx.Value(receiptKey{}).(*Receipt)
	return r
}

func (r *Receipt) step(name string, ok bool, detail, log string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Steps = append(r.Steps, Step{Name: name, OK: ok, Detail: detail, Log: log, At: time.Now().UTC()})
}

// Records a failure as a step, with the file of the whole output of what failed when it has one
func (r *Receipt) failed(name string, err error) {
	log := ""
	if ie, ok := errors.AsType[*InstallError](err); ok {
		log = ie.Log
	}
	r.step(name, false, err.Error(), log)
}

func (r *Receipt) warn(message string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Warnings = append(r.Warnings, message)
}

func (r *Receipt) refuse(detail string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Refusal = detail
}

// Folder of the receipts of the runs a profile started
func (h *Packages) receiptsDir(cfg *config.Config) string {
	return filepath.Join(h.own(cfg.Profile()), "runs")
}

// Ends the receipt and keeps it with the runs of the profile under the folder's lock, by every process of the machine, the oldest past the
// limit removed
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

// Receipt files of the folder, oldest first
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

// Past runs a profile started, newest first; a receipt that does not read is left out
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
