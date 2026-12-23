package pipeline

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	pipelineconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
)

// TestEmptyJobIDsPickTheLatestQualifyingMeeting verifies that a retry without a job ID picks the latest failed meeting or meeting with
// a retry pending, that a read without one picks the latest summarized meeting, that each says why when there is none, and that jobs
// filter by several statuses at once.
func TestEmptyJobIDsPickTheLatestQualifyingMeeting(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	root := config.New(dir)
	pipelineconfig.Register(root)
	if err := root.Load(); err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.MkdirAll(root.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := root.In("default")
	if _, err := Retried(cfg, ""); err == nil || err.Error() != "No failed meetings or pending retries." {
		t.Errorf("Retried with no jobs = %v, want the none sentence", err)
	}
	if _, err := Summarized(cfg, ""); err == nil || err.Error() != "No meeting summaries yet." {
		t.Errorf("Summarized with no jobs = %v, want the none sentence", err)
	}
	now := time.Now().UTC()
	err := Update(t.Context(), cfg, func(state *State) error {
		for _, job := range []*Job{
			{ID: "old-failed", Status: Failed, Updated: now.Add(-3 * time.Hour), Meeting: Meeting{ID: "meeting-1"}},
			{ID: "retrying", Status: Retrying, Updated: now.Add(-2 * time.Hour), Meeting: Meeting{ID: "meeting-2"}},
			{ID: "done-old", Status: Completed, Updated: now.Add(-4 * time.Hour), Meeting: Meeting{ID: "meeting-3"}},
			{ID: "done-new", Status: Completed, Updated: now.Add(-time.Hour), Meeting: Meeting{ID: "meeting-4"}},
			{ID: "underway", Status: Summarizing, Updated: now, Meeting: Meeting{ID: "meeting-5"}},
		} {
			state.Jobs[job.ID] = job
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, each := range []struct {
		what string
		pick func(*config.Config, string) (Job, error)
		id   string
		want string
	}{
		{"Retried", Retried, "", "retrying"},
		{"Summarized", Summarized, "", "done-new"},
		{"Retried", Retried, "meeting-1", "old-failed"},
		{"Summarized", Summarized, "done-old", "done-old"},
	} {
		job, err := each.pick(cfg, each.id)
		if err != nil || job.ID != each.want {
			t.Errorf("%s(%q) = %q, %v, want %q", each.what, each.id, job.ID, err, each.want)
		}
	}
	if _, err := Retried(cfg, "nowhere"); err == nil || !strings.Contains(err.Error(), "Job nowhere not found.") {
		t.Errorf("Retried of an unknown job = %v, want it not found", err)
	}
	jobs, err := Jobs(cfg, []string{Failed, Completed}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, job := range jobs {
		ids = append(ids, job.ID)
	}
	if want := []string{"done-new", "old-failed", "done-old"}; !slices.Equal(ids, want) {
		t.Errorf("Jobs(failed, completed) = %v, want %v", ids, want)
	}
}

// TestCheckStatusesRefusesAStatusNoJobCanHave verifies that every status a job can have passes, and that a misspelt one is refused with
// a sentence naming the known statuses instead of filtering every job out.
func TestCheckStatusesRefusesAStatusNoJobCanHave(t *testing.T) {
	if err := CheckStatuses(Statuses); err != nil {
		t.Errorf("CheckStatuses(Statuses) = %v, want every known status to pass", err)
	}
	if err := CheckStatuses(nil); err != nil {
		t.Errorf("CheckStatuses(nil) = %v, want no filter to pass", err)
	}
	err := CheckStatuses([]string{Failed, "faild"})
	if err == nil || !strings.HasPrefix(err.Error(), "Unknown job status faild. Known statuses: received, ") || !strings.HasSuffix(err.Error(), ".") {
		t.Errorf("CheckStatuses(failed, faild) = %v, want the misspelt status refused with the known ones", err)
	}
}
