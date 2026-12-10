package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	promptv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/prompt/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/prompt/v1/promptv1connect"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct{}

func Register(host *cli.CLI) {
	host.Register(commands{})
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := promptv1connect.NewPromptServiceClient(conn)
	var platform string
	var sizeJSON bool
	size := &cobra.Command{
		Use:     "prompt-size",
		GroupID: cli.GroupSessions,
		Short:   "Show system prompt and tool definition sizes",
		Long: "Shows, part by part, how many bytes the system prompt and the tool descriptions take for a session started in this folder. " +
			"Use prompt-size to see what fills the model's context window before you send anything.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			directory, err := os.Getwd()
			if err != nil {
				fmt.Fprintln(out, "✗ The size of the system prompt could not be worked out. The current folder can't be read.")
				return cli.Exit(1)
			}
			response, err := service.Size(cmd.Context(), &promptv1.SizeRequest{Directory: directory, Platform: platform})
			if err != nil {
				fmt.Fprintln(out, "✗ The size of the system prompt could not be worked out. "+strs.Full(rpcerr.Reason(cmd.Context(), err)))
				return cli.Exit(1)
			}
			if sizeJSON {
				return breakdownJSON(out, response)
			}
			_, err = fmt.Fprintln(out, breakdown(response))
			return err
		},
	}
	size.Flags().StringVar(&platform, "platform", "tui", "Where the session runs: tui for this app, cli, cron and so on")
	size.Flags().BoolVar(&sizeJSON, "json", false, "Print the breakdown as JSON")
	return []*cobra.Command{size}
}

// Size in words, right aligned in ten columns
func sized10(n int64) string {
	return fmt.Sprintf("%10s", strs.Size(float64(n)))
}

func breakdown(size *promptv1.SizeResponse) string {
	model := cmp.Or(size.GetModel(), "no model set")
	lines := []string{
		"System prompt for a session in this folder, shown in " + strings.ToLower(prompt.SurfaceTitle(size.GetPlatform())) + ", with " + model, "",
		"  Whole prompt   " + sized10(size.GetBytes()) + ", " + strs.Counted(float64(size.GetChars()), "characters"),
	}
	if sections := size.GetSections(); len(sections) > 0 {
		lines = append(lines, "", "  Parts")
		for _, section := range sections {
			lines = append(lines, "    "+fmt.Sprintf("%-40s", section.GetName())+sized10(section.GetBytes()))
		}
	}
	lines = append(lines, "", "  Changes")
	for _, part := range size.GetTiers() {
		name := part.GetName()
		if tier, ok := prompt.TierNamed(name); ok {
			name = tier.Changes() + ": " + tier.Holds()
		}
		lines = append(lines, "    "+fmt.Sprintf("%-40s", name)+sized10(part.GetBytes()))
	}
	lines = append(lines, "", "  Tool descriptions "+sized10(size.GetToolBytes())+", "+strs.Count(int(size.GetTools()), "tool"))
	if toolsets := size.GetToolsets(); len(toolsets) > 0 {
		lines = append(lines, "", "  Tools")
		for _, toolset := range toolsets {
			lines = append(lines, "    "+fmt.Sprintf("%-28s", toolset.GetName())+fmt.Sprintf("%10s", strs.Count(int(toolset.GetTools()), "tool"))+"  "+
				sized10(toolset.GetBytes()))
		}
	}
	if files := prompt.SourceLines(contextSources(size)); len(files) > 0 {
		lines = append(lines, "", "  "+files[0])
		for _, line := range files[1:] {
			lines = append(lines, "    "+line)
		}
	}
	return strings.Join(lines, "\n")
}

func contextSources(size *promptv1.SizeResponse) []prompt.Source {
	var sources []prompt.Source
	for _, file := range size.GetContextFiles() {
		sources = append(sources, prompt.Source{Label: file.GetLabel(), Path: file.GetPath(), Chars: int(file.GetChars()),
			Tokens: int(file.GetTokens()), Status: prompt.SourceStatus(file.GetStatus())})
	}
	return sources
}

type sized struct {
	Chars int64 `json:"chars"`
	Bytes int64 `json:"bytes"`
}

type block struct {
	Name  string `json:"name"`
	Tier  string `json:"tier"`
	Chars int64  `json:"chars"`
	Bytes int64  `json:"bytes"`
}

type toolset struct {
	Toolset   string `json:"toolset"`
	ToolCount int64  `json:"tool_count"`
	JSONBytes int64  `json:"json_bytes"`
}

type contextFile struct {
	Label     string `json:"label"`
	Path      string `json:"path"`
	Chars     int64  `json:"chars"`
	EstTokens int64  `json:"est_tokens"`
	Loaded    bool   `json:"loaded"`
	Status    string `json:"status"`
}

func breakdownJSON(out io.Writer, size *promptv1.SizeResponse) error {
	document := struct {
		Platform     string  `json:"platform"`
		Model        string  `json:"model"`
		SystemPrompt sized   `json:"system_prompt"`
		Blocks       []block `json:"blocks"`
		Tools        struct {
			Count     int64 `json:"count"`
			JSONBytes int64 `json:"json_bytes"`
		} `json:"tools"`
		Sections          [][]any       `json:"sections"`
		ToolsetsBreakdown []toolset     `json:"toolsets_breakdown"`
		ContextFiles      []contextFile `json:"context_files"`
	}{
		Platform:          size.GetPlatform(),
		Model:             size.GetModel(),
		SystemPrompt:      sized{size.GetChars(), size.GetBytes()},
		Blocks:            []block{},
		Sections:          [][]any{},
		ToolsetsBreakdown: []toolset{},
		ContextFiles:      []contextFile{},
	}
	document.Tools.Count, document.Tools.JSONBytes = size.GetTools(), size.GetToolBytes()
	for _, section := range size.GetSections() {
		document.Blocks = append(document.Blocks, block{section.GetName(), section.GetTier(), section.GetChars(), section.GetBytes()})
	}
	for _, tier := range size.GetTiers() {
		document.Sections = append(document.Sections, []any{tier.GetName(), tier.GetChars(), tier.GetBytes()})
	}
	for _, set := range size.GetToolsets() {
		document.ToolsetsBreakdown = append(document.ToolsetsBreakdown, toolset{set.GetName(), set.GetTools(), set.GetBytes()})
	}
	for _, file := range size.GetContextFiles() {
		document.ContextFiles = append(document.ContextFiles,
			contextFile{file.GetLabel(), file.GetPath(), file.GetChars(), file.GetTokens(), file.GetLoaded(), file.GetStatus()})
	}
	text, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(text))
	return err
}
