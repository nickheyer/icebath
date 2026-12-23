package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// runScript executes a job script in the job's working directory (or scripts directory) and returns its combined output.
func (s *Scheduler) runScript(ctx context.Context, cfg *config.Config, job *Job, script string) (string, error) {
	argv, err := s.host.Script(cfg, script, job.Interpreter)
	if err != nil {
		return "", err
	}
	ran, err := s.host.Exec(ctx, cfg, runner.Process{Argv: argv, Name: "Script " + script, Dir: cmp.Or(job.Workdir, runner.Scripts(cfg)),
		Limit: cfg.GetDuration(cronconfig.Script), Env: map[string]string{"ICEBATH_CRON_JOB_ID": job.ID}, Purpose: "cron script"})
	// A script stopped at its limit, while the run itself carried on, ran out of time rather than failing.
	if errors.Is(err, runner.ErrOverLimit) {
		err = fmt.Errorf("%w %w", errScriptTimeout, err)
	}
	// Secrets in the script's output are masked before it reaches the prompt, the saved output or a failure notice.
	command := strings.Join(argv, " ")
	output := strings.TrimSpace(strings.Join([]string{terminal.Redact(cfg, ran.Out, command, false), terminal.Redact(cfg, ran.Err, command,
		false)}, "\n"))
	return output, err
}

// errScriptTimeout marks a pre-run script stopped at its time limit.
var errScriptTimeout = errors.New("The job script timed out.")

// asleep reports whether the script's final output line is JSON setting wakeAgent to false.
func asleep(output string) bool {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	var gate struct {
		Wake *bool `json:"wakeAgent"`
	}
	last := strings.TrimSpace(lines[len(lines)-1])
	return strings.HasPrefix(last, "{") && json.Unmarshal([]byte(last), &gate) == nil && gate.Wake != nil && !*gate.Wake
}

// maxMonitorBytes caps HTTP monitor response reads, and maxMonitorShown and maxMonitorDiff bound prompt inclusion.
const (
	maxMonitorBytes = 256 << 10
	maxMonitorShown = 8000
	maxMonitorDiff  = 4000
	// monitorLimit is the HTTP timeout for URL monitors.
	monitorLimit = 30 * time.Second
)

// observe fetches the current output from the job's monitor script or HTTP(S) URL, enforcing web safety rules.
func (s *Scheduler) observe(ctx context.Context, cfg *config.Config, job *Job) (string, error) {
	if job.MonitorScript != "" {
		return s.runScript(ctx, cfg, job, job.MonitorScript)
	}
	address := strings.TrimSpace(job.MonitorURL)
	switch {
	case !strings.HasPrefix(strings.ToLower(address), "http://") && !strings.HasPrefix(strings.ToLower(address), "https://"):
		return "", fmt.Errorf("Monitor URL %s must start with http:// or https://.", address)
	case web.Blocked(cfg, address) != nil:
		return "", fmt.Errorf("Monitor URL %s is blocked by the profile's web blocklist.", address)
	case !web.SafeURL(cfg, address):
		return "", fmt.Errorf("Monitor URL %s targets a private or internal network, which is not allowed.", address)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("User-Agent", "icebath-cron-monitor")
	response, err := web.Client(cfg, monitorLimit, true).Do(request)
	if err != nil {
		return "", fmt.Errorf("Monitor failed to fetch %s: %v.", address, err)
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		return "", fmt.Errorf("Monitor URL %s returned status %s.", address, response.Status)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxMonitorBytes))
	return strings.ToValidUTF8(string(body), "�"), err
}

// monitor checks the job's monitor source for changes since the last snapshot and returns a prompt diff section when changed.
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
	block := "## First monitor check\n\nThis is the initial check on the monitored source, so no previous baseline exists.\n\n" + current
	if last != "" {
		before, _ := os.ReadFile(store.snapshot(job.ID))
		changes := strings.TrimRight(diff.Unified(diff.Lines(string(before)), diff.Lines(output), "previous", "current", 3), "\n")
		if utf8.RuneCountInString(changes) > maxMonitorDiff {
			changes = strs.Head(changes, maxMonitorDiff) + "\n... [diff cut]"
		}
		block = "## Monitor change detected\n\nThe monitored source output changed since the last run.\n\n### Changes\n\n```diff\n" +
			changes + "\n```\n\n" + current
	}
	if err := fsx.Write(store.snapshot(job.ID), []byte(output), 0o600); err != nil {
		return "", false, err
	}
	job.MonitorState = &MonitorState{LastOutputHash: hash, LastChangedAt: time.Now()}
	return block, true, nil
}
