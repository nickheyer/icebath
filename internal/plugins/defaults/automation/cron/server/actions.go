package server

import (
	"cmp"

	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// Actions a client may offer on a job (Job.actions), each answered by the RPC its comment names.
const (
	// ActEdit changes the job's settings with Save.
	ActEdit = "edit"
	// ActRun runs the job now with Run, with optional one-time context.
	ActRun = "run"
	// ActCancel stops the job's current run with Cancel.
	ActCancel = "cancel"
	// ActPause pauses the job with Pause.
	ActPause = "pause"
	// ActPauseUntil pauses the job until a time with Pause and JobRequest.until.
	ActPauseUntil = "pause_until"
	// ActResume resumes the paused job with Resume.
	ActResume = "resume"
	// ActResumeAt has the paused job resume at a time with Resume and JobRequest.until.
	ActResumeAt = "resume_at"
	// ActRearm schedules another run of a completed one-time job with Resume, at JobRequest.until or at once when it is empty.
	ActRearm = "rearm"
	// ActSession opens the job's shared session (Job.session) with the session service.
	ActSession = "session"
	// ActAck acknowledges the job's open incident (Job.incident) with Ack.
	ActAck = "ack"
	// ActLift clears the provider delay holding the job (Job.held_by) with Lift.
	ActLift = "lift"
	// ActIncidents lists the job's incidents with Incidents.
	ActIncidents = "incidents"
	// ActOutputs lists the job's saved outputs with Outputs and reads one with Output.
	ActOutputs = "outputs"
	// ActAttempts lists the job's ledger attempts with RunnerService.Attempts, with the job's ID as origin and Source as source.
	ActAttempts = "attempts"
	// ActNotes reads the job's notepad with Notes and changes it with Note.
	ActNotes = "notes"
	// ActRemove deletes the job, its run history and its notes with Remove.
	ActRemove = "remove"
)

// actions returns the actions job offers in its current state, in the order a person looks for them. running reports that a run of the
// job is in progress, incident that the job has an open incident, and held that a provider delay holds it.
func actions(job *Job, running, incident, held bool) []string {
	out := []string{ActEdit, ActRun}
	if running {
		out = append(out, ActCancel)
	}
	switch job.Effective() {
	case Scheduled:
		out = append(out, ActPause, ActPauseUntil)
	case Paused:
		out = append(out, ActResume, ActResumeAt)
	case Completed:
		// A finished recurring job is scheduled again by editing its schedule, and a finished one-time job is armed for another run.
		if job.Schedule.Kind == KindOnce {
			out = append(out, ActRearm)
		}
	}
	if job.Attach && job.Session != "" {
		out = append(out, ActSession)
	}
	if incident {
		out = append(out, ActAck)
	}
	if held {
		out = append(out, ActLift)
	}
	return append(out, ActIncidents, ActOutputs, ActAttempts, ActNotes, ActRemove)
}

// failureAddresses returns where the job's failure notices go: its failure target when set, else its result target, and icebath's
// notices when that keeps results local.
func failureAddresses(job *Job) string {
	addresses := cmp.Or(job.FailureDeliver, job.Deliver, runner.Local)
	if addresses == runner.Local {
		return noticeTarget
	}
	return addresses
}

// noticeTarget is the delivery target of icebath's notices, where results go that have no chat to reach.
const noticeTarget = "notice"
