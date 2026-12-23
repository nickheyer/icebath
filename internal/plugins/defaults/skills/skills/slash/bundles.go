package slash

import (
	"context"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	skillsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// bundlesUsage is what /bundles takes.
const bundlesUsage = "[list | show <name> | create <name> <skill>... | rename <old> <new> | delete <name>]"

// bundlesGuide describes every /bundles verb.
const bundlesGuide = "**/bundles** manages skill bundles. A bundle loads several skills at once with one slash command, its name in " +
	"lower case with hyphens.\n\n" +
	"- `list`, or no verb, lists the bundles and their commands\n" +
	"- `show <name>` shows what a bundle loads, its description, its instruction and its file\n" +
	"- `create <name> <skill>... [--description D] [--instruction I]` creates a bundle that loads the skills named, with the " +
	"description shown beside its command and the instruction the agent gets with the skills\n" +
	"- `rename <old> <new>` renames a bundle and its command in one step, keeping what it loads\n" +
	"- `delete <name>` deletes a bundle and its command, and the skills it loaded stay installed\n\n" +
	"Each verb takes a bundle's name or its command. Quote a name with spaces."

// bundles answers /bundles.
func (c *commands) bundles(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.bundled(ctx, call))
}

func (c *commands) bundled(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", slash.Wrong("bundles", bundlesUsage, err.Error())
	}
	if len(words) > 0 && slash.Helping(words[0].Text) || slash.Asked(words, 0) {
		return bundlesGuide, nil
	}
	verb := ""
	if len(words) > 0 {
		verb, words = strings.ToLower(words[0].Text), words[1:]
	}
	var takes slash.Options
	if verb == "create" {
		takes = slash.Options{Values: "description instruction"}
	}
	given, err := slash.Parse("bundles", verb, bundlesUsage, takes, call.Argument, words)
	if err != nil {
		return "", err
	}
	switch verb {
	case "", "list", "show":
	case "create", "rename", "delete":
		// Who may change the bundles is the command's rule (Who).
	default:
		return "", slash.Wrong("bundles", bundlesUsage, fmt.Sprintf("/bundles has no verb %s. Run /bundles help for every verb.",
			strs.Typed(verb)))
	}
	scope, err := c.profile(ctx, call)
	if err != nil {
		return "", err
	}
	taken := c.taken(scope.Config)
	switch verb {
	case "show":
		name, err := given.One("Specify one bundle by its name or its command.")
		if err != nil {
			return "", err
		}
		return c.bundleShown(scope, name, taken)
	case "create":
		if len(given.Words) < 2 {
			return "", given.Wrong("Specify the bundle's name and at least one skill.")
		}
		saved, err := c.verbs.SaveBundle(ctx, scope, skills.Saving{Name: given.Words[0], Skills: given.Words[1:],
			Description: given.Value("description"), Instruction: given.Value("instruction")}, taken)
		if err != nil {
			return "", err
		}
		return withNote("Created /"+saved.GetSlug()+", which loads "+strs.And(saved.GetSkills())+".", saved), nil
	case "rename":
		if len(given.Words) != 2 {
			return "", given.Wrong("Specify the bundle to rename and its new name.")
		}
		from, ok, err := scope.Bundle(given.Words[0])
		if err != nil {
			return "", err
		}
		saved, err := c.verbs.SaveBundle(ctx, scope, skills.Saving{Name: given.Words[1], From: given.Words[0]}, taken)
		if err != nil {
			return "", err
		}
		if ok && from.Slug == saved.GetSlug() {
			return withNote("Renamed /"+saved.GetSlug()+" to "+saved.GetName()+". Its command stays /"+saved.GetSlug()+".", saved), nil
		}
		return withNote("Renamed /"+from.Slug+" to /"+saved.GetSlug()+".", saved), nil
	case "delete":
		name, err := given.One("Specify one bundle by its name or its command.")
		if err != nil {
			return "", err
		}
		path, err := c.verbs.DeleteBundle(ctx, scope, name)
		if err != nil {
			return "", err
		}
		return "Deleted the bundle " + path + ". The skills it loaded stay installed.", nil
	}
	if len(given.Words) > 0 {
		return "", given.Wrong("/bundles list takes nothing after it.")
	}
	listed, err := c.verbs.Bundles(scope, taken)
	if err != nil {
		return "", fmt.Errorf("Failed to read skill bundles: %s", strs.Sentence(err.Error()))
	}
	if len(listed.GetBundles()) == 0 {
		return "No skill bundles yet. /bundles create <name> <skill>... creates a bundle.", nil
	}
	lines := []string{fmt.Sprintf("**%s:**", strs.Count(len(listed.GetBundles()), "skill bundle"))}
	for _, b := range listed.GetBundles() {
		said := strs.Count(len(b.GetSkills()), "skill")
		if description := strings.TrimSpace(b.GetDescription()); description != "" {
			said = strings.TrimSuffix(description, ".") + ", " + said
		}
		if note := b.GetCommandNote(); note != "" {
			said += ". " + note
		}
		lines = append(lines, fmt.Sprintf("- `/%s` %s: %s", b.GetSlug(), b.GetName(), said))
	}
	return strings.Join(append(lines, "", "Run a bundle's command to load all of its skills. /bundles show <name> shows a bundle in "+
		"full. The bundles are kept in "+listed.GetDir()+"."), "\n"), nil
}

// bundleShown words the bundle of scope that name gives, for /bundles show.
func (c *commands) bundleShown(scope *skills.Scope, name string, taken skills.Taken) (string, error) {
	listed, err := c.verbs.Bundles(scope, taken)
	if err != nil {
		return "", err
	}
	for _, b := range listed.GetBundles() {
		if b.GetSlug() != skills.Slug(name) {
			continue
		}
		var t transcript
		t.add("**/%s** %s", b.GetSlug(), b.GetName())
		if description := strings.TrimSpace(b.GetDescription()); description != "" {
			t.add("%s", strs.Sentence(description))
		}
		t.add("Loads %s: %s.", strs.Count(len(b.GetSkills()), "skill"), strs.And(b.GetSkills()))
		if instruction := strings.TrimSpace(b.GetInstruction()); instruction != "" {
			t.add("Instruction: %s", instruction)
		}
		if note := b.GetCommandNote(); note != "" {
			t.add("%s.", note)
		}
		t.add("File: %s", b.GetPath())
		return t.String(), nil
	}
	return "", fmt.Errorf("No bundle named %s exists. /bundles lists your bundles.", strs.Typed(name))
}

// withNote adds to said why the slash command of b does not run, when a built-in command or a skill holds its name.
func withNote(said string, b *skillsv1.Bundle) string {
	if note := b.GetCommandNote(); note != "" {
		return said + " " + note + ", so it does not run as /" + b.GetSlug() + "."
	}
	return said + " Run /" + b.GetSlug() + " to load " + strs.Count(len(b.GetSkills()), "skill") + "."
}
