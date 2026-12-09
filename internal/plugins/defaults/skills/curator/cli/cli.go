// The curator commands show the curator state and what its runs did, start a run or a preview that reports each step while it happens,
// stop, pause and resume the curator, pin, lock, adopt, archive and restore single skills, undo a run, clean up by hand and list the skill
// change log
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

// shownRuns is the number of runs that the status lists, newest first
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
		Long: "The curator tends the skills the agent wrote: it marks idle skills stale, archives skills that nobody used and, when you " +
			"allow it, merges skills that overlap. It runs on its own while you are away and records what each run did, so a run can be " +
			"undone. With no subcommand, curator shows its state.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return status(cmd, service) },
	}
	root.AddCommand(&cobra.Command{Use: "status", Short: "Show curator status and recent runs", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return status(cmd, service) }},
		run(service), stop(service), pause(service, true), pause(service, false), list(service),
		hold(service, "pin", "Keep the curator from archiving or merging a skill"),
		hold(service, "unpin", "Let the curator tend a skill again"),
		hold(service, "lock", "Keep the agent from changing a skill"),
		hold(service, "unlock", "Let the agent change a skill again"),
		hold(service, "adopt", "Let the curator tend a skill that the agent did not write"),
		hold(service, "archive", "Move a skill to the archive, where it can be restored"),
		hold(service, "restore", "Bring a skill back from the archive"),
		undo(service), clean(service, false), clean(service, true), changes(service), revert(service))
	return []*cobra.Command{root}
}

// confirmed reports whether the force flag is set or the user answers yes to the question. Otherwise it says that nothing changed
func confirmed(c *cli.Console, force bool, question string) bool {
	if force || c.Confirm(question, false) {
		return true
	}
	c.Say("Nothing changed.")
	return false
}

// kind returns the row kind for a run: Run, Preview or Restore
func kind(run *curatorv1.Run) string {
	switch {
	case run.GetPreview():
		return "Preview"
	case run.GetUndone():
		return "Restore"
	}
	return "Run"
}

// status prints the profile curator state, then its last runs and what each run did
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
		standing = "Off, so it runs only when you start it"
	case state.GetPaused():
		standing = "Paused, so it runs only when you start it, until you resume it"
	}
	last, next := "", "Once you have been away a while"
	if at := state.GetLastRun(); at != nil {
		last = strs.When(at.AsTime())
	}
	if at := state.GetNextRun(); at != nil && state.GetEnabled() && !state.GetPaused() && time.Until(at.AsTime()) > 0 {
		next = strs.Relative(at.AsTime()) + ", once you have been away a while"
	}
	merge := "Off"
	if state.GetConsolidate() {
		merge = "On, so a model merges skills that overlap"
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
		c.Warning("Changes to skills are not recorded, so runs can't be undone. Turn on History in the Skills options.")
	}
	return nil
}

// Lines of what a run did, skill by skill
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
	section("Made", run.GetCreated())
	section("Changed", run.GetChanged())
	return lines
}

func run(service curatorv1connect.CuratorServiceClient) *cobra.Command {
	var preview bool
	command := &cobra.Command{
		Use:   "run",
		Short: "Run skill cleanup now",
		Long: "Runs the curator now and says each step as it happens. When merging is on, a model then merges skills that overlap, which " +
			"takes a while and costs tokens. With --preview, the run only says what it would do and changes nothing. Leaving the command " +
			"does not stop the run, which continues to its end. icebath curator stop stops it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			stream, err := service.Run(cmd.Context(), &curatorv1.RunRequest{Preview: preview})
			if err != nil {
				return err
			}
			defer stream.Close()
			// The console prints each step once, not again each time its elapsed time goes up
			said := ""
			for {
				event, err := stream.Receive()
				if errors.Is(err, io.EOF) {
					return errors.New("icebath stopped answering before the run ended. The run continues there, and icebath curator shows it once it ends.")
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
	command.Flags().BoolVar(&preview, "preview", false, "Say what a run would do, changing nothing")
	return command
}

func stop(service curatorv1connect.CuratorServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the active run",
		Long:  "Stops the active curator run, in this icebath or another, and keeps what it did so far in its run history.",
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
	use, short := "resume", "Let the curator run on its own again"
	if paused {
		use, short = "pause", "Keep the curator from running on its own"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Long:  short + ". A run you start with icebath curator run goes ahead either way.",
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

// Where a skill comes from, in words
func origin(s *curatorv1.Skill) string {
	from := map[string]string{"agent": "The agent", "learn": "/learn", "bundled": "Built in", "hub": "Skills hub",
		"external": "Extra folder"}[s.GetProvenance()]
	return cmp.Or(from, "Your own")
}

func list(service curatorv1connect.CuratorServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "skills",
		Short: "List this profile's skills and curator status",
		Long: "Lists every profile skill with its state, how often and when it was last used, where it comes from and whether the " +
			"curator tends it. The curator tends the skills that the agent wrote and the skills you adopt. It never tends a skill you pin, " +
			"or a skill that a scheduled job, a bundle or every session loads.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			state, err := service.State(cmd.Context(), &curatorv1.StateRequest{})
			if err != nil {
				return err
			}
			if len(state.GetSkills()) == 0 {
				c.Say("The profile has no skills yet.")
				return nil
			}
			var rows [][]string
			for _, s := range state.GetSkills() {
				var marks []string
				for _, mark := range []struct {
					on   bool
					word string
				}{{s.GetPinned(), "Pinned"}, {s.GetLocked(), "Locked"}, {s.GetTended(), "Tended"}, {s.GetNeeded(), "Loaded by name"}} {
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

// hold returns the command for the verb: pin or unpin, lock or unlock, adopt, archive or restore a skill
func hold(service curatorv1connect.CuratorServiceClient, verb, short string) *cobra.Command {
	return &cobra.Command{
		Use:   verb + " <skill>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// The server uses the profile from the window that sent the command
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
		Long: "Undoes every change from the run with the given id, the id that icebath curator lists: archived skills come back and " +
			"merges are undone. Each change is undone through the change log, so History in the Skills options must be on.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			if !confirmed(c, force, "Undo every change from run "+args[0]+"?") {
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
	command.Flags().BoolVarP(&force, "yes", "y", false, "Go ahead without asking first")
	return command
}

// clean returns the prune command, which archives the skills that nobody used for the given days, or with purge the purge command, which
// deletes the skills archived at least that long ago. Both list the matching skills and ask first
func clean(service curatorv1connect.CuratorServiceClient, purge bool) *cobra.Command {
	var days int
	var dry, force bool
	use, short, long := "prune", "Archive the skills nobody used for a while",
		"Archives the skills that the curator tends and nobody used for --days, longest unused first, after it lists them and asks. "+
			"They can be restored. Without --days, prune uses the Archive threshold in the Curator options."
	if purge {
		use, short, long = "purge", "Delete the skills archived long ago, for good",
			"Deletes for good the skills archived at least --days ago, after it lists them and asks. Without --days, purge uses the "+
				"Archive retention in the Curator options."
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
			c.Say(strs.Count(len(found.GetNames()), "skill") + " match: " + strs.And(found.GetNames()) + ".")
			if dry {
				return nil
			}
			question := "Archive " + strs.Count(len(found.GetNames()), "skill") + "? You can restore them."
			if purge {
				question = "Delete " + strs.Count(len(found.GetNames()), "archived skill") + " for good?"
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
	command.Flags().IntVar(&days, "days", 0, "Days that count, from the Curator options when not given")
	command.Flags().BoolVar(&dry, "dry-run", false, "Only list the skills it would take")
	command.Flags().BoolVarP(&force, "yes", "y", false, "Go ahead without asking first")
	return command
}

func changes(service curatorv1connect.CuratorServiceClient) *cobra.Command {
	var limit int
	command := &cobra.Command{
		Use:   "changes [skill]",
		Short: "List the changes made to the skills, newest first",
		Long: "Lists who changed which skill and when, newest first, of one skill when it is named. icebath curator revert takes one back " +
			"by its id.",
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
				c.Say("  The newest " + strconv.Itoa(len(response.GetChanges())) + " are shown. Pass --limit to read older ones.")
			}
			return nil
		},
	}
	command.Flags().IntVar(&limit, "limit", 0, "Most changes to list, 200 when not given")
	return command
}

func revert(service curatorv1connect.CuratorServiceClient) *cobra.Command {
	var force bool
	command := &cobra.Command{
		Use:   "revert <change>",
		Short: "Revert a skill change",
		Long:  "Reverts a change by its id from icebath curator changes. The revert is recorded as a new change, so you can revert it too.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			if !confirmed(c, force, "Take back the change "+args[0]+"?") {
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
	command.Flags().BoolVarP(&force, "yes", "y", false, "Go ahead without asking first")
	return command
}
