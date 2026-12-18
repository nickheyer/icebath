package cli

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	hub "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Supported source filter values for hub CLI commands
var sourceChoices = []string{"all", "official", "skills-sh", "well-known", "github", "clawhub", "lobehub", "browse-sh", "nvidia", "openai", "anthropic",
	"huggingface", "voltagent", "gstack", "minimax"}

func checkSource(source string) error {
	if !slices.Contains(sourceChoices, source) {
		return fmt.Errorf("--source must be one of %s, not “%s”.", strings.Join(sourceChoices, ", "), source)
	}
	return nil
}

// ANSI styles for each hub output tone, built on first use
var tones = sync.OnceValue(func() map[skillsv1.Tone][]string {
	return map[skillsv1.Tone][]string{skillsv1.Tone_TONE_DIM: {cli.Dim}, skillsv1.Tone_TONE_GOOD: {cli.Bold, cli.Green},
		skillsv1.Tone_TONE_WARN: {cli.Yellow}, skillsv1.Tone_TONE_BAD: {cli.Bold, cli.Red}, skillsv1.Tone_TONE_HEADING: {cli.Bold},
		skillsv1.Tone_TONE_ACCENT: {cli.Bold, cli.Cyan}}
})

// marks returns the status prefix prepended after indentation for a success, warning, or error line, or an empty string for any other tone.
func marks(tone skillsv1.Tone) string {
	switch tone {
	case skillsv1.Tone_TONE_GOOD:
		return "✓ "
	case skillsv1.Tone_TONE_WARN:
		return "⚠ "
	case skillsv1.Tone_TONE_BAD:
		return "✗ "
	}
	return ""
}

// Prints formatted lines styled and prefixed according to tone.
func say(c *cli.Console, tone skillsv1.Tone, format string, args ...any) {
	if len(args) > 0 {
		format = fmt.Sprintf(format, args...)
	}
	for _, line := range strings.Split(strings.TrimRight(format, "\n"), "\n") {
		if body := strings.TrimLeft(line, " "); body != "" {
			line = line[:len(line)-len(body)] + marks(tone) + body
		}
		c.Say(line, tones()[tone]...)
	}
}

// Renders a streamed hub output line.
func show(c *cli.Console, l *skillsv1.Line) {
	if l != nil {
		say(c, l.GetTone(), "%s", l.GetText())
	}
}

// A titled block of lines
func panel(c *cli.Console, title string, lines ...string) {
	say(c, skillsv1.Tone_TONE_HEADING, "%s", title)
	for _, line := range lines {
		for _, part := range strings.Split(line, "\n") {
			fmt.Fprintln(c.Out(), "  "+part)
		}
	}
}

// Formats an integer count for display.
func number(n int32) string {
	return strs.Number(float64(n))
}

// Formats the pending update count clause.
func waiting(n int) string {
	if n == 0 {
		return "no update is waiting"
	}
	return strs.Agreeing(n, "update", "is waiting", "are waiting")
}

// Formats a hub skill update status string.
func checkState(status string) string {
	switch status {
	case "update_available":
		return "Update available"
	case "up_to_date":
		return "Up to date"
	case "orphaned":
		return "Folder missing"
	case "invalid_install":
		return "Not installed properly"
	case "unavailable":
		return "Source unreachable"
	}
	return status
}

// Formats the trust column, returning official for built-in hub skills.
func trustCell(skill *skillsv1.HubSkill, official string) string {
	if skill.GetSource() == "official" {
		return official
	}
	return strs.Capital(skill.GetTrust())
}

func hubCommands(service skillsv1connect.SkillsServiceClient) []*cobra.Command {
	return []*cobra.Command{browse(service), search(service), install(service), inspect(service), check(service), update(service), audit(service),
		uninstall(service), publish(service), snapshot(service), taps(service), trust(service, "trust"), trust(service, "untrust")}
}

func browse(service skillsv1connect.SkillsServiceClient) *cobra.Command {
	var page, size int
	var source string
	command := &cobra.Command{
		Use:   "browse",
		Short: "Browse available skills",
		Long:  "Lists the skills in every registry icebath knows, page by page. --source shows only one source's skills.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkSource(source); err != nil {
				return err
			}
			c := cli.NewConsole(cmd)
			stream, err := service.Browse(cmd.Context(), &skillsv1.BrowseRequest{Scope: here(cmd.Context()), Page: int32(page), Size: int32(size), Source: source})
			if err != nil {
				return err
			}
			defer stream.Close()
			var done []string
			var result *skillsv1.BrowsePage
			for {
				response, err := stream.Receive()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return err
				}
				if a := response.GetAnswered(); a != nil && c.Colored() {
					done = append(done, a.GetSource()+" "+number(a.GetCount()))
					fmt.Fprintf(c.Out(), "\r\033[KQuerying skill registries... Responded: %s", strings.Join(done, ", "))
				}
				if response.GetPage() != nil {
					result = response.GetPage()
				}
			}
			if c.Colored() && len(done) > 0 {
				fmt.Fprint(c.Out(), "\r\033[K")
			}
			if len(result.GetSkills()) == 0 && result.GetTotal() == 0 {
				if source != "all" && !slices.Contains([]string{"official", "skills-sh", "well-known", "github", "clawhub", "lobehub", "browse-sh"}, source) {
					say(c, skillsv1.Tone_TONE_DIM, "%s has no skills in the skills hub right now.", source)
				} else {
					say(c, skillsv1.Tone_TONE_DIM, "No skills found. The registries may be unreachable; try again later.")
				}
				return nil
			}
			renderBrowse(c, result, source)
			return nil
		},
	}
	command.Flags().IntVar(&page, "page", 1, "Page to show")
	command.Flags().IntVar(&size, "size", 20, "Skills per page")
	command.Flags().StringVar(&source, "source", "all", "Source to list, such as nvidia or openai, or all")
	return command
}

func renderBrowse(c *cli.Console, page *skillsv1.BrowsePage, source string) {
	label := "every source"
	if source != "all" {
		label = source
	}
	fmt.Fprintln(c.Out())
	say(c, skillsv1.Tone_TONE_HEADING, "%s skills, page %s/%s", label, number(page.GetPage()), number(page.GetPages()))
	loaded := strs.Count(int(page.GetTotal()), "skill") + " found"
	if n := len(page.GetTimedOut()); n > 0 {
		loaded += ", with " + strs.Count(n, "source") + " still responding"
	}
	say(c, skillsv1.Tone_TONE_DIM, "%s.", loaded)
	if page.GetOfficial() > 0 && page.GetPage() == 1 {
		say(c, skillsv1.Tone_TONE_ACCENT, "%s from icebath listed first.", strs.Count(int(page.GetOfficial()), "optional skill"))
	}
	fmt.Fprintln(c.Out())
	table := tabwriter.NewWriter(c.Out(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "Number\tName\tDescription\tFrom\tTrust\tIdentifier")
	for i, skill := range page.GetSkills() {
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", strs.Number(float64(int(page.GetStart())+i+1)), skill.GetName(), strs.Line(skill.GetDescription()),
			skill.GetLabel(), trustCell(skill, "Official"), skill.GetIdentifier())
	}
	table.Flush()
	var nav []string
	if page.GetPage() > 1 {
		nav = append(nav, fmt.Sprintf("--page %s for the previous page", number(page.GetPage()-1)))
	}
	if page.GetPage() < page.GetPages() {
		nav = append(nav, fmt.Sprintf("--page %s for the next page", number(page.GetPage()+1)))
	}
	if len(nav) > 0 {
		fmt.Fprintln(c.Out(), "  Add "+strings.Join(nav, ", or ")+".")
	}
	if source == "all" && len(page.GetCounts()) > 0 {
		counts := slices.Clone(page.GetCounts())
		slices.SortFunc(counts, func(a, b *skillsv1.SourceCount) int { return strings.Compare(a.GetSource(), b.GetSource()) })
		var parts []string
		for _, count := range counts {
			parts = append(parts, count.GetSource()+" "+number(count.GetCount()))
		}
		say(c, skillsv1.Tone_TONE_DIM, "  Skills by source: %s.", strings.Join(parts, ", "))
	}
	if late := page.GetTimedOut(); len(late) > 0 {
		say(c, skillsv1.Tone_TONE_WARN, "  Timed-out sources (omitted): %s. Re-run to check cached results.",
			strings.Join(late, ", "))
	}
	say(c, skillsv1.Tone_TONE_DIM, "Preview a skill with icebath skills inspect <identifier>, install it with icebath skills install <identifier>, or search with "+
		"icebath skills search <query>.")
}

func search(service skillsv1connect.SkillsServiceClient) *cobra.Command {
	var source string
	var limit int
	var asJSON bool
	command := &cobra.Command{
		Use:     "search <query>",
		Short:   "Search the skill registries",
		Long:    "Searches all skill registries for the given query and lists matching skills. Preview with inspect or install with install.",
		Example: "  icebath skills search \"pdf forms\"\n  icebath skills search docker --source openai --json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkSource(source); err != nil {
				return err
			}
			c := cli.NewConsole(cmd)
			if !asJSON {
				fmt.Fprintln(c.Out())
				say(c, skillsv1.Tone_TONE_HEADING, "Searching for “%s”...", args[0])
			}
			response, err := service.Search(cmd.Context(), &skillsv1.SearchRequest{Scope: here(cmd.Context()), Query: args[0], Source: source, Limit: int32(limit)})
			if err != nil {
				return err
			}
			if asJSON {
				rows := []map[string]string{}
				for _, skill := range response.GetSkills() {
					rows = append(rows, map[string]string{"name": skill.GetName(), "identifier": skill.GetIdentifier(), "source": skill.GetSource(),
						"trust_level": skill.GetTrust(), "description": skill.GetDescription()})
				}
				encoder := json.NewEncoder(c.Out())
				encoder.SetEscapeHTML(false)
				encoder.SetIndent("", "  ")
				return encoder.Encode(rows)
			}
			if len(response.GetSkills()) == 0 {
				say(c, skillsv1.Tone_TONE_DIM, "No skill matches “%s”. Try a different query, or run icebath skills browse to list all skills.", args[0])
				return nil
			}
			say(c, skillsv1.Tone_TONE_HEADING, "%s found:", strs.Count(len(response.GetSkills()), "skill"))
			table := tabwriter.NewWriter(c.Out(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(table, "Name\tDescription\tFrom\tTrust\tIdentifier")
			for _, skill := range response.GetSkills() {
				fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", skill.GetName(), strs.Line(skill.GetDescription()), skill.GetLabel(), trustCell(skill, "Official"),
					skill.GetIdentifier())
			}
			table.Flush()
			say(c, skillsv1.Tone_TONE_DIM, "Preview a skill with icebath skills inspect <identifier>, or install it with icebath skills install <identifier>. "+
				"Add --json to get the list for a script.")
			return nil
		},
	}
	command.Flags().StringVar(&source, "source", "all", "Source to search, such as nvidia or openai, or all")
	command.Flags().IntVar(&limit, "limit", 25, "Largest number of results to show")
	command.Flags().BoolVar(&asJSON, "json", false, "Print JSON with full identifiers, for scripts")
	return command
}

// Flags for installing a hub skill.
type installOptions struct {
	category, name        string
	force, yes, reinstall bool
}

// categoryName matches a valid skill category path, compiled on first use.
var categoryName = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z][a-z0-9_/-]*$`) })

// Stages, scans, and prompts to install a skill, returning the final outcome.
func installSkill(c *cli.Console, service skillsv1connect.SkillsServiceClient, identifier string, o installOptions) (skillsv1.Outcome, error) {
	ctx := c.Context()
	request := &skillsv1.StageRequest{Scope: here(ctx), Identifier: identifier, Category: o.category, Name: o.name, Force: o.force, Yes: o.yes,
		Reinstall: o.reinstall}
	for {
		stream, err := service.Stage(ctx, request)
		if err != nil {
			return skillsv1.Outcome_OUTCOME_FAILED, err
		}
		final, err := drain(stream.Receive, func(r *skillsv1.StageResponse) (*skillsv1.Line, bool) { return r.GetLine(), r.GetDone() }, c)
		stream.Close()
		if err != nil {
			return skillsv1.Outcome_OUTCOME_FAILED, err
		}
		pending := final.GetPending()
		switch final.GetOutcome() {
		case skillsv1.Outcome_OUTCOME_NEEDS_NAME:
			fmt.Fprintln(c.Out())
			say(c, skillsv1.Tone_TONE_WARN, "The SKILL.md at %s has no skill name, and none could be derived from the URL.", pending.GetUrl())
			say(c, skillsv1.Tone_TONE_HEADING, "Enter a skill name using lowercase letters, digits, hyphens, and underscores, starting with a letter.")
			name, ok := c.Answer("Name: ")
			if !ok || name == "" {
				say(c, skillsv1.Tone_TONE_DIM, "Nothing was installed.")
				return skillsv1.Outcome_OUTCOME_FAILED, nil
			}
			request.Name = name
			continue
		case skillsv1.Outcome_OUTCOME_STAGED:
			return commit(c, service, pending)
		}
		// Hub output explains any block; hint at override flags when applicable.
		switch {
		case !final.GetForceable() || o.force:
		case final.GetOutcome() == skillsv1.Outcome_OUTCOME_FAILED:
			say(c, skillsv1.Tone_TONE_DIM, "Add --force to install it anyway.")
		default:
			say(c, skillsv1.Tone_TONE_DIM, "Add --reinstall to reinstall with security scanning, or --force to bypass scan blocks.")
		}
		return final.GetOutcome(), nil
	}
}

// Reads a stream of lines to its last message, printing each line
func drain[R any](receive func() (*R, error), parts func(*R) (*skillsv1.Line, bool), c *cli.Console) (*R, error) {
	for {
		response, err := receive()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("The server closed the stream before finishing. Run the command again.")
		}
		if err != nil {
			return nil, err
		}
		line, done := parts(response)
		show(c, line)
		if done {
			return response, nil
		}
	}
}

// Prompts for category and confirmation before committing or discarding a staged skill.
func commit(c *cli.Console, service skillsv1connect.SkillsServiceClient, pending *skillsv1.Pending) (skillsv1.Outcome, error) {
	ctx := c.Context()
	discard := func() (skillsv1.Outcome, error) {
		_, err := service.Discard(ctx, &skillsv1.DiscardRequest{Scope: here(ctx), Id: pending.GetId()})
		return skillsv1.Outcome_OUTCOME_UNSPECIFIED, err
	}
	category := pending.GetCategory()
	if pending.GetAskCategory() {
		fmt.Fprintln(c.Out())
		if existing := pending.GetCategories(); len(existing) > 0 {
			say(c, skillsv1.Tone_TONE_HEADING, "Enter an existing or new category for the skill, or press Enter to leave it uncategorized.")
			say(c, skillsv1.Tone_TONE_DIM, "Your categories: %s", strings.Join(existing, ", "))
		} else {
			say(c, skillsv1.Tone_TONE_HEADING, "Enter a category for the skill, or press Enter to place it directly in %s/<name>/.", pending.GetSkillsDir())
		}
		answer, _ := c.Answer("Category: ")
		if answer != "" && !categoryName().MatchString(answer) {
			say(c, skillsv1.Tone_TONE_DIM, "“%s” is not a valid category; leaving the skill uncategorized.", answer)
			answer = ""
		}
		category = answer
	}
	where := category
	if where != "" {
		where += "/"
	}
	files := fmt.Sprintf("Its files go in %s/%s%s/.", pending.GetSkillsDir(), where, pending.GetName())
	fmt.Fprintln(c.Out())
	if pending.GetOfficial() {
		panel(c, "Optional skill from icebath", "Built-in optional skill from icebath. It stays disabled until installed.", "",
			"Installing copies it into your skills folder, where the agent can use it.", "", files)
	} else {
		panel(c, "Third-party skill", "Install third-party skills at your own risk.", "",
			"Skills can contain agent instructions, shell commands, and scripts.",
			"Automated scans are not exhaustive; review the installed files.", "", files)
	}
	if !c.Agree(fmt.Sprintf("Install skill %s? [y/N] ", pending.GetName()), false) {
		say(c, skillsv1.Tone_TONE_DIM, "Nothing was installed.")
		return discard()
	}
	stream, err := service.Commit(ctx, &skillsv1.CommitRequest{Scope: here(ctx), Id: pending.GetId(), Category: category})
	if err != nil {
		return skillsv1.Outcome_OUTCOME_FAILED, err
	}
	defer stream.Close()
	final, err := drain(stream.Receive, func(r *skillsv1.CommitResponse) (*skillsv1.Line, bool) { return r.GetLine(), r.GetDone() }, c)
	if err != nil {
		return skillsv1.Outcome_OUTCOME_FAILED, err
	}
	return final.GetOutcome(), nil
}

func install(service skillsv1connect.SkillsServiceClient) *cobra.Command {
	var o installOptions
	command := &cobra.Command{
		Use:   "install <identifier>",
		Short: "Install a skill",
		Long: "Installs a skill by identifier (such as openai/skills/skill-creator), name, or SKILL.md URL after scanning and " +
			"confirmation.",
		Example: "  icebath skills install openai/skills/skill-creator\n" +
			"  icebath skills install https://example.com/skills/report/SKILL.md --name report",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			outcome, err := installSkill(cli.NewConsole(cmd), service, args[0], o)
			if err != nil {
				return err
			}
			if outcome == skillsv1.Outcome_OUTCOME_FAILED {
				return cli.Exit(1)
			}
			return nil
		},
	}
	command.Flags().StringVar(&o.category, "category", "", "Category folder to install the skill into")
	command.Flags().StringVar(&o.name, "name", "", "Name for the skill, for a SKILL.md without a name")
	command.Flags().BoolVar(&o.force, "force", false, "Install even when the scan blocks the skill")
	command.Flags().BoolVar(&o.reinstall, "reinstall", false, "Install over an installed copy, with the scan still deciding")
	command.Flags().BoolVarP(&o.yes, "yes", "y", false, "Go ahead without asking first")
	return command
}

func inspect(service skillsv1connect.SkillsServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "inspect <identifier>",
		Short: "Preview a skill without installing it",
		Long:  "Shows a skill's name, description, source and trust, and the start of its SKILL.md, without installing it.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			stream, err := service.Inspect(cmd.Context(), &skillsv1.InspectRequest{Scope: here(cmd.Context()), Identifier: args[0]})
			if err != nil {
				return err
			}
			defer stream.Close()
			final, err := drain(stream.Receive, func(r *skillsv1.InspectResponse) (*skillsv1.Line, bool) { return r.GetLine(), r.GetDone() }, c)
			if err != nil {
				return err
			}
			skill := final.GetSkill()
			if skill == nil {
				return nil
			}
			fmt.Fprintln(c.Out())
			info := []string{"Name: " + skill.GetName(), "Description: " + skill.GetDescription(), "From: " + skill.GetSource(),
				"Trust: " + trustCell(skill, "Official"), "Identifier: " + skill.GetIdentifier()}
			if tags := skill.GetTags(); len(tags) > 0 {
				info = append(info, "Tags: "+strings.Join(tags, ", "))
			}
			panel(c, "Skill: "+skill.GetName(), append(info, skill.GetDetails()...)...)
			if preview := final.GetPreview(); preview != "" {
				panel(c, "SKILL.md preview", preview)
				say(c, skillsv1.Tone_TONE_DIM, "  Install it with icebath skills install %s.", skill.GetIdentifier())
			}
			fmt.Fprintln(c.Out())
			return nil
		},
	}
}

func check(service skillsv1connect.SkillsServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "check [name]",
		Short: "Check your hub skills for updates",
		Long:  "Checks the skills you installed from the hub, or the one you name, for newer versions.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.Check(cmd.Context(), &skillsv1.CheckRequest{Scope: here(cmd.Context()), Name: strs.First(args)})
			if err != nil {
				return err
			}
			rows := response.GetSkills()
			if len(rows) == 0 {
				say(c, skillsv1.Tone_TONE_DIM, "You have no hub skills to check.")
				return nil
			}
			say(c, skillsv1.Tone_TONE_HEADING, "Hub updates for your skills")
			table := tabwriter.NewWriter(c.Out(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(table, "Name\tFrom\tState")
			updates := 0
			var orphaned []string
			for _, row := range rows {
				fmt.Fprintf(table, "%s\t%s\t%s\n", row.GetName(), row.GetSource(), checkState(row.GetStatus()))
				switch row.GetStatus() {
				case "update_available":
					updates++
				case "orphaned":
					orphaned = append(orphaned, row.GetName())
				}
			}
			table.Flush()
			say(c, skillsv1.Tone_TONE_DIM, "Checked %s (%s).", strs.Count(len(rows), "skill"), waiting(updates))
			if len(orphaned) > 0 {
				say(c, skillsv1.Tone_TONE_WARN, "Missing or invalid skill folders: %s. Remove stale records with: icebath skills uninstall <name>.",
					strings.Join(orphaned, ", "))
			}
			return nil
		},
	}
}

func update(service skillsv1connect.SkillsServiceClient) *cobra.Command {
	var force bool
	command := &cobra.Command{
		Use:   "update [name]",
		Short: "Update the skills you installed from the hub",
		Long:  "Updates every skill you installed from the hub, or the one you name. Skills you edited are skipped unless you pass --force.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			stream, err := service.Update(cmd.Context(), &skillsv1.UpdateRequest{Scope: here(cmd.Context()), Name: strs.First(args), Force: force})
			if err != nil {
				return err
			}
			defer stream.Close()
			final, err := drain(stream.Receive, func(r *skillsv1.UpdateResponse) (*skillsv1.Line, bool) { return r.GetLine(), r.GetDone() }, cli.NewConsole(cmd))
			if err != nil {
				return err
			}
			if !final.GetOk() {
				return cli.Exit(1)
			}
			return nil
		},
	}
	command.Flags().BoolVar(&force, "force", false, "Also update the skills you edited, replacing your changes")
	return command
}

func audit(service skillsv1connect.SkillsServiceClient) *cobra.Command {
	var deep bool
	command := &cobra.Command{
		Use:   "audit [name]",
		Short: "Rescan installed hub skills for risks",
		Long: "Runs the security scan again on the skills you installed from the hub, or on the one you name. With --deep, audit also " +
			"analyzes Python files' code.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			stream, err := service.Audit(cmd.Context(), &skillsv1.AuditRequest{Scope: here(cmd.Context()), Name: strs.First(args), Deep: deep})
			if err != nil {
				return err
			}
			defer stream.Close()
			_, err = drain(stream.Receive, func(r *skillsv1.AuditResponse) (*skillsv1.Line, bool) { return r.GetLine(), r.GetDone() }, cli.NewConsole(cmd))
			return err
		},
	}
	command.Flags().BoolVar(&deep, "deep", false, "Also analyze Python files' code in depth")
	return command
}

func uninstall(service skillsv1connect.SkillsServiceClient) *cobra.Command {
	var yes bool
	command := &cobra.Command{
		Use:   "uninstall <name>",
		Short: "Remove a skill you installed from the hub",
		Long:  "Deletes the skill from this profile, after asking.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			if !yes {
				fmt.Fprintln(c.Out())
				if !c.Agree(fmt.Sprintf("Uninstall the skill %s? Its files are deleted from this profile. [y/N] ", args[0]), false) {
					say(c, skillsv1.Tone_TONE_DIM, "Nothing was uninstalled.")
					return nil
				}
			}
			response, err := service.Uninstall(cmd.Context(), &skillsv1.UninstallRequest{Scope: here(cmd.Context()), Name: args[0]})
			if err != nil {
				return err
			}
			if !response.GetOk() {
				say(c, skillsv1.Tone_TONE_BAD, "%s", response.GetMessage())
				return cli.Exit(1)
			}
			say(c, skillsv1.Tone_TONE_GOOD, "%s", response.GetMessage())
			return nil
		},
	}
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Go ahead without asking first")
	return command
}

func publish(service skillsv1connect.SkillsServiceClient) *cobra.Command {
	var to, repo string
	command := &cobra.Command{
		Use:   "publish <skill_path>",
		Short: "Publish a skill to a registry",
		Long: "Publishes a skill folder, given by its path in the skills folder or a full path, once it passes the security scan. --to " +
			"picks GitHub or ClawHub.",
		Example: "  icebath skills publish my-skill --to github --repo you/skills",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if to != "github" && to != "clawhub" {
				return fmt.Errorf("--to takes github or clawhub, not “%s”.", to)
			}
			stream, err := service.Publish(cmd.Context(), &skillsv1.PublishRequest{Scope: here(cmd.Context()), Path: args[0], To: to, Repo: repo})
			if err != nil {
				return err
			}
			defer stream.Close()
			_, err = drain(stream.Receive, func(r *skillsv1.PublishResponse) (*skillsv1.Line, bool) { return r.GetLine(), r.GetDone() }, cli.NewConsole(cmd))
			return err
		},
	}
	command.Flags().StringVar(&to, "to", "github", "Registry to publish to: github or clawhub")
	command.Flags().StringVar(&repo, "repo", "", "GitHub repository to publish to, such as openai/skills")
	return command
}

func snapshot(service skillsv1connect.SkillsServiceClient) *cobra.Command {
	root := &cobra.Command{Use: "snapshot", Short: "Save your skills to a file, or install them from one",
		Long: "A snapshot lists the skills you installed from the hub and your skill sources, so you can set up the same skills in another " +
			"profile or on another computer.",
		Args: cobra.NoArgs}
	export := &cobra.Command{
		Use:     "export <output>",
		Short:   "Save your hub skills and sources to a file",
		Long:    "Writes the skills you installed from the hub and your skill sources to a JSON file, or to standard output when the file is -.",
		Example: "  icebath skills snapshot export skills.json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.Export(cmd.Context(), &skillsv1.ExportRequest{Scope: here(cmd.Context())})
			if err != nil {
				return err
			}
			if args[0] == "-" {
				_, err = io.WriteString(c.Out(), response.GetSnapshot())
				return err
			}
			if err := fsx.Write(args[0], []byte(response.GetSnapshot()), 0o644); err != nil {
				return err
			}
			say(c, skillsv1.Tone_TONE_GOOD, "Saved the snapshot to %s.", filepath.Clean(args[0]))
			say(c, skillsv1.Tone_TONE_DIM, "It lists %s and %s.", strs.Count(int(response.GetSkills()), "skill"), strs.Count(int(response.GetTaps()), "skill source"))
			return nil
		},
	}
	var force bool
	load := &cobra.Command{
		Use:     "import <input>",
		Short:   "Install skills from a snapshot",
		Long:    "Adds the skill sources and installs the skills that a snapshot file lists.",
		Example: "  icebath skills snapshot import skills.json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return importSnapshot(cli.NewConsole(cmd), service, args[0], force)
		},
	}
	load.Flags().BoolVar(&force, "force", false, "Install even when the scan advises caution")
	root.AddCommand(export, load)
	return root
}

// Adds snapshot sources and installs listed skills, prompting unless forced.
func importSnapshot(c *cli.Console, service skillsv1connect.SkillsServiceClient, input string, force bool) error {
	path := filepath.Clean(input)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		say(c, skillsv1.Tone_TONE_BAD, "File not found: %s.", path)
		return cli.Exit(1)
	}
	if err != nil {
		return err
	}
	if !utf8.Valid(data) {
		return fmt.Errorf("Snapshot %s is not valid UTF-8 text.", path)
	}
	snap, err := hub.ReadSnapshot(data)
	if err != nil {
		say(c, skillsv1.Tone_TONE_BAD, "%s is not a valid JSON snapshot.", path)
		return cli.Exit(1)
	}
	ctx := c.Context()
	if len(snap.Taps) > 0 {
		for _, tap := range snap.Taps {
			if tap.Repo != "" {
				if _, err := service.Tap(ctx, &skillsv1.TapRequest{Scope: here(ctx), Repo: tap.Repo, Path: tap.Path}); err != nil {
					return err
				}
			}
		}
		say(c, skillsv1.Tone_TONE_DIM, "Added %s.", strs.Count(len(snap.Taps), "skill source"))
	}
	if len(snap.Skills) == 0 {
		say(c, skillsv1.Tone_TONE_DIM, "The snapshot does not list any skills to install.")
		return nil
	}
	say(c, skillsv1.Tone_TONE_HEADING, "Installing %s from the snapshot...", strs.Count(len(snap.Skills), "skill"))
	var failed []string
	for _, skill := range snap.Skills {
		if skill.Identifier == "" {
			say(c, skillsv1.Tone_TONE_WARN, "Skipped %s, which has no identifier.", cmp.Or(skill.Name, "a skill without a name"))
			continue
		}
		label := cmp.Or(skill.Name, skill.Identifier)
		say(c, skillsv1.Tone_TONE_HEADING, "%s", label)
		o := installOptions{category: skill.Category, force: force}
		// Preserve the user-assigned name for URL-installed skills when SKILL.md omits a name.
		if skill.Source == "url" {
			o.name = skill.Name
		}
		outcome, err := installSkill(c, service, skill.Identifier, o)
		if err != nil {
			return err
		}
		if outcome == skillsv1.Outcome_OUTCOME_FAILED {
			failed = append(failed, label)
		}
	}
	if len(failed) > 0 {
		say(c, skillsv1.Tone_TONE_BAD, "Some snapshot skills failed to install (see above): %s.", strings.Join(failed, ", "))
		return cli.Exit(1)
	}
	say(c, skillsv1.Tone_TONE_GOOD, "Installed every skill in the snapshot.")
	return nil
}

func taps(service skillsv1connect.SkillsServiceClient) *cobra.Command {
	root := &cobra.Command{Use: "tap", Short: "Add or remove skill sources",
		Long: "A skill source is a GitHub repository containing skills. icebath searches your sources alongside built-in registries.",
		Args: cobra.NoArgs}
	list := &cobra.Command{
		Use:   "list",
		Short: "List your skill sources",
		Long:  "Lists added GitHub skill sources and their skill folder paths.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.Taps(cmd.Context(), &skillsv1.TapsRequest{Scope: here(cmd.Context())})
			if err != nil {
				return err
			}
			if len(response.GetTaps()) == 0 {
				say(c, skillsv1.Tone_TONE_DIM, "You have not added any skill sources, so icebath searches only its built-in registries.")
				return nil
			}
			say(c, skillsv1.Tone_TONE_HEADING, "Your skill sources")
			table := tabwriter.NewWriter(c.Out(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(table, "Repository\tFolder")
			for _, tap := range response.GetTaps() {
				fmt.Fprintf(table, "%s\t%s\n", tap.GetRepo(), cmp.Or(tap.GetPath(), "skills/"))
			}
			return table.Flush()
		},
	}
	var folder string
	add := &cobra.Command{
		Use:   "add <repo>",
		Short: "Add a GitHub repository as a skill source",
		Long: "Adds the repository, given as owner/name, to your skill sources. Its skills are read from its skills/ folder, or the folder " +
			"given with --path. With --path, an existing source switches to reading its skills from that folder.",
		Example: "  icebath skills tap add openai/skills\n  icebath skills tap add acme/agents --path tools/skills",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			scope := here(cmd.Context())
			known, err := service.Taps(cmd.Context(), &skillsv1.TapsRequest{Scope: scope})
			if err != nil {
				return err
			}
			response, err := service.Tap(cmd.Context(), &skillsv1.TapRequest{Scope: scope, Repo: args[0], Path: folder})
			if err != nil {
				return err
			}
			switch {
			case !response.GetChanged():
				say(c, skillsv1.Tone_TONE_WARN, "%s is already a skill source.", args[0])
			case slices.ContainsFunc(known.GetTaps(), func(tap *skillsv1.SkillTap) bool { return tap.GetRepo() == args[0] }):
				say(c, skillsv1.Tone_TONE_GOOD, "Updated source %s to read skills from %s.", args[0], strings.Trim(folder, "/ ")+"/")
			default:
				say(c, skillsv1.Tone_TONE_GOOD, "Added the skill source %s.", args[0])
			}
			return nil
		},
	}
	add.Flags().StringVar(&folder, "path", "", "Repository folder with its skills. Default: skills/")
	remove := &cobra.Command{
		Use:     "remove <name>",
		Short:   "Remove a skill source",
		Long:    "Removes the repository, given as owner/name, from your skill sources.",
		Example: "  icebath skills tap remove openai/skills",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.Tap(cmd.Context(), &skillsv1.TapRequest{Scope: here(cmd.Context()), Repo: args[0], Remove: true})
			if err != nil {
				return err
			}
			if response.GetChanged() {
				say(c, skillsv1.Tone_TONE_GOOD, "Removed the skill source %s.", args[0])
			} else {
				say(c, skillsv1.Tone_TONE_BAD, "%s is not in your skill sources.", args[0])
			}
			return nil
		},
	}
	root.AddCommand(list, add, remove)
	return root
}

func trust(service skillsv1connect.SkillsServiceClient, action string) *cobra.Command {
	short := "Trust a project directory to load its skills"
	long := "Trusts a project so icebath loads skills from .icebath/skills or .agents/skills."
	if action == "untrust" {
		short = "Stop loading a project's skills"
		long = "Revokes trust for a project so its local skills no longer load."
	}
	return &cobra.Command{
		Use:   action + " [path]",
		Short: short,
		Long:  long + " Targets the given path, or the current git repository root if omitted.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.Trust(cmd.Context(), &skillsv1.TrustRequest{Scope: here(cmd.Context()), Path: strs.First(args), Untrust: action == "untrust"})
			if err != nil {
				return err
			}
			for _, line := range response.GetLines() {
				show(c, line)
			}
			return nil
		},
	}
}
