package packages

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// recording is a Reporter that takes typed progress and the record of a run, as a Connect stream does.
type recording struct {
	lines    []string
	progress []Advance
	steps    []Step
	warnings []string
	refusals []string
}

func (r *recording) Line(text string, _ Tone) { r.lines = append(r.lines, text) }
func (r *recording) Status(string)            {}
func (r *recording) Live() bool               { return false }
func (r *recording) Progress(update Advance)  { r.progress = append(r.progress, update) }
func (r *recording) Stepped(step Step)        { r.steps = append(r.steps, step) }
func (r *recording) Warned(message string)    { r.warnings = append(r.warnings, message) }
func (r *recording) Refused(detail string)    { r.refusals = append(r.refusals, detail) }

// said returns the progress update at index update.
func (r *recording) said(update int) Advance { return r.progress[update] }

// took reports whether the receiver got exactly updates progress updates.
func (r *recording) took(updates int) bool { return len(r.progress) == updates }

// wrote reports whether a line the receiver got contains line.
func (r *recording) wrote(line string) bool {
	return strings.Contains(strings.Join(r.lines, "\n"), line)
}

// TestProgressIsTypedForAReceiverThatTakesIt verifies that a receiver taking typed progress gets the stage, the program and the bytes of
// a download, an unpack, the clearing update, and a labelled step, instead of Status text.
func TestProgressIsTypedForAReceiverThatTakesIt(t *testing.T) {
	r := &recording{}
	bar := newProgress(r, "node")
	bar.report(StageDownload, 50, 100, "")
	bar.report(StageUnpack, 0, 0, "")
	bar.finish()
	step := newLiveStep(r, "Resolving packages", "")
	step.close(true)
	if !r.took(5) {
		t.Fatalf("progress = %+v, want five updates", r.progress)
	}
	if got := r.said(0); got.Stage != StageDownload || got.Program != "node" || got.Done != 50 || got.Total != 100 ||
		!strings.Contains(got.Text, "50%") {
		t.Errorf("download update = %+v, want node at 50 of 100 bytes", got)
	}
	if got := r.said(1); got.Stage != StageUnpack || got.Program != "node" || got.Text != "Unpacking node..." {
		t.Errorf("unpack update = %+v", got)
	}
	if got := r.said(2); got.Text != "" {
		t.Errorf("finishing update = %+v, want it to clear the progress", got)
	}
	if got := r.said(3); got.Stage != StageStep || got.Program != "" || got.Text != "Resolving packages..." {
		t.Errorf("step update = %+v", got)
	}
	if got := r.said(4); got.Text != "" || !r.wrote("Resolving packages.") {
		t.Errorf("closing the step sent %+v and wrote %q, want the progress cleared and the step said done", got, r.lines)
	}
}

// TestTheRunIsToldAsItIsRecorded verifies that a receiver taking the record of a run is told each step, warning and refusal as the
// receipt records it, and that a receipt with any other receiver still records them.
func TestTheRunIsToldAsItIsRecorded(t *testing.T) {
	r := &recording{}
	ctx, receipt := beginReceipt(context.Background(), KindInstall, []string{"node"}, r)
	receiptOf(ctx).step("node", false, "The download failed.", "step.log")
	receiptOf(ctx).warn("An optional program could not be installed.")
	receiptOf(ctx).refuse("Downloads when needed are off.")
	if len(r.steps) != 1 || r.steps[0].Name != "node" || r.steps[0].OK || r.steps[0].Log != "step.log" {
		t.Errorf("steps told = %+v, want the failed node step with its log", r.steps)
	}
	if len(r.warnings) != 1 || len(r.refusals) != 1 {
		t.Errorf("warnings told = %q and refusals told = %q, want one of each", r.warnings, r.refusals)
	}
	if len(receipt.Steps) != 1 || len(receipt.Warnings) != 1 || receipt.Refusal == "" {
		t.Errorf("receipt = %+v, want the step, the warning and the refusal recorded", receipt)
	}
	ctx, kept := beginReceipt(context.Background(), KindCheck, nil, quiet{})
	receiptOf(ctx).step("node", true, "Works", "")
	if len(kept.Steps) != 1 {
		t.Errorf("a receipt with a quiet receiver recorded %+v, want the step", kept.Steps)
	}
}

// TestTailKeepsTheEndOfALog verifies that Tail returns the last lines of a log, never the line its read cut in two, and nothing when
// there is no log.
func TestTailKeepsTheEndOfALog(t *testing.T) {
	dir := t.TempDir()
	short := filepath.Join(dir, "short.log")
	var b strings.Builder
	for i := 1; i <= 50; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	if err := os.WriteFile(short, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(Tail(short), "\n")
	if len(lines) != tailLines || lines[0] != "line 21" || lines[len(lines)-1] != "line 50" {
		t.Errorf("Tail of 50 lines = %q, want lines 21 to 50", lines)
	}
	long := filepath.Join(dir, "long.log")
	b.Reset()
	for i := 1; i <= 2000; i++ {
		fmt.Fprintf(&b, "entry %04d of the build output\n", i)
	}
	if err := os.WriteFile(long, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(Tail(long), "\n") {
		if !strings.HasPrefix(line, "entry ") || !strings.HasSuffix(line, "of the build output") {
			t.Fatalf("Tail of a long log holds %q, want whole lines only", line)
		}
	}
	if Tail("") != "" || Tail(filepath.Join(dir, "missing.log")) != "" {
		t.Error("Tail of no log is not empty")
	}
}
