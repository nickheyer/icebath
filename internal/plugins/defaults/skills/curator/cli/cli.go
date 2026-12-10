// Curator CLI commands for inspecting status, running curation, managing skills, reviewing change history, and undoing runs.
package cli

import (
	"cmp"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/skills"
	curatorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/curator/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/curator/v1/curatorv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// shownRuns caps the number of recent runs printed by status.
const shownRuns = 10

type commands struct{}

func Register(registry *cli.Registry) {
	registry.Register(commands{})
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := curatorv1connect.NewCuratorServiceClient(conn)
	root := &cobra.Command{
		Use:     "curator",
		GroupID: cli.GroupAbilities,
		Short:   "Maintain agent-written skills",
		Long: "Maintains agent-written skills by marking stale skills, archiving unused skills, and (when enabled) merging " +
			"overlapping skills. Runs automatically while idle and records undoable changes. Shows status when invoked with no subcommand.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return status(cmd, service) },
	}
	root.AddCommand(&cobra.Command{Use: "status", Short: "Show curator status and recent runs", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return status(cmd, service) }},
		run(service), stop(service), pause(service, true), pause(service, false), list(service),
		hold(service, "pin", "Prevent curator from archiving or merging a skill"),
		hold(service, "unpin", "Allow curator to manage a skill again"),
		hold(service, "lock", "Prevent agent from modifying a skill"),
		hold(service, "unlock", "Allow agent to modify a skill again"),
		hold(service, "adopt", "Allow curator to manage a user-added skill"),
		hold(service, "archive", "Move a skill to the archive where it can be restored"),
		hold(service, "restore", "Restore a skill from the archive"),
		undo(service), clean(service, false), clean(service, true), changes(service), revert(service))
	return []*cobra.Command{root}
}

// confirmed returns true if force is set or the user confirms the prompt, printing a notice otherwise.
func confirmed(c *cli.Console, force bool, question string) bool {
	if force || c.Confirm(question, false) {
		return true
	}
	c.Say("Nothing changed.")
	return false
}

// kind returns the table label for a run (Run, Preview, or Restore).
func kind(run *curatorv1.Run) string {
	switch {
	case run.GetPreview():
		return "Preview"
	case run.GetUndone():
		return "Restore"
	}
	return "Run"
}

// status prints current curator state and recent run history.
func status(cmd *cobra.Command, service curatorv1connect.CuratorServiceClient) error {
	c := cli.NewConsole(cmd)
	state, err := service.State(cmd.Context(), &curatorv1.StateRequest{})
	if err != nil {
		return err
	}
	standing := "On"
	switch {
	case state.GetRunning():
		standing = "Running now"
	case !state.GetEnabled():
		standing = "Off (manual runs only)"
	case state.GetPaused():
		standing = "Paused (manual runs only until resumed)"
	}
	last, next := "", "When idle"
	if at := state.GetLastRun(); at != nil {
		last = strs.When(at.AsTime())
	}
	if at := state.GetNextRun(); at != nil && state.GetEnabled() && !state.GetPaused() && time.Until(at.AsTime()) > 0 {
		next = strs.Relative(at.AsTime()) + " (when idle)"
	}
	merge := "Off"
	if state.GetConsolidate() {
		merge = "On (model merges overlapping skills)"
	}
	c.Pairs("Curator", [][2]string{
		{"State", standing},
		{"Last run", last},
		{"Next run", next},
		{"Runs", strs.Number(float64(state.GetRuns()))},
		{"Merge", merge},
	})
	history := state.GetHistory()
	if len(history) == 0 {
		c.Blank()
		c.Say("No runs yet.")
		return nil
	}
	var rows [][]string
	for _, r := range history[:min(shownRuns, len(history))] {
		rows = append(rows, []string{r.GetId(), strs.When(r.GetStarted().AsTime()), kind(r), r.GetSummary()})
	}
	c.Blank()
	c.Table([]string{"Run", "When", "Kind", "Summary"}, rows)
	if hidden := len(history) - shownRuns; hidden > 0 {
		c.Say("  " + strs.Count(hidden, "older run") + " not shown.")
	}
	if !state.GetLogged() {
		c.Blank()
		c.Warning("Skill change history is disabled, so runs cannot be undone. Enable History in Skills options.")
	}
	return nil
}

// report formats a run's changes by action category.
func report(run *curatorv1.Run) []string {
	verb := func(done, would string) string {
		if run.GetPreview() {
			return would
		}
		return done
	}
	var lines []string
	section := func(heading string, names []string) {
		if len(names) > 0 {
			lines = append(lines, heading+": "+strs.And(names)+".")
		}
	}
	section(verb("Marked stale", "To mark stale"), run.GetStale())
	section("Back in use", run.GetRevived())
	section(verb("Archived", "To archive"), run.GetArchived())
	section(verb("Deleted from the archive", "To delete from the archive"), run.GetDeleted())
	var merges []string
	for _, m := range run.GetMerges() {
		merges = append(merges, m.GetFrom()+" into "+m.GetInto())
	}
	section("Merged", merges)
	section(verb("Created", "To create"), run.GetCreated())
	section("Changed", run.GetChanged())
	return lines
}

func run(service curatorv1connect.CuratorServiceClient) *cobra.Command {
	var preview bool
	command := &cobra.Command{
		Use:   "run",
		Short: "Run skill curation now",
		Long: "Runs the curator immediately and streams each step. When merging is enabled, a model merges overlapping skills " +
			"(which takes longer and uses tokens). With --preview, prints planned actions without modifying files. Disconnecting " +
			"leaves the run continuing on the server; use `icebath curator stop` to cancel.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			stream, err := service.Run(cmd.Context(), &curatorv1.RunRequest{Preview: preview})
			if err != nil {
				return err
			}
			defer stream.Close()
			// Print each step only when its name changes, avoiding duplicates as elapsed time updates.
			said := ""
			for {
				event, err := stream.Receive()
				if errors.Is(err, io.EOF) {
					return errors.New("icebath stopped responding before the run finished. The run continues in the background and will appear in `icebath curator` when done.")
				}
				if err != nil {
					return err
				}
				switch kind := event.GetKind().(type) {
				case *curatorv1.RunEvent_Status:
					if step := strings.TrimSuffix(strings.Split(kind.Status, ",")[0], "..."); step != said {
						said = step
						c.Info(kind.Status)
					}
				case *curatorv1.RunEvent_Line:
					switch text := kind.Line.GetText(); kind.Line.GetTone() {
					case curatorv1.Tone_TONE_GOOD:
						c.Success(text)
					case curatorv1.Tone_TONE_WARN:
						c.Warning(text)
					case curatorv1.Tone_TONE_BAD:
						c.Failure(text)
					default:
						c.Say("  " + text)
					}
				case *curatorv1.RunEvent_Done:
					done := kind.Done
					c.Blank()
					c.Say(done.GetSummary())
					for _, line := range report(done) {
						c.Say("  " + line)
					}
					if words := strings.TrimSpace(done.GetWords()); words != "" {
						c.Blank()
						c.Say("Merge pass output:", cli.Dim)
						c.Say(words)
					}
					if failure := done.GetFailure(); failure != "" {
						return c.Fail(strs.Full(failure))
					}
					return nil
				}
			}
		},
	}
	command.Flags().BoolVar(&preview, "preview", false, "Print planned actions without modifying files")
	return command
}

func stop(service curatorv1connect.CuratorServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the active run",
		Long:  "Stops the active curator run across any icebath instance and records partial changes in history.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			response, err := service.Stop(cmd.Context(), &curatorv1.StopRequest{})
			if err != nil {
				return err
			}
			cli.NewConsole(cmd).Success(response.GetMessage())
			return nil
		},
	}
}

func pause(service curatorv1connect.CuratorServiceClient, paused bool) *cobra.Command {
	use, short := "resume", "Resume automatic curator runs"
	if paused {
		use, short = "pause", "Pause automatic curator runs"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Long:  short + ". Manual runs started via `icebath curator run` still execute.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			response, err := service.Pause(cmd.Context(), &curatorv1.PauseRequest{Paused: paused})
			if err != nil {
				return err
			}
			cli.NewConsole(cmd).Success(response.GetMessage())
			return nil
		},
	}
}

// origin returns a short label for a skill's provenance.
func origin(s *curatorv1.Skill) string {
	from := map[string]string{"agent": "Agent", "learn": "/learn", "bundled": "Bundled", "hub": "Skills hub",
		"external": "Extra folder"}[s.GetProvenance()]
	return cmp.Or(from, "Custom")
}

func list(service curatorv1connect.CuratorServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "skills",
		Short: "List profile skills and curator status",
		Long: "Lists each skill in the profile with its state, usage count, last active time, origin, and curator status. " +
			"The curator manages agent-written and adopted skills, skipping pinned skills and skills required by jobs, bundles, or always-loaded config.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			state, err := service.State(cmd.Context(), &curatorv1.StateRequest{})
			if err != nil {
				return err
			}
			if len(state.GetSkills()) == 0 {
				c.Say("No skills found in profile.")
				return nil
			}
			var rows [][]string
			for _, s := range state.GetSkills() {
				var marks []string
				for _, mark := range []struct {
					on   bool
					word string
				}{{s.GetPinned(), "Pinned"}, {s.GetLocked(), "Locked"}, {s.GetTended(), "Managed"}, {s.GetNeeded(), "Loaded by name"}} {
					if mark.on {
						marks = append(marks, mark.word)
					}
				}
				last := ""
				if at := s.GetLastActive(); at != nil {
					last = strs.When(at.AsTime())
				}
				rows = append(rows, []string{s.GetName(), strs.Capital(cmp.Or(s.GetState(), skills.StateActive)), strs.Number(float64(s.GetUses())),
					last, origin(s), strings.Join(marks, ", ")})
			}
			c.Table([]string{"Skill", "State", "Uses", "Last active", "From", "Marks"}, rows)
			return nil
		},
	}
}

// hold constructs a single-skill action subcommand (pin, unpin, lock, unlock, adopt, archive, or restore).
func hold(service curatorv1connect.CuratorServiceClient, verb, short string) *cobra.Command {
	return &cobra.Command{
		Use:   verb + " <skill>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Server resolves the active profile from the request context.
			const profile = ""
			name := args[0]
			skill := &curatorv1.SkillRequest{Profile: profile, Name: name}
			var response *curatorv1.ChangeResponse
			var err error
			switch verb {
			case "pin", "unpin":
				response, err = service.Pin(cmd.Context(), &curatorv1.PinRequest{Profile: profile, Name: name, Pinned: verb == "pin"})
			case "lock", "unlock":
				response, err = service.Lock(cmd.Context(), &curatorv1.LockRequest{Profile: profile, Name: name, Locked: verb == "lock"})
			case "adopt":
				response, err = service.Adopt(cmd.Context(), skill)
			case "archive":
				response, err = service.Archive(cmd.Context(), skill)
			default:
				response, err = service.Restore(cmd.Context(), skill)
			}
			if err != nil {
				return err
			}
			cli.NewConsole(cmd).Success(response.GetMessage())
			return nil
		},
	}
}

func undo(service curatorv1connect.CuratorServiceClient) *cobra.Command {
	var force bool
	command := &cobra.Command{
		Use:   "undo <run>",
		Short: "Undo all changes from a run",
		Long: "Reverts all changes made by the specified run ID from `icebath curator`, restoring archived skills and undoing merges. " +
			"Requires History to be enabled in Skills options.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			if !confirmed(c, force, "Revert all changes from run "+args[0]+"?") {
				return cli.Exit(1)
			}
			response, err := service.Undo(cmd.Context(), &curatorv1.UndoRequest{Id: args[0]})
			if err != nil {
				return err
			}
			c.Success(response.GetMessage())
			return nil
		},
	}
	command.Flags().BoolVarP(&force, "yes", "y", false, "Skip confirmation prompt")
	return command
}

// clean constructs either the prune subcommand (archive unused skills) or the purge subcommand (delete old archived skills).
// Both list matching skills and confirm before modifying anything.
func clean(service curatorv1connect.CuratorServiceClient, purge bool) *cobra.Command {
	var days int
	var dry, force bool
	use, short, long := "prune", "Archive unused skills",
		"Archives curator-managed skills unused for --days (longest unused first) after listing matches for confirmation. "+
			"Archived skills can be restored. Uses Archive threshold from Curator options when --days is omitted."
	if purge {
		use, short, long = "purge", "Permanently delete old archived skills",
			"Permanently deletes skills archived at least --days ago after listing matches for confirmation. "+
				"Uses Archive retention from Curator options when --days is omitted."
	}
	command := &cobra.Command{
		Use:   use,
		Short: short,
		Long:  long,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			request := &curatorv1.PruneRequest{Days: int32(days), DryRun: true}
			call := service.Prune
			if purge {
				call = service.Purge
			}
			found, err := call(cmd.Context(), request)
			if err != nil {
				return err
			}
			if len(found.GetNames()) == 0 {
				c.Say(found.GetMessage())
				return nil
			}
			c.Say(strs.Count(len(found.GetNames()), "matching skill") + ": " + strs.And(found.GetNames()) + ".")
			if dry {
				return nil
			}
			question := "Archive " + strs.Count(len(found.GetNames()), "skill") + "? You can restore them later."
			if purge {
				question = "Delete " + strs.Count(len(found.GetNames()), "archived skill") + " permanently?"
			}
			if !confirmed(c, force, question) {
				return cli.Exit(1)
			}
			request.DryRun = false
			done, err := call(cmd.Context(), request)
			if err != nil {
				return err
			}
			c.Success(done.GetMessage())
			return nil
		},
	}
	command.Flags().IntVar(&days, "days", 0, "Age threshold in days (defaults to Curator options)")
	command.Flags().BoolVar(&dry, "dry-run", false, "List matching skills without making changes")
	command.Flags().BoolVarP(&force, "yes", "y", false, "Skip confirmation prompt")
	return command
}

func changes(service curatorv1connect.CuratorServiceClient) *cobra.Command {
	var limit int
	command := &cobra.Command{
		Use:   "changes [skill]",
		Short: "List skill changes, newest first",
		Long: "Lists recorded skill changes newest-first, optionally filtered to one skill. " +
			"Use `icebath curator revert <id>` to revert an entry.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			request := &curatorv1.ChangesRequest{Limit: int32(limit)}
			if len(args) > 0 {
				request.Skill = args[0]
			}
			response, err := service.Changes(cmd.Context(), request)
			if err != nil {
				return err
			}
			if len(response.GetChanges()) == 0 {
				c.Say("No changes yet.")
				return nil
			}
			var rows [][]string
			for _, change := range response.GetChanges() {
				who := strs.Capital(change.GetActor())
				if change.GetActor() == skills.ActorUser {
					who = "You"
				}
				wording, _ := skills.Worded(change.GetAction())
				what := wording.Did
				if into := change.GetInto(); into != "" {
					what += ", into " + into
				}
				rows = append(rows, []string{change.GetId(), strs.When(change.GetWhen().AsTime()), who, what, change.GetSkill()})
			}
			c.Table([]string{"Change", "When", "Who", "What", "Skill"}, rows)
			if len(response.GetChanges()) == int(cmp.Or(request.GetLimit(), 200)) {
				c.Say("  Showing the newest " + strconv.Itoa(len(response.GetChanges())) + " changes. Pass --limit to see older entries.")
			}
			return nil
		},
	}
	command.Flags().IntVar(&limit, "limit", 0, "Maximum changes to list (defaults to 200)")
	return command
}

func revert(service curatorv1connect.CuratorServiceClient) *cobra.Command {
	var force bool
	command := &cobra.Command{
		Use:   "revert <change>",
		Short: "Revert a skill change",
		Long:  "Reverts a change by ID from `icebath curator changes` and records the revert as a new entry.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			if !confirmed(c, force, "Revert change "+args[0]+"?") {
				return cli.Exit(1)
			}
			response, err := service.Revert(cmd.Context(), &curatorv1.RevertRequest{Id: args[0]})
			if err != nil {
				return err
			}
			c.Success(response.GetMessage())
			return nil
		},
	}
	command.Flags().BoolVarP(&force, "yes", "y", false, "Skip confirmation prompt")
	return command
}
