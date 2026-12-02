// The curator from the command line: how it stands and what its runs did, a run or a preview of it with each step said as it happens,
// stopping, pausing and resuming it, holds on single skills, putting a run back, cleaning up by hand and the change log of the skills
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
	picked "github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/skills"
	curatorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/curator/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/curator/v1/curatorv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// Runs the status lists, newest first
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
		Short:   "Tidy up the skills the agent wrote",
		Long: "The curator tends the skills the agent wrote: it marks idle ones stale, archives those nobody used and, when you let it, " +
			"merges skills that overlap. It runs on its own while you are away, and keeps each run with what it did, so a run can be put " +
			"back. With no subcommand, curator shows how it stands.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return status(cmd, service) },
	}
	root.AddCommand(&cobra.Command{Use: "status", Short: "Show how the curator stands and what its last runs did", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return status(cmd, service) }},
		run(service), stop(service), pause(service, true), pause(service, false), list(service),
		hold(service, "pin", "Keep the curator from archiving or merging a skill"),
		hold(service, "unpin", "Let the curator tend a skill again"),
		hold(service, "lock", "Keep the agent from changing a skill"),
		hold(service, "unlock", "Let the agent change a skill again"),
		hold(service, "adopt", "Let the curator tend a skill as one of the agent's own"),
		hold(service, "archive", "Move a skill to the archive, where it can be restored"),
		hold(service, "restore", "Bring a skill back from the archive"),
		undo(service), clean(service, false), clean(service, true), changes(service), revert(service))
	return []*cobra.Command{root}
}

// The force flag, or a yes to the question; that nothing changed said otherwise
func confirmed(c *cli.Console, force bool, question string) bool {
	if force || c.Confirm(question, false) {
		return true
	}
	c.Say("Nothing changed.")
	return false
}

// Run or preview, as the kind of a row
func kind(run *curatorv1.Run) string {
	switch {
	case run.GetPreview():
		return "Preview"
	case run.GetUndone():
		return "Put back"
	}
	return "Run"
}

// Prints how the curator of the profile stands, then its last runs with what each did
func status(cmd *cobra.Command, service curatorv1connect.CuratorServiceClient) error {
	c := cli.NewConsole(cmd)
	state, err := service.State(cmd.Context(), &curatorv1.StateRequest{Profile: picked.Picked(cmd.Context())})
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
	last, next := "Never", "Once you have been away a while"
	if at := state.GetLastRun(); at != nil {
		last = render.When(at.AsTime())
	}
	if at := state.GetNextRun(); at != nil && state.GetEnabled() && !state.GetPaused() && time.Until(at.AsTime()) > 0 {
		next = render.Relative(at.AsTime()) + ", once you have been away a while"
	}
	merge := "Off"
	if state.GetConsolidate() {
		merge = "On, a model merges skills that overlap"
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
		c.Say("No runs yet. Start one with icebath curator run, or see what one would do with icebath curator run --preview.")
		return nil
	}
	var rows [][]string
	for _, r := range history[:min(shownRuns, len(history))] {
		rows = append(rows, []string{r.GetId(), render.When(r.GetStarted().AsTime()), kind(r), r.GetSummary()})
	}
	c.Blank()
	c.Table([]string{"Run", "When", "Kind", "What it did"}, rows)
	if hidden := len(history) - shownRuns; hidden > 0 {
		c.Say("  " + strs.Count(hidden, "older run") + " not shown.")
	}
	if !state.GetLogged() {
		c.Blank()
		c.Warning("Changes to skills are not recorded, so runs can't be put back. Turn on History in the options of Skills.")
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
		Short: "Tidy the skills now, whether or not a run is due",
		Long: "Runs the curator now and says each step as it happens. When merging is on, a model then merges skills that overlap, which " +
			"takes a while and costs tokens. With --preview, the run only says what it would do and changes nothing. Leaving the command " +
			"leaves the run going on to its end, and icebath curator stop stops it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			stream, err := service.Run(cmd.Context(), &curatorv1.RunRequest{Profile: picked.Picked(cmd.Context()), Preview: preview})
			if err != nil {
				return err
			}
			defer stream.Close()
			// A step is said once, not again each time the time it has taken goes up
			said := ""
			for {
				event, err := stream.Receive()
				if errors.Is(err, io.EOF) {
					return errors.New("icebath stopped answering before the run ended. The run goes on there, and icebath curator shows it once it ends.")
				}
				if err != nil {
					return err
				}
				switch kind := event.GetKind().(type) {
				case *curatorv1.RunEvent_Status:
					if step := strings.TrimSuffix(strings.Split(kind.Status, ",")[0], "…"); step != said {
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
						c.Say("What the merge pass said:", cli.Dim)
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
		Short: "Stop the run going on now",
		Long:  "Stops the run of the curator going on now, in this icebath or another, keeping what it did so far in its runs.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			response, err := service.Stop(cmd.Context(), &curatorv1.StopRequest{Profile: picked.Picked(cmd.Context())})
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
			response, err := service.Pause(cmd.Context(), &curatorv1.PauseRequest{Profile: picked.Picked(cmd.Context()), Paused: paused})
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
		Short: "List the skills of the profile as the curator sees them",
		Long: "Lists every skill of the profile with its state, how often it was used and when last, where it comes from and whether the " +
			"curator tends it. The curator tends the agent's own skills and those you adopt, never one you pin, nor one a scheduled job, " +
			"a bundle or every session loads.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			state, err := service.State(cmd.Context(), &curatorv1.StateRequest{Profile: picked.Picked(cmd.Context())})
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
				last := "Never"
				if at := s.GetLastActive(); at != nil {
					last = render.When(at.AsTime())
				}
				rows = append(rows, []string{s.GetName(), strs.Capital(cmp.Or(s.GetState(), skills.StateActive)), strs.Number(float64(s.GetUses())),
					last, origin(s), strings.Join(marks, ", ")})
			}
			c.Table([]string{"Skill", "State", "Uses", "Last active", "From", "Marks"}, rows)
			return nil
		},
	}
}

// A command that holds a skill or lets it go, archives or restores it, by the verb
func hold(service curatorv1connect.CuratorServiceClient, verb, short string) *cobra.Command {
	return &cobra.Command{
		Use:   verb + " <skill>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			profile, name := picked.Picked(cmd.Context()), args[0]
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
		Short: "Put back every change a run made",
		Long: "Puts back every change of the run the id names, as icebath curator lists them: skills it archived come back and merges " +
			"are undone. Each is put back through the change log, so History in the options of Skills must be on.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			if !confirmed(c, force, "Put back every change of the run "+args[0]+"?") {
				return cli.Exit(1)
			}
			response, err := service.Undo(cmd.Context(), &curatorv1.UndoRequest{Profile: picked.Picked(cmd.Context()), Id: args[0]})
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

// Archive of the skills nobody used for so many days, or with purge deletion of the skills archived that long ago, after the list of
// what it takes and the question
func clean(service curatorv1connect.CuratorServiceClient, purge bool) *cobra.Command {
	var days int
	var dry, force bool
	use, short, long := "prune", "Archive the skills nobody used for a while",
		"Archives the skills the curator tends that nobody used for --days, longest unused first, after it lists them and asks. They can "+
			"be restored. Without --days, prune takes the days the options of the curator give."
	if purge {
		use, short, long = "purge", "Delete the skills archived long ago, for good",
			"Deletes for good the skills archived at least --days ago, after it lists them and asks. Without --days, purge takes the days "+
				"the options of the curator give."
	}
	command := &cobra.Command{
		Use:   use,
		Short: short,
		Long:  long,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			request := &curatorv1.PruneRequest{Profile: picked.Picked(cmd.Context()), Days: int32(days), DryRun: true}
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
	command.Flags().IntVar(&days, "days", 0, "Days that count, the options of the curator for none")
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
			request := &curatorv1.ChangesRequest{Profile: picked.Picked(cmd.Context()), Limit: int32(limit)}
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
				rows = append(rows, []string{change.GetId(), render.When(change.GetWhen().AsTime()), who, what, change.GetSkill()})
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
		Short: "Take one change to the skills back",
		Long: "Takes back the change the id names, as icebath curator changes lists them. What was there is kept as a change of its own, " +
			"so this can be taken back too.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			if !confirmed(c, force, "Take back the change "+args[0]+"?") {
				return cli.Exit(1)
			}
			response, err := service.Revert(cmd.Context(), &curatorv1.RevertRequest{Profile: picked.Picked(cmd.Context()), Id: args[0]})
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
