package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Runs the job's script with the profile's environment, the credentials commands may not see left out, in the job's folder or else the
// scripts folder: its output and whether it exited well
func (s *Scheduler) runScript(ctx context.Context, cfg *config.Config, job *Job, script string) (string, error) {
	argv, err := s.host.Script(cfg, script, job.Interpreter)
	if err != nil {
		return "", err
	}
	ran, err := s.host.Exec(ctx, cfg, runner.Process{Argv: argv, Name: "The script " + script, Dir: cmp.Or(job.Workdir, runner.Scripts(cfg)),
		Limit: cfg.GetDuration(cronconfig.Script), Env: map[string]string{"ICEBATH_CRON_JOB_ID": job.ID}, Purpose: "cron script"})
	output := strings.TrimSpace(strings.Join([]string{ran.Out, ran.Err}, "\n"))
	return output, err
}

// Whether the output of the script asks that the agent not be woken: a last line of JSON with wakeAgent false
func asleep(output string) bool {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	var gate struct {
		Wake *bool `json:"wakeAgent"`
	}
	last := strings.TrimSpace(lines[len(lines)-1])
	return strings.HasPrefix(last, "{") && json.Unmarshal([]byte(last), &gate) == nil && gate.Wake != nil && !*gate.Wake
}

// maxMonitorBytes is the read limit for a monitor's source. maxMonitorShown and maxMonitorDiff are the model's context budgets, in
// characters, for the source's output and for its changes in a job's prompt: longer text is cut and ends with the "... [output cut]" or
// "... [diff cut]" marker.
const (
	maxMonitorBytes = 256 << 10
	maxMonitorShown = 8000
	maxMonitorDiff  = 4000
	// Longest a monitor waits for its address
	monitorLimit = 30 * time.Second
)

// What the monitor's source gives now: its script's output, or the body of its address read as the web tools read one, so it never
// reaches an address of this computer's network the profile keeps them from
func (s *Scheduler) observe(ctx context.Context, cfg *config.Config, job *Job) (string, error) {
	if job.MonitorScript != "" {
		return s.runScript(ctx, cfg, job, job.MonitorScript)
	}
	address := strings.TrimSpace(job.MonitorURL)
	switch {
	case !strings.HasPrefix(strings.ToLower(address), "http://") && !strings.HasPrefix(strings.ToLower(address), "https://"):
		return "", fmt.Errorf("The monitor's address %s must start with http:// or https://.", address)
	case web.Blocked(cfg, address) != nil:
		return "", fmt.Errorf("The monitor's address %s is blocked by the profile's web blocklist.", address)
	case !web.SafeURL(cfg, address):
		return "", fmt.Errorf("The monitor's address %s reaches a private or internal network, which the profile does not allow.", address)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("User-Agent", "icebath-cron-monitor")
	response, err := web.Client(cfg, monitorLimit, true).Do(request)
	if err != nil {
		return "", fmt.Errorf("The monitor could not read %s: %v.", address, err)
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		return "", fmt.Errorf("The monitor's address %s answered %s.", address, response.Status)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxMonitorBytes))
	return strings.ToValidUTF8(string(body), "�"), err
}

// The section of the prompt of what the monitor saw change, empty when nothing did. The first look gives what it sees as a baseline
func (s *Scheduler) monitor(ctx context.Context, cfg *config.Config, store *Store, job *Job) (string, bool, error) {
	output, err := s.observe(ctx, cfg, job)
	if err != nil {
		return "", false, err
	}
	sum := sha256.Sum256([]byte(output))
	hash := hex.EncodeToString(sum[:])
	last := ""
	if job.MonitorState != nil {
		last = job.MonitorState.LastOutputHash
	}
	if last == hash {
		return "", false, nil
	}
	shown := output
	if utf8.RuneCountInString(shown) > maxMonitorShown {
		shown = strs.Head(shown, maxMonitorShown) + "\n... [output cut]"
	}
	current := "### Current output\n\n```\n" + shown + "\n```"
	block := "## First monitor check\n\nThis is the first check on the job's source, so there is nothing earlier to compare " +
		"it with.\n\n" + current
	if last != "" {
		before, _ := os.ReadFile(store.snapshot(job.ID))
		changes := strings.TrimRight(diff.Unified(diff.Lines(string(before)), diff.Lines(output), "previous", "current", 3), "\n")
		if utf8.RuneCountInString(changes) > maxMonitorDiff {
			changes = strs.Head(changes, maxMonitorDiff) + "\n... [diff cut]"
		}
		block = "## The monitor saw a change\n\nThe watched source's output changed since the last run.\n\n### Changes\n\n```diff\n" +
			changes + "\n```\n\n" + current
	}
	if err := fsx.Write(store.snapshot(job.ID), []byte(output), 0o600); err != nil {
		return "", false, err
	}
	job.MonitorState = &MonitorState{LastOutputHash: hash, LastChangedAt: time.Now()}
	return block, true, nil
}
