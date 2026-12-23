package words

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	pipelineconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Usage documents the /teams-pipeline command syntax.
const Usage = "/teams-pipeline [status | token [refresh] | jobs [<status>...] | job [<id>] | run [<id>] [force] | ask <meeting> | " +
	"fetch <meeting> [organizer <id>] | subscriptions | subscribe [<resource>] | renew <id> [<hours>] | unsubscribe <id> | " +
	"maintain [dry] | on | off]"

// limit is the default timeout for Microsoft Graph commands.
const limit = 2 * time.Minute

// wrong returns a formatted /teams-pipeline usage error.
func wrong(why string) (string, error) {
	return slash.Answered("", slash.Wrong("teams-pipeline", Usage, why))
}

// meetingOf builds a Meeting reference from a join URL or meeting ID.
func meetingOf(word string) pipeline.Meeting {
	if strings.HasPrefix(word, "https://") {
		return pipeline.Meeting{JoinURL: word}
	}
	return pipeline.Meeting{ID: word}
}

// Run executes a /teams-pipeline verb for cfg. Read-only verbs work from any platform; mutating or Microsoft Graph verbs require a local
// session.
func Run(ctx context.Context, teams *pipeline.Pipeline, cfg *config.Config, line, platform string) (string, error) {
	fields := strings.Fields(line)
	verb := "status"
	if len(fields) > 0 {
		verb = strings.ToLower(fields[0])
		fields = fields[1:]
	}
	if slash.Helping(verb) {
		return "Usage: " + Usage + "\nWithout arguments, /teams-pipeline shows the Teams meeting summary status and any errors. " +
			"token checks the app sign-in, jobs lists meetings (optionally filtered by one or more statuses, such as failed), job shows " +
			"a meeting (the latest summary without an ID), run retries a meeting (the latest failed one without an ID, and force " +
			"resends its summary to destinations that already received it), ask summarizes a meeting by ID or join URL, fetch inspects " +
			"a meeting without saving anything, subscriptions lists Microsoft subscriptions, subscribe, renew, and unsubscribe manage " +
			"them, maintain renews expiring subscriptions (dry only lists them), and on or off enables or disables summaries.", nil
	}
	switch verb {
	case "status", "show", "validate", "jobs", "list", "job":
	default:
		if !access.Local(platform) {
			return "", errors.New("Teams meeting commands must be run locally. Run /teams-pipeline " + verb + " from your icebath client.")
		}
	}
	// Replay/run jobs need the full pipeline run timeout for download, transcription, and summarization.
	wait := limit
	if verb == "run" || verb == "replay" {
		wait = pipeline.RunLimit
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	switch verb {
	case "status", "show", "validate":
		return Said(teams.Standing(cfg)), nil
	case "on", "off":
		// Turning summaries on sends every Teams transcript to the summary model unattended, so it is refused to a sender who may not
		// lower a protection (tools.GuardOf) and held for a client run through TeamsPipelineService.Command as its Switch holds it.
		if verb == "on" {
			if why := tools.GuardOf(ctx); why != "" {
				return "", errors.New("Teams meeting summaries send every transcript to the summary model, so they were not turned on. " + why)
			}
			if err := server.Demand(ctx, server.CanLower, "/teams-pipeline on"); err != nil {
				return "", err
			}
		}
		if err := cfg.Set(pipelineconfig.Enabled, verb == "on"); err != nil {
			return "", err
		}
		if verb == "off" {
			return "Teams meeting summaries disabled. Existing subscriptions expire automatically within three days, or remove them now with " +
				"/teams-pipeline unsubscribe.", nil
		}
		return "Teams meeting summaries enabled. Transcripts will be sent to the meeting-summary helper model. " +
			strings.Join(teams.Standing(cfg).Problems, " "), nil
	case "token":
		health, err := teams.Token(ctx, cfg, len(fields) > 0 && strings.EqualFold(fields[0], "refresh"))
		if err != nil {
			return "", err
		}
		msg := "App " + health.Client + " (tenant " + health.Tenant + ", from " + health.From + ") signs in at " + health.Login + "."
		if health.Cached {
			msg += " Token valid until " + health.Expires.Local().Format(time.DateTime) + "."
		} else {
			msg += " No cached token; one is acquired on demand or via /teams-pipeline token refresh."
		}
		return msg, nil
	case "jobs", "list":
		var statuses []string
		for _, field := range fields {
			statuses = append(statuses, strings.ToLower(field))
		}
		if err := pipeline.CheckStatuses(statuses); err != nil {
			return "", err
		}
		jobs, err := pipeline.Jobs(cfg, statuses, 20)
		if err != nil {
			return "", err
		}
		if len(jobs) == 0 {
			return "No meeting jobs found.", nil
		}
		lines := make([]string, 0, len(jobs))
		for _, job := range jobs {
			lines = append(lines, Line(job))
		}
		return strings.Join(lines, "\n"), nil
	case "job":
		if len(fields) > 1 {
			return wrong("job takes one job ID, or none for the latest summary.")
		}
		job, err := pipeline.Summarized(cfg, strings.Join(fields, ""))
		if err != nil {
			return "", err
		}
		return Detail(job), nil
	case "run", "replay":
		force := len(fields) > 0 && strings.EqualFold(fields[len(fields)-1], "force")
		if force {
			fields = fields[:len(fields)-1]
		}
		if len(fields) > 1 {
			return wrong("run takes one job ID, or none for the latest failed meeting, and then force.")
		}
		job, err := pipeline.Retried(cfg, strings.Join(fields, ""))
		if err != nil {
			return "", err
		}
		ran, err := teams.Run(ctx, cfg, job.ID, force)
		if err != nil && ran.ID == "" {
			return "", err
		}
		return Detail(ran), nil
	case "ask":
		if len(fields) != 1 {
			return wrong("ask requires a meeting ID or join URL.")
		}
		job, err := teams.Ask(ctx, cfg, meetingOf(fields[0]))
		if err != nil {
			return "", err
		}
		return "Meeting queued for summarization as job " + job.ID + " (starts within a minute).", nil
	case "fetch", "test":
		if len(fields) == 0 {
			return wrong("fetch requires a meeting ID or join URL.")
		}
		ref := meetingOf(fields[0])
		for i := 1; i+1 < len(fields); i += 2 {
			switch strings.ToLower(fields[i]) {
			case "organizer":
				ref.Organizer = fields[i+1]
			case "tenant":
				ref.Tenant = fields[i+1]
			case "call":
				ref.CallRecord = fields[i+1]
			}
		}
		found, err := teams.Fetch(ctx, cfg, ref)
		if err != nil {
			return "", err
		}
		return Fetched(found), nil
	case "subscriptions", "subs":
		listed, err := teams.Subscriptions(ctx, cfg)
		if err != nil {
			return "", err
		}
		if len(listed) == 0 {
			return "No Microsoft Graph subscriptions found for this app.", nil
		}
		var lines []string
		for _, s := range listed {
			line := s.ID + "  " + s.Resource + "  " + s.Change + ", expires " + s.Expires.Local().Format(time.DateTime)
			if !s.Ours {
				line += ", from another profile"
			}
			lines = append(lines, line)
		}
		return strings.Join(lines, "\n"), nil
	case "subscribe":
		resource := ""
		if len(fields) > 0 {
			resource = fields[0]
		}
		made, err := teams.Subscribe(ctx, cfg, resource)
		if err != nil {
			return "", err
		}
		return "Subscribed to " + made.Resource + " (ID " + made.ID + ", expires " +
			made.Expires.Local().Format(time.DateTime) + ", auto-renewed).", nil
	case "renew":
		if len(fields) == 0 {
			return wrong("renew requires a subscription ID.")
		}
		var to time.Time
		if len(fields) > 1 {
			hours, err := strconv.Atoi(fields[1])
			if err != nil || hours < 1 {
				return wrong("renew requires a positive integer number of hours after the ID, such as 48.")
			}
			to = time.Now().Add(time.Duration(hours) * time.Hour)
		}
		renewed, err := teams.Renew(ctx, cfg, fields[0], to)
		if err != nil {
			return "", err
		}
		return "Subscription " + renewed.ID + " extended until " + renewed.Expires.Local().Format(time.DateTime) + ".", nil
	case "unsubscribe", "delete":
		if len(fields) != 1 {
			return wrong("unsubscribe requires a subscription ID.")
		}
		if err := teams.Unsubscribe(ctx, cfg, fields[0]); err != nil {
			return "", err
		}
		return "Unsubscribed " + fields[0] + ".", nil
	case "maintain", "upkeep":
		dryRun := len(fields) > 0 && strings.EqualFold(fields[0], "dry")
		upkept, err := teams.Maintain(ctx, cfg, dryRun)
		if err != nil {
			return "", err
		}
		return Upkept(upkept, dryRun), nil
	}
	return wrong("Unknown /teams-pipeline verb: " + verb + ".")
}

// Line formats a single-line summary of a pipeline job.
func Line(job pipeline.Job) string {
	title := job.Meeting.Subject
	if job.Summary != nil {
		title = job.Summary.Title
	}
	line := job.Updated.Local().Format("2006-01-02 15:04") + "  " + job.ID + "  " + strs.Filled(title, "meeting "+job.Meeting.ID) + "  " +
		strings.ReplaceAll(job.Status, "_", " ")
	if job.Status == pipeline.Retrying {
		line += ", next retry at " + job.Next.Local().Format(time.TimeOnly)
	}
	return line
}

// Detail formats the full status, delivery results, and markdown summary for a job.
func Detail(job pipeline.Job) string {
	lines := []string{Line(job), "Meeting: " + job.Meeting.ID}
	if job.Meeting.JoinURL != "" {
		lines = append(lines, "Join URL: "+job.Meeting.JoinURL)
	}
	if job.Strategy != "" {
		lines = append(lines, "Source: "+map[string]string{"transcript_first": "transcript",
			"recording_stt_fallback": "recording (speech-to-text)"}[job.Strategy])
	}
	lines = append(lines, "Tries: "+strconv.Itoa(job.Tries))
	if job.Error != "" {
		lines = append(lines, "Error: "+job.Error)
	}
	for place, said := range job.Delivered {
		lines = append(lines, "To "+place+": "+said)
	}
	if job.Summary != nil {
		lines = append(lines, "", job.Summary.Markdown(job.Meeting.ID))
	}
	return strings.Join(lines, "\n")
}

// Fetched formats the output of a dry-run meeting lookup.
func Fetched(found pipeline.Fetched) string {
	lines := []string{"Meeting " + found.Meeting.ID + ": " + strs.Filled(found.Meeting.Subject, "no subject")}
	if found.Transcript != nil {
		lines = append(lines, "Transcript "+found.Transcript.ID+":\n"+found.Text)
	} else {
		lines = append(lines, "No transcript available yet.")
	}
	lines = append(lines, strs.Count(len(found.Recordings), "recording")+".")
	if found.CallRecord != nil {
		lines = append(lines, "Call record "+found.CallRecord.ID+".")
	}
	return strings.Join(lines, "\n")
}

// Upkept formats the result of a subscription maintenance pass or dry run.
func Upkept(u msgraph.Upkeep, dryRun bool) string {
	line := fmt.Sprintf("Microsoft Graph reports %s for the app (%d for this profile).", strs.Count(u.Remote, "subscription"), u.Ours)
	switch {
	case dryRun && len(u.Due) > 0:
		line += " Due for renewal: " + strings.Join(u.Due, ", ") + "."
	case dryRun:
		line += " None due for renewal."
	}
	if len(u.Renewed) > 0 {
		line += " Renewed: " + strings.Join(u.Renewed, ", ") + "."
	}
	if len(u.Made) > 0 {
		line += " Created: " + strings.Join(u.Made, ", ") + "."
	}
	if len(u.Lost) > 0 {
		line += " Lost by Microsoft: " + strings.Join(u.Lost, ", ") + "."
	}
	if len(u.Removed) > 0 {
		line += " Removed obsolete subscriptions: " + strings.Join(u.Removed, ", ") + "."
	}
	for _, problem := range u.Problems {
		line += " " + problem
	}
	return line
}

// Said formats the pipeline's current standing as human-readable status lines.
func Said(s pipeline.Standing) string {
	var lines []string
	if s.Enabled {
		lines = append(lines, "Teams meeting summaries are enabled (app registration from "+s.Creds.From+").")
	} else {
		lines = append(lines, "Teams meeting summaries are disabled. Run /teams-pipeline on to enable.")
	}
	if s.Notify != "" {
		lines = append(lines, "Webhook URL: "+s.Notify)
	}
	for _, sub := range s.Subscriptions {
		lines = append(lines, "Subscription "+sub.ID+" ("+sub.Resource+"): "+strings.ReplaceAll(sub.Status, "_", " ")+", expires "+
			sub.Expires.Local().Format(time.DateTime)+".")
	}
	if tally := pipeline.Tally(s.Jobs); tally != "" {
		lines = append(lines, "Meetings: "+tally+".")
	}
	if s.Newest != nil {
		lines = append(lines, "Latest: "+Line(*s.Newest))
	}
	for _, problem := range s.Problems {
		lines = append(lines, "Error: "+problem)
	}
	for _, warning := range s.Warnings {
		lines = append(lines, "Warning: "+warning)
	}
	return strings.Join(lines, "\n")
}
