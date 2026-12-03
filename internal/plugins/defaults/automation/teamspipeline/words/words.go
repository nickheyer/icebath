package words

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	pipelineconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What /teams-pipeline takes
const Usage = "/teams-pipeline [status | token [refresh] | jobs [<status>] | job <id> | run <id> [force] | ask <meeting> | " +
	"fetch <meeting> [organizer <id>] | subscriptions | subscribe [<resource>] | renew <id> [<hours>] | unsubscribe <id> | " +
	"maintain [dry] | on | off]"

// Longest one command waits on Microsoft
const limit = 2 * time.Minute

// A usage error of /teams-pipeline, answered as what it says
func wrong(why string) (string, error) {
	return slash.Answered("", slash.Wrong("teams-pipeline", Usage, why))
}

// A meeting as the words name it: a join address, else an id
func meetingOf(word string) pipeline.Meeting {
	if strings.HasPrefix(word, "https://") {
		return pipeline.Meeting{JoinURL: word}
	}
	return pipeline.Meeting{ID: word}
}

// Runs the words after /teams-pipeline for the profile, typed where the platform names. Chat apps read how the pipeline stands and its
// meetings; everything that changes it, or reaches Microsoft, is done at this computer
func Run(ctx context.Context, teams *pipeline.Pipeline, cfg *config.Config, line, platform string) (string, error) {
	fields := strings.Fields(line)
	verb := "status"
	if len(fields) > 0 {
		verb = strings.ToLower(fields[0])
		fields = fields[1:]
	}
	if slash.Helping(verb) {
		return "Usage: " + Usage + "\nWith nothing after it, /teams-pipeline says how the summaries of Teams meetings stand and what keeps " +
			"them from working. token checks the app's sign-in, jobs lists the meetings (of a status such as failed), job shows one, run tries " +
			"one again (force sends its summary again to places that took it), ask summarizes a meeting by its id or join address, fetch looks " +
			"one up without keeping anything, subscriptions lists what Microsoft tells of, subscribe, renew and unsubscribe change that, " +
			"maintain renews what ends soon (dry only says what), and on or off turns the summaries on or off.", nil
	}
	switch verb {
	case "status", "show", "validate", "jobs", "list", "job":
	default:
		if !access.Local(platform) {
			return "", errors.New("The summaries of Teams meetings are run from this computer. Use /teams-pipeline " + verb + " in icebath.")
		}
	}
	// A meeting run again takes as long as the service lets one take, its download, its speech to text and its summary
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
		if err := cfg.Set(pipelineconfig.Enabled, verb == "on"); err != nil {
			return "", err
		}
		if verb == "off" {
			return "Teams meetings are no longer summarized. Their subscriptions end by themselves within three days, or now with " +
				"/teams-pipeline unsubscribe.", nil
		}
		return "Teams meetings are summarized from now on: the transcript of each leaves Microsoft for the helper model of meeting " +
			"summaries. " + strings.Join(teams.Standing(cfg).Problems, " "), nil
	case "token":
		health, err := teams.Token(ctx, cfg, len(fields) > 0 && strings.EqualFold(fields[0], "refresh"))
		if err != nil {
			return "", err
		}
		said := "The app " + health.Client + " of " + health.Tenant + ", from " + health.From + ", signs in at " + health.Login + "."
		if health.Cached {
			said += " Its token lasts until " + health.Expires.Local().Format(time.DateTime) + "."
		} else {
			said += " It holds no token now; one is fetched when needed, or now with /teams-pipeline token refresh."
		}
		return said, nil
	case "jobs", "list":
		status := ""
		if len(fields) > 0 {
			status = strings.ToLower(fields[0])
		}
		jobs, err := pipeline.Jobs(cfg, status, 20)
		if err != nil {
			return "", err
		}
		if len(jobs) == 0 {
			return "No meeting was summarized yet.", nil
		}
		lines := make([]string, 0, len(jobs))
		for _, job := range jobs {
			lines = append(lines, Line(job))
		}
		return strings.Join(lines, "\n"), nil
	case "job":
		if len(fields) != 1 {
			return wrong("job takes the id of one job.")
		}
		job, ok := pipeline.Find(cfg, fields[0])
		if !ok {
			return "", fmt.Errorf("There is no job %s.", strs.Typed(fields[0]))
		}
		return Detail(job), nil
	case "run", "replay":
		if len(fields) == 0 {
			return wrong("run takes the id of a job.")
		}
		job, ok := pipeline.Find(cfg, fields[0])
		if !ok {
			return "", fmt.Errorf("There is no job %s.", strs.Typed(fields[0]))
		}
		ran, err := teams.Run(ctx, cfg, job.ID, len(fields) > 1 && strings.EqualFold(fields[1], "force"))
		if err != nil && ran.ID == "" {
			return "", err
		}
		return Detail(ran), nil
	case "ask":
		if len(fields) != 1 {
			return wrong("ask takes the id or the join address of a meeting.")
		}
		job, err := teams.Ask(ctx, cfg, meetingOf(fields[0]))
		if err != nil {
			return "", err
		}
		return "The meeting is summarized as job " + job.ID + " within a minute.", nil
	case "fetch", "test":
		if len(fields) == 0 {
			return wrong("fetch takes the id or the join address of a meeting.")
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
			return "Microsoft has no subscription of the app.", nil
		}
		var lines []string
		for _, s := range listed {
			line := s.ID + "  " + s.Resource + "  " + s.Change + ", ends " + s.Expires.Local().Format(time.DateTime)
			if !s.Ours {
				line += ", not this profile's"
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
		return "Microsoft tells of " + made.Resource + " through subscription " + made.ID + " until " +
			made.Expires.Local().Format(time.DateTime) + ", renewed before it ends.", nil
	case "renew":
		if len(fields) == 0 {
			return wrong("renew takes the id of a subscription.")
		}
		var to time.Time
		if len(fields) > 1 {
			hours, err := strconv.Atoi(fields[1])
			if err != nil || hours < 1 {
				return wrong("renew takes a whole number of hours after the id, such as 48.")
			}
			to = time.Now().Add(time.Duration(hours) * time.Hour)
		}
		renewed, err := teams.Renew(ctx, cfg, fields[0], to)
		if err != nil {
			return "", err
		}
		return "The subscription " + renewed.ID + " lasts until " + renewed.Expires.Local().Format(time.DateTime) + ".", nil
	case "unsubscribe", "delete":
		if len(fields) != 1 {
			return wrong("unsubscribe takes the id of a subscription.")
		}
		if err := teams.Unsubscribe(ctx, cfg, fields[0]); err != nil {
			return "", err
		}
		return "Microsoft no longer tells of meetings through " + fields[0] + ".", nil
	case "maintain", "upkeep":
		looking := len(fields) > 0 && strings.EqualFold(fields[0], "dry")
		upkept, err := teams.Maintain(ctx, cfg, looking)
		if err != nil {
			return "", err
		}
		return Upkept(upkept, looking), nil
	}
	return wrong("/teams-pipeline does not know " + verb + ".")
}

// One line telling a job: when it changed, its meeting, how it stands
func Line(job pipeline.Job) string {
	title := job.Meeting.Subject
	if job.Summary != nil {
		title = job.Summary.Title
	}
	line := job.Updated.Local().Format("2006-01-02 15:04") + "  " + job.ID + "  " + strs.Filled(title, "meeting "+job.Meeting.ID) + "  " +
		strings.ReplaceAll(job.Status, "_", " ")
	if job.Status == pipeline.Retrying {
		line += ", next try at " + job.Next.Local().Format(time.TimeOnly)
	}
	return line
}

// Everything of a job a person reads: its meeting, how it went, its summary and where it went
func Detail(job pipeline.Job) string {
	lines := []string{Line(job), "Meeting: " + job.Meeting.ID}
	if job.Meeting.JoinURL != "" {
		lines = append(lines, "Join address: "+job.Meeting.JoinURL)
	}
	if job.Strategy != "" {
		lines = append(lines, "Read from: "+map[string]string{"transcript_first": "its transcript",
			"recording_stt_fallback": "its recording, turned into text"}[job.Strategy])
	}
	lines = append(lines, "Tries: "+strconv.Itoa(job.Tries))
	if job.Error != "" {
		lines = append(lines, "Problem: "+job.Error)
	}
	for place, said := range job.Delivered {
		lines = append(lines, "To "+place+": "+said)
	}
	if job.Summary != nil {
		lines = append(lines, "", job.Summary.Markdown(job.Meeting.ID))
	}
	return strings.Join(lines, "\n")
}

// What a dry run found of a meeting
func Fetched(found pipeline.Fetched) string {
	lines := []string{"Meeting " + found.Meeting.ID + ": " + strs.Filled(found.Meeting.Subject, "no subject")}
	if found.Transcript != nil {
		lines = append(lines, "Transcript "+found.Transcript.ID+", starting:\n"+found.Preview)
	} else {
		lines = append(lines, "No transcript yet.")
	}
	lines = append(lines, strs.Count(len(found.Recordings), "recording")+".")
	if found.CallRecord != nil {
		lines = append(lines, "Call record "+found.CallRecord.ID+".")
	}
	return strings.Join(lines, "\n")
}

// What an upkeep did, or would do when only looking
func Upkept(u msgraph.Upkeep, looking bool) string {
	line := fmt.Sprintf("Microsoft has %s of the app, %d of them this profile's.", strs.Count(u.Remote, "subscription"), u.Ours)
	switch {
	case looking && len(u.Due) > 0:
		line += " Due for renewal: " + strings.Join(u.Due, ", ") + "."
	case looking:
		line += " None is due for renewal."
	}
	if len(u.Renewed) > 0 {
		line += " Renewed: " + strings.Join(u.Renewed, ", ") + "."
	}
	if len(u.Made) > 0 {
		line += " Made: " + strings.Join(u.Made, ", ") + "."
	}
	if len(u.Lost) > 0 {
		line += " Lost by Microsoft: " + strings.Join(u.Lost, ", ") + "."
	}
	if len(u.Removed) > 0 {
		line += " Let go of, as nothing wants them any more: " + strings.Join(u.Removed, ", ") + "."
	}
	for _, problem := range u.Problems {
		line += " " + problem
	}
	return line
}

// How the pipeline stands, as lines a session reads
func Said(s pipeline.Standing) string {
	var lines []string
	if s.Enabled {
		lines = append(lines, "Teams meetings are summarized, through the app of "+s.Creds.From+".")
	} else {
		lines = append(lines, "Teams meetings are not summarized. /teams-pipeline on starts it.")
	}
	if s.Notify != "" {
		lines = append(lines, "Microsoft posts to "+s.Notify+".")
	}
	for _, sub := range s.Subscriptions {
		lines = append(lines, "Subscription "+sub.ID+" of "+sub.Resource+": "+strings.ReplaceAll(sub.Status, "_", " ")+", ends "+
			sub.Expires.Local().Format(time.DateTime)+".")
	}
	if tally := pipeline.Tally(s.Jobs); tally != "" {
		lines = append(lines, "Meetings: "+tally+".")
	}
	if s.Newest != nil {
		lines = append(lines, "Newest: "+Line(*s.Newest))
	}
	for _, problem := range s.Problems {
		lines = append(lines, "Problem: "+problem)
	}
	for _, warning := range s.Warnings {
		lines = append(lines, "Note: "+warning)
	}
	return strings.Join(lines, "\n")
}
