package cli

import (
	"cmp"
	"slices"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	checkpointsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/checkpoints/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/checkpoints/v1/checkpointsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct{}

func Register(registry *cli.Registry) {
	registry.Register(commands{})
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := checkpointsv1connect.NewCheckpointServiceClient(conn)
	limit := 20
	root := &cobra.Command{
		Use:     "checkpoints",
		GroupID: cli.GroupSafety,
		Short:   "View and clean up checkpoint storage",
		Long: "Before the agent edits files, icebath saves a folder checkpoint that /rollback can restore. Checkpoints for all " +
			"projects share one store. Use these commands to inspect disk usage and delete old checkpoints. With no subcommand, " +
			"checkpoints shows status.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return status(cmd, service, limit) },
	}
	root.Flags().IntVar(&limit, "limit", 20, "Largest number of projects to list")
	for _, name := range []string{"status", "list"} {
		limit := 20
		long := "Shows checkpoint store size followed by each project's checkpoint count and last modified time. " +
			"Projects with missing folders are marked Orphan."
		if name == "list" {
			long = "Alias for status. " + long
		}
		command := &cobra.Command{Use: name, Short: "Show checkpoint storage by project", Long: long, Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error { return status(cmd, service, limit) }}
		command.Flags().IntVar(&limit, "limit", 20, "Largest number of projects to list")
		root.AddCommand(command)
	}
	root.AddCommand(prune(service), clearAll(service), clearLegacy(service))
	return []*cobra.Command{root}
}

// folder returns the project's working directory or "Unknown folder" when empty.
func folder(project *checkpointsv1.Project) string {
	return cmp.Or(project.GetWorkdir(), "Unknown folder")
}

// status prints store sizes, project checkpoint counts, and legacy archives.
func status(cmd *cobra.Command, service checkpointsv1connect.CheckpointServiceClient, limit int) error {
	c := cli.NewConsole(cmd)
	info, err := service.Status(cmd.Context(), &checkpointsv1.StatusRequest{})
	if err != nil {
		return err
	}
	c.Pairs("Checkpoints", [][2]string{
		{"Folder", info.GetBase()},
		{"Size", strs.Bytes(info.GetTotalBytes())},
		{"Store", strs.Bytes(info.GetStoreBytes())},
		{"Archives", strs.Bytes(info.GetLegacyBytes())},
		{"Projects", strs.Number(float64(len(info.GetProjects())))},
	})
	projects := slices.Clone(info.GetProjects())
	slices.SortStableFunc(projects, func(a, b *checkpointsv1.Project) int { return b.GetTouched().AsTime().Compare(a.GetTouched().AsTime()) })
	if len(projects) == 0 {
		c.Blank()
		c.Say("No projects have checkpoints yet. A checkpoint is saved before the agent edits files in a project.")
	} else {
		if limit <= 0 {
			limit = 20
		}
		var rows [][]string
		for _, project := range projects[:min(limit, len(projects))] {
			workdir := folder(project)
			if utf8.RuneCountInString(workdir) > 60 {
				workdir = "..." + strs.Tail(workdir, 57)
			}
			state := "Orphan"
			if project.GetExists() {
				state = "Present"
			}
			touched := time.Time{}
			if project.GetTouched() != nil {
				touched = project.GetTouched().AsTime()
			}
			rows = append(rows, []string{workdir, strs.Number(float64(project.GetCommits())), strs.When(touched), state})
		}
		c.Blank()
		c.Table([]string{"Folder", "Checkpoints", "Saved", "State"}, rows)
		if hidden := len(projects) - limit; hidden > 0 {
			c.Say("  " + strs.Count(hidden, "more project") + " not shown. Pass --limit to show more.")
		}
	}
	if archives := slices.Clone(info.GetArchives()); len(archives) > 0 {
		slices.SortStableFunc(archives, func(a, b *checkpointsv1.Archive) int {
			return b.GetModified().AsTime().Compare(a.GetModified().AsTime())
		})
		c.Blank()
		c.Say(strs.Count(len(archives), "archive") + " remaining from the old checkpoint directory:")
		printArchives(c, archives)
		c.Blank()
		c.Say("Delete them in /checkpoints.")
	}
	if notice := info.GetFootprint(); notice != "" {
		c.Blank()
		c.Say(notice)
	}
	return nil
}

func printArchives(c *cli.Console, archives []*checkpointsv1.Archive) {
	var rows [][]string
	for _, archive := range archives {
		rows = append(rows, []string{archive.GetName(), strs.Bytes(archive.GetBytes())})
	}
	c.Table([]string{"Archive", "Size"}, rows)
}

// confirmed checks force or prompts for confirmation, printing a cancellation message if declined.
func confirmed(cmd *cobra.Command, force bool, question string) bool {
	c := cli.NewConsole(cmd)
	if force || c.Confirm(question, false) {
		return true
	}
	c.Say("Nothing was deleted.")
	return false
}

func prune(service checkpointsv1connect.CheckpointServiceClient) *cobra.Command {
	var retention, megabytes int
	var keepOrphans, force bool
	command := &cobra.Command{
		Use:   "prune",
		Short: "Delete old checkpoints to free space",
		Long: "Deletes checkpoints for projects with missing folders and projects unchanged for --retention-days, then removes " +
			"the oldest checkpoints until the store fits within --max-size-mb. Prompts before deleting projects with missing " +
			"folders in case a drive or network share is disconnected.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			request := &checkpointsv1.PruneRequest{RetentionDays: int32(retention), MaxSizeMb: int32(megabytes), Orphans: !keepOrphans}
			if request.Orphans && !force {
				info, err := service.Status(cmd.Context(), &checkpointsv1.StatusRequest{})
				if err != nil {
					return err
				}
				var orphans []*checkpointsv1.Project
				for _, project := range info.GetProjects() {
					if !project.GetExists() {
						orphans = append(orphans, project)
					}
				}
				if len(orphans) > 0 {
					c.Say(strs.Count(len(orphans), "project") + " with checkpoints have a missing folder:")
					c.Blank()
					var rows [][]string
					for _, project := range orphans {
						rows = append(rows, []string{folder(project), strs.Number(float64(project.GetCommits()))})
					}
					c.Table([]string{"Folder", "Checkpoints"}, rows)
					c.Blank()
					c.Say("A folder appears missing if its project was deleted or if its drive, network share, or VPN is disconnected.")
					c.Say("Pass --keep-orphans to delete only checkpoints that are too old.")
					if !c.Confirm("Delete the checkpoints for these projects? They cannot be recovered.", false) {
						c.Say("Nothing was deleted.")
						return cli.Exit(1)
					}
				}
				request.AllowListed = true
				for _, project := range orphans {
					request.Allow = append(request.Allow, project.GetHash())
				}
			}
			orphans := "Keep their checkpoints"
			if request.Orphans {
				orphans = "Delete their checkpoints"
			}
			var pairs [][2]string
			if retention > 0 {
				pairs = append(pairs, [2]string{"Unchanged", strs.Span(time.Duration(retention) * 24 * time.Hour)})
			}
			pairs = append(pairs, [2]string{"Gone", orphans})
			if megabytes > 0 {
				pairs = append(pairs, [2]string{"Limit", strs.Size(float64(megabytes) * 1024 * 1024)})
			}
			c.Pairs("Deleting old checkpoints", pairs)
			result, err := service.Prune(cmd.Context(), request)
			if err != nil {
				return err
			}
			c.Pairs("Done", [][2]string{
				{"Checked", strs.Number(float64(result.GetScanned()))},
				{"Gone", strs.Number(float64(result.GetOrphans()))},
				{"Old", strs.Number(float64(result.GetStale()))},
				{"Failed", strs.Number(float64(result.GetErrors()))},
				{"Freed", strs.Bytes(result.GetFreed())},
			})
			if result.GetErrors() > 0 {
				c.Warning("Some checkpoints could not be deleted. Check the icebath log for details.")
			}
			return nil
		},
	}
	command.Flags().IntVar(&retention, "retention-days", 7, "Days a project may go unchanged before its checkpoints are deleted")
	command.Flags().IntVar(&megabytes, "max-size-mb", 500, "Most space in MB the store may take once pruned")
	command.Flags().BoolVar(&keepOrphans, "keep-orphans", false, "Keep the checkpoints for projects with a missing folder")
	command.Flags().BoolVarP(&force, "force", "f", false, "Go ahead without asking first")
	return command
}

func clearAll(service checkpointsv1connect.CheckpointServiceClient) *cobra.Command {
	var force bool
	command := &cobra.Command{
		Use:   "clear",
		Short: "Delete every checkpoint",
		Long: "Deletes the entire checkpoint store so /rollback cannot restore earlier checkpoints. Prompts for confirmation unless " +
			"--force is passed.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			info, err := service.Status(cmd.Context(), &checkpointsv1.StatusRequest{})
			if err != nil {
				return err
			}
			if !info.GetExists() {
				c.Say("There are no checkpoints to delete.")
				return nil
			}
			c.Pairs("Every checkpoint", [][2]string{
				{"Folder", info.GetBase()},
				{"Size", strs.Bytes(info.GetTotalBytes())},
				{"Projects", strs.Number(float64(len(info.GetProjects())))},
				{"Archives", strs.Number(float64(len(info.GetArchives())))},
			})
			if !confirmed(cmd, force, "Delete every checkpoint for every folder? /rollback can't restore anything saved before this.") {
				return cli.Exit(1)
			}
			result, err := service.Clear(cmd.Context(), &checkpointsv1.ClearRequest{})
			if err != nil {
				c.Failure(rpcerr.Reason(cmd.Context(), err))
				return cli.Exit(2)
			}
			c.Success("Deleted every checkpoint and freed " + strs.Bytes(result.GetFreed()) + ".")
			return nil
		},
	}
	command.Flags().BoolVarP(&force, "force", "f", false, "Go ahead without asking first")
	return command
}

func clearLegacy(service checkpointsv1connect.CheckpointServiceClient) *cobra.Command {
	var force bool
	command := &cobra.Command{
		Use:   "clear-legacy",
		Short: "Delete legacy checkpoint archives",
		Long: "Deletes only legacy archives from the old per-project checkpoint format. " +
			"Prompts for confirmation unless --force is passed.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			info, err := service.Status(cmd.Context(), &checkpointsv1.StatusRequest{})
			if err != nil {
				return err
			}
			archives := info.GetArchives()
			if len(archives) == 0 {
				c.Say("No legacy archives remain from the old checkpoint folder.")
				return nil
			}
			var total int64
			for _, archive := range archives {
				total += archive.GetBytes()
			}
			c.Say(strs.Count(len(archives), "archive") + " from the old checkpoint folder use " + strs.Bytes(total) + ":")
			printArchives(c, archives)
			c.Blank()
			c.Say("These contain the old per-project checkpoints from before all checkpoints moved into one store.")
			c.Say("Delete them once you are sure you do not need their contents.")
			if !confirmed(cmd, force, "Delete these archives? This cannot be undone.") {
				return cli.Exit(1)
			}
			result, err := service.ClearLegacy(cmd.Context(), &checkpointsv1.ClearLegacyRequest{})
			if err != nil {
				return err
			}
			c.Success("Deleted " + strs.Count(int(result.GetDeleted()), "archive") + " and freed " + strs.Bytes(result.GetFreed()) + ".")
			if result.GetErrors() > 0 {
				c.Failure("Could not delete " + strs.Count(int(result.GetErrors()), "archive") + ". Check the icebath log for details.")
				return cli.Exit(2)
			}
			return nil
		},
	}
	command.Flags().BoolVarP(&force, "force", "f", false, "Go ahead without asking first")
	return command
}
