package migrate

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a program that keeps bots, such as Grok Bot or OpenBot, holds of one bot, as its export or its database tells it
type Bot struct {
	Name, Title string
	// Its role and its lasting rules
	Instructions string
	// What it remembers of the work, and what it knows of the user, one fact each
	Memories, Facts []string
	Skills          []BotSkill
	Routines        []Routine
	Apps            []App
	// MCP servers it was set up with in full
	Servers []Server
	// Where it was read, as a user reads it
	From string
}

// A skill of a bot: its text, or the folder it is kept in
type BotSkill struct {
	Name, Description, Instructions, Folder string
}

// Work a bot runs on a schedule or on an event
type Routine struct {
	Name, Instruction string
	// A cron expression, every 30m or a time a scheduled job takes. Empty for one an event starts
	Schedule string
	// What starts it when no schedule does, and its details, such as the channel it listens to
	Trigger, Details string
	Zone             string
	Paused           bool
	// What it uses, skills by their names in the program
	Skills []string
}

// Something a bot is connected to, an MCP server when it has a remote address
type App struct {
	Name, URL string
}

// Options every program of bots has, its things grouped by them
const (
	BotIdentity = "identity"
	BotMemory   = "memory"
	BotFacts    = "facts"
	BotSkills   = "skills"
	BotRoutines = "routines"
	BotRun      = "run-routines"
	BotApps     = "apps"
)

// The options of a program of bots, the product named in their words
func BotOptions(product string) []Option {
	return []Option{
		{ID: BotIdentity, Title: "Identity", About: "Its role and rules, as SOUL.md for one bot, as notes for several"},
		{ID: BotMemory, Title: "Memories", About: "Its memories, as the agent's notes"},
		{ID: BotFacts, Title: "Facts about you", About: "Facts about you, as what the agent knows of you"},
		{ID: BotSkills, Title: "Skills", About: "Its skills, scanned before they come"},
		{ID: BotRoutines, Title: "Routines", About: "Scheduled routines as scheduled jobs, the others kept as notes"},
		{ID: BotRun, Title: "Run routines now", About: "Without it they wait, paused, until you turn them off in " + product,
			Off: true},
		{ID: BotApps, Title: "Connected apps", About: "Apps with a remote MCP address, imported as MCP servers"},
	}
}

// Things a program of bots holds: each bot's identity, memory, facts, skills, routines and apps, the bot its part. With one bot, its role
// becomes who the agent is. With several, notes each named for its bot. Event routines are kept as notes to set up again, apps without a
// remote MCP address are left for the user to connect
func BotThings(product, category string, bots []Bot, ask Ask) Setup {
	var setup Setup
	single := len(bots) == 1 || len(ask.Parts) == 1
	run := slices.Contains(ask.With, BotRun)
	claimed := map[string]string{}
	for _, bot := range bots {
		name := strings.TrimSpace(bot.Name)
		if name == "" {
			continue
		}
		thing := func(kind, key, title, option string, value Value) Thing {
			return Thing{Key: kind + "/" + Slug(name, "bot") + "/" + key, Title: title, From: bot.From + ", " + name, Option: option, Part: name,
				Value: value}
		}
		if text := strings.TrimSpace(bot.Instructions); text != "" {
			heading := name
			if bot.Title != "" {
				heading += " — " + bot.Title
			}
			if single {
				setup.Things = append(setup.Things, thing("identity", "role", "Who "+name+" is", BotIdentity, Identity{Name: heading, Text: text}))
			} else {
				var entries []string
				for _, entry := range Entries(text) {
					entries = append(entries, product+" "+name+": "+entry)
				}
				setup.Things = append(setup.Things, thing("memory", "role", name+" role", BotIdentity, Memory{Entries: entries}))
			}
		}
		if len(bot.Memories) > 0 {
			setup.Things = append(setup.Things, thing("memory", "memories", "What "+name+" remembers", BotMemory, Memory{Entries: bot.Memories}))
		}
		if len(bot.Facts) > 0 {
			setup.Things = append(setup.Things, thing("memory", "facts", "What "+name+" knows of you", BotFacts,
				Memory{User: true, Entries: bot.Facts}))
		}
		mapped := map[string]string{}
		for _, skill := range bot.Skills {
			label := strings.TrimSpace(skill.Name)
			if label == "" || skill.Folder == "" && strings.TrimSpace(skill.Instructions) == "" {
				setup.Left = append(setup.Left, name+" has a skill without a name or text.")
				continue
			}
			identity := skill.Folder + "\x00" + skill.Instructions
			slug := Slug(label, "skill")
			for n := 2; claimed[slug] != "" && claimed[slug] != identity; n++ {
				slug = fmt.Sprintf("%s-%d", Slug(label, "skill"), n)
			}
			claimed[slug] = identity
			mapped[strings.ToLower(label)] = slug
			value := Skill{Name: slug, Description: skill.Description, Folder: skill.Folder, Category: category}
			if skill.Folder == "" {
				value.Files = map[string]string{"SKILL.md": skillText(product, slug, skill)}
			}
			setup.Things = append(setup.Things, Thing{Key: "skill/" + slug, Title: "Skill " + label, From: bot.From + ", " + name,
				Option: BotSkills, Part: name, Value: value})
		}
		var events []Routine
		for _, routine := range bot.Routines {
			label := strings.TrimSpace(routine.Name)
			if label == "" {
				label = "routine"
			}
			if strings.TrimSpace(routine.Instruction) == "" {
				setup.Left = append(setup.Left, "The routine "+label+" of "+name+" says nothing to do.")
				continue
			}
			if routine.Schedule == "" {
				events = append(events, routine)
				continue
			}
			job := Job{Name: name + ": " + label, Prompt: routine.Instruction, Schedule: routine.Schedule, Paused: !run || routine.Paused}
			if routine.Zone != "" {
				if _, err := time.LoadLocation(routine.Zone); err == nil {
					job.Zone = routine.Zone
				} else {
					setup.Notes = append(setup.Notes, "The "+name+" routine "+label+" uses the time zone "+routine.Zone+
						", which this computer does not know, so it runs in the profile's time zone.")
				}
			}
			for _, skill := range routine.Skills {
				if slug, ok := mapped[strings.ToLower(skill)]; ok {
					job.Skills = append(job.Skills, slug)
				}
			}
			setup.Things = append(setup.Things, Thing{Key: "job/" + Slug(name, "bot") + "/" + Slug(label, "routine"), Title: "Routine " + label,
				From: bot.From + ", " + name, Option: BotRoutines, Part: name, Value: job})
		}
		if len(events) > 0 {
			setup.Things = append(setup.Things, thing("file", "events", name+" routines that run on an event", BotRoutines,
				File{Name: Slug(name, "bot") + "-event-routines.md", Data: []byte(eventNotes(product, name, events))}))
		}
		var others []string
		for _, app := range bot.Apps {
			label := strings.TrimSpace(app.Name)
			if url := strings.TrimSpace(app.URL); strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") {
				setup.Things = append(setup.Things, Thing{Key: "server/" + Slug(label, "app"), Title: "MCP server " + label,
					From: bot.From + ", " + name, Option: BotApps, Part: name, Value: Server{Name: Slug(label, "app"), URL: url}})
			} else if label != "" {
				others = append(others, label)
			}
		}
		if len(others) > 0 {
			setup.Left = append(setup.Left, "Connect these "+name+" apps in icebath yourself. Their sign-ins stay in "+
				product+": "+strs.And(others)+".")
		}
		for _, server := range bot.Servers {
			setup.Things = append(setup.Things, Thing{Key: "server/" + Slug(server.Name, "server"), Title: "MCP server " + server.Name,
				From: bot.From + ", " + name, Option: BotApps, Part: name, Value: server})
		}
	}
	if !run {
		setup.Notes = append(setup.Notes, "Scheduled routines come as paused jobs, so they do not run twice while "+product+" still runs "+
			"them. Resume each on the Scheduled jobs page once it is off in "+product+".")
	}
	return setup
}

// skillText returns the SKILL.md for a bot's text skill: its name and description in the front matter, and its text after a heading.
func skillText(product, name string, skill BotSkill) string {
	return SkillText(name, skill.Name, strs.Filled(skill.Description, product+" skill: "+skill.Name), skill.Instructions)
}

// SkillText returns a SKILL.md's text: its name and description on one line as front matter, then its body, under a heading with its title
// when the body opens without one. The description keeps at most 1024 characters, the Agent Skills specification's limit.
func SkillText(name, title, description, body string) string {
	quoted, _ := json.Marshal(strs.Head(strings.Join(strings.Fields(description), " "), 1024))
	body = strings.TrimSpace(body)
	if !strings.HasPrefix(body, "# ") {
		body = "# " + strings.TrimSpace(title) + "\n\n" + body
	}
	return "---\nname: " + name + "\ndescription: " + string(quoted) + "\n---\n\n" + body + "\n"
}

// Notes of the routines of a bot an event starts, in full, for the user to set them up again here
func eventNotes(product, bot string, routines []Routine) string {
	lines := []string{"# " + bot + ": " + product + " routines that run on an event", "",
		"These start on something happening rather than on a schedule, so they did not become scheduled jobs. Set each up again in icebath, " +
			"or ask the agent to set it up from this file.", ""}
	for _, r := range routines {
		lines = append(lines, "## "+r.Name, "")
		if r.Trigger != "" {
			lines = append(lines, "- Trigger: "+r.Trigger)
		}
		if r.Details != "" {
			lines = append(lines, "- Details: "+r.Details)
		}
		lines = append(lines, "", strings.TrimSpace(r.Instruction), "")
	}
	return strings.Join(lines, "\n")
}
