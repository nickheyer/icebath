package migrate

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Bot represents a single bot exported from a multi-bot tool such as Grok Bot or OpenBot.
type Bot struct {
	Name, Title string
	// System prompt and persistent instructions.
	Instructions string
	// Task memories and user facts, one entry per element.
	Memories, Facts []string
	Skills          []BotSkill
	Routines        []Routine
	Apps            []App
	// Configured MCP servers.
	Servers []Server
	// Human-readable origin path or label.
	From string
}

// BotSkill represents a bot's skill, either inline text or a directory path.
type BotSkill struct {
	Name, Description, Instructions, Folder string
}

// Routine represents a scheduled or event-triggered bot task.
type Routine struct {
	Name, Instruction string
	// Cron expression, interval (e.g. "30m"), or time; empty for event-triggered routines.
	Schedule string
	// Event trigger name and details (for example, the channel monitored).
	Trigger, Details string
	Zone             string
	Paused           bool
	// Skill names referenced by the routine.
	Skills []string
}

// App represents a bot integration; treated as an MCP server if URL is set.
type App struct {
	Name, URL string
}

// Option IDs shared by multi-bot importers.
const (
	BotIdentity = "identity"
	BotMemory   = "memory"
	BotFacts    = "facts"
	BotSkills   = "skills"
	BotRoutines = "routines"
	BotRun      = "run-routines"
	BotApps     = "apps"
)

// BotOptions returns the standard import options for a bot-based product.
func BotOptions(product string) []Option {
	return []Option{
		{ID: BotIdentity, Title: "Identity", About: "Role and instructions, imported as SOUL.md for one bot or notes for multiple"},
		{ID: BotMemory, Title: "Memories", About: "Bot memories, imported as agent notes"},
		{ID: BotFacts, Title: "Facts about you", About: "Facts about you, imported into user memory"},
		{ID: BotSkills, Title: "Skills", About: "Bot skills, scanned before importing"},
		{ID: BotRoutines, Title: "Routines", About: "Scheduled routines as jobs; event routines saved as notes"},
		{ID: BotRun, Title: "Run routines now", About: "Otherwise they remain paused until you disable them in " + product,
			Off: true},
		{ID: BotApps, Title: "Connected apps", About: "Apps with a remote MCP URL, imported as MCP servers"},
	}
}

// BotThings converts exported bots into importable items. A single bot's instructions become SOUL.md;
// multiple bots become labeled memory entries. Event routines are saved as Markdown notes, and non-MCP apps are reported in Left.
func BotThings(product, category string, bots []Bot, ask Ask) Setup {
	var setup Setup
	single := len(bots) == 1 || len(ask.Parts) == 1
	run := slices.Contains(ask.With, BotRun) && !slices.Contains(ask.Without, BotRun)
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
				heading += ": " + bot.Title
			}
			if single {
				setup.Things = append(setup.Things, thing("identity", "role", name+" identity", BotIdentity, Identity{Name: heading, Text: text}))
			} else {
				var entries []string
				for _, entry := range Entries(text) {
					entries = append(entries, product+" "+name+": "+entry)
				}
				setup.Things = append(setup.Things, thing("memory", "role", name+" role", BotIdentity, Memory{Entries: entries}))
			}
		}
		if len(bot.Memories) > 0 {
			setup.Things = append(setup.Things, thing("memory", "memories", name+" memories", BotMemory, Memory{Entries: bot.Memories}))
		}
		if len(bot.Facts) > 0 {
			setup.Things = append(setup.Things, thing("memory", "facts", "Facts about you ("+name+")", BotFacts,
				Memory{User: true, Entries: bot.Facts}))
		}
		mapped := map[string]string{}
		for _, skill := range bot.Skills {
			label := strings.TrimSpace(skill.Name)
			if ask.Elsewhere && skill.Folder != "" && label != "" {
				// A caller elsewhere reads no folder of the computer that runs icebath, so the skill comes from its instructions alone.
				if strings.TrimSpace(skill.Instructions) == "" {
					setup.Left = append(setup.Left, name+" skill "+label+" is the folder "+skill.Folder+" on the computer that runs icebath, "+
						"which only an icebath client there can import.")
					continue
				}
				skill.Folder = ""
			}
			if label == "" || skill.Folder == "" && strings.TrimSpace(skill.Instructions) == "" {
				setup.Left = append(setup.Left, name+" has a skill missing a name or content.")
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
				setup.Left = append(setup.Left, name+" routine "+label+" has no instructions.")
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
					setup.Notes = append(setup.Notes, name+" routine "+label+" uses unknown time zone "+routine.Zone+
						"; using the profile's time zone instead.")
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
			setup.Things = append(setup.Things, thing("file", "events", name+" event-triggered routines", BotRoutines,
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
			setup.Left = append(setup.Left, "Connect these "+name+" apps manually in icebath; their credentials stay in "+
				product+": "+strs.And(others)+".")
		}
		for _, server := range bot.Servers {
			setup.Things = append(setup.Things, Thing{Key: "server/" + Slug(server.Name, "server"), Title: "MCP server " + server.Name,
				From: bot.From + ", " + name, Option: BotApps, Part: name, Value: server})
		}
	}
	if !run {
		setup.Notes = append(setup.Notes, "Scheduled routines import as paused jobs to avoid duplicate runs while "+product+" is still "+
			"active. Resume each on the Scheduled jobs page after disabling it in "+product+".")
	}
	return setup
}

// skillText builds the SKILL.md contents for an inline bot skill.
func skillText(product, name string, skill BotSkill) string {
	return SkillText(name, skill.Name, strs.Filled(skill.Description, product+" skill: "+skill.Name), skill.Instructions)
}

// SkillText formats a SKILL.md file with YAML front matter (name and description, capped at 1024 characters per the Agent Skills spec)
// and a heading if missing.
func SkillText(name, title, description, body string) string {
	quoted, _ := json.Marshal(strs.Head(strings.Join(strings.Fields(description), " "), 1024))
	body = strings.TrimSpace(body)
	if !strings.HasPrefix(body, "# ") {
		body = "# " + strings.TrimSpace(title) + "\n\n" + body
	}
	return "---\nname: " + name + "\ndescription: " + string(quoted) + "\n---\n\n" + body + "\n"
}

// Formats event-triggered routines as a Markdown document for manual setup.
func eventNotes(product, bot string, routines []Routine) string {
	lines := []string{"# " + bot + ": " + product + " event-triggered routines", "",
		"These routines trigger on events rather than schedules, so they were not converted into scheduled jobs. Recreate them in icebath " +
			"or ask the agent to configure them from this file.", ""}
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
