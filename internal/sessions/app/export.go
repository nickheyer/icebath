package app

import (
	"errors"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// Formats of an export as the form offers them
var formats = []cards.Choice{
	{Value: export.FormatMD, Label: "Markdown", Meaning: "One readable file per session, with a manifest"},
	{Value: export.FormatJSONL, Label: "JSONL", Meaning: "Every session whole in one file, a backup icebath can bring back"},
	{Value: export.FormatHTML, Label: "HTML", Meaning: "One page to open in a browser"},
	{Value: export.FormatQMD, Label: "Quarto", Meaning: "Markdown for Quarto, one file per session"},
	{Value: export.FormatTrace, Label: "Trace", Meaning: "The Claude Code format of the Hugging Face trace viewer"},
	{Value: export.FormatTrajectory, Label: "Trajectory", Meaning: "The ShareGPT turns training tools read, a line per session"},
}

// Columns of the sessions an export would save
var previewColumns = []render.Column{{Title: "Last used"}, {Title: "From"}, {Title: "Title", Flex: 1}}

func (s *storage) saveJobs() []*job {
	return []*job{{title: "Export", about: "Save the sessions you pick to files, or send one to Hugging Face", verb: "choose",
		run: func(*cards.List) tea.Cmd { return s.exportFlow() }}}
}

// Asks what to export, in which format and where, then writes it on a job page
func (s *storage) exportFlow() tea.Cmd {
	folder := "the exports folder of the profile"
	if dir := s.stats.GetExports(); dir != "" {
		folder = fsx.Tilde(dir)
	}
	fields := []cards.Field{
		{ID: "format", Label: "Format", Kind: cards.FieldChoice, Value: export.FormatMD, Choices: formats},
		{ID: "session", Label: "Session", Help: "One session by its title or id. Leave it empty to export the sessions the conditions below match, " +
			"or every session of the profile when they name nothing."},
	}
	fields = append(fields, conditions("")...)
	fields = append(fields,
		cards.Field{ID: "output", Label: "Output", Path: cards.PathFile, Placeholder: folder,
			Help: "The folder the files go in, or the file a JSONL export, a web page, or one session named is written to."},
		cards.Field{ID: "redact", Label: "Redact", Kind: cards.FieldBool, Value: "true", Help: "Hide API keys, tokens and passwords in the files."},
		cards.Field{ID: "preview", Label: "Preview", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "List the sessions it would save, writing nothing."},
		cards.Field{ID: "prompts", Label: "Prompts", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Save only what you wrote, as Markdown or JSONL."},
		cards.Field{ID: "lineage", Label: "Lineage", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Put the sessions each one continues into its Markdown, Quarto or trajectory file."},
		cards.Field{ID: "force", Label: "Replace", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Write over a Markdown or Quarto file that is there already."},
		cards.Field{ID: "delete", Label: "Delete", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Delete the one session named once its Markdown or Quarto file checks out."},
		cards.Field{ID: "upload", Label: "Upload", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "As a trace or a trajectory, send the session named, else the newest that matches, to your Hugging Face dataset instead " +
				"of a file."},
		cards.Field{ID: "public", Label: "Public", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Make that Hugging Face dataset public. It is private otherwise."})
	f := s.kit.Flow(s.hub, "Export")
	return f.Ask("", fields, "Export", func(values map[string]string) tea.Cmd {
		request := &sessionsv1.SaveRequest{Format: values["format"], Session: strings.TrimSpace(values["session"]), Profile: s.profile,
			Output: s.path(values["output"]), Redact: values["redact"] == "true", Prompts: values["prompts"] == "true",
			Lineage: values["lineage"] == "true", Force: values["force"] == "true", DeleteAfter: values["delete"] == "true",
			Upload: values["upload"] == "true", Public: values["public"] == "true", DryRun: values["preview"] == "true"}
		request.Raw = !request.GetRedact()
		page := request.GetFormat() == export.FormatMD || request.GetFormat() == export.FormatQMD
		switch {
		case strings.TrimSpace(values["output"]) == "-":
			return s.hub.Fail("An export from here goes to a folder or a file. Name one, or leave Output empty for the exports folder.")
		case request.GetUpload() && request.GetFormat() != export.FormatTrace && request.GetFormat() != export.FormatTrajectory:
			return s.hub.Fail("Only a trace or a trajectory goes to Hugging Face. Pick Trace or Trajectory as the format.")
		case request.GetPrompts() && request.GetFormat() != export.FormatMD && request.GetFormat() != export.FormatJSONL:
			return s.hub.Fail("Only Markdown and JSONL can hold just your messages.")
		case request.GetDeleteAfter() && (!page || request.GetSession() == ""):
			return s.hub.Fail("Delete works with one session named and saved as Markdown or Quarto.")
		}
		filter, narrowed, err := s.filtered(values)
		if err != nil {
			return s.hub.Fail(err.Error())
		}
		// Sessions a filter picks are backed up whole, pinned and archived ones too, so the export holds what a cleanup of them would take
		if narrowed || filter.ActiveBefore != nil {
			filter.IncludeArchived, filter.IncludePinned = true, true
			request.Filter = filter
		}
		if !request.GetUpload() || request.GetDryRun() {
			return tea.Batch(f.End(), s.export(request))
		}
		return s.withToken(f, request)
	})
}

// Sends the trace or the trajectory with the Hugging Face token of the profile, asking for one, and keeping it in the keys file when asked, when it has none
func (s *storage) withToken(f *tui.Flow, request *sessionsv1.SaveRequest) tea.Cmd {
	s.hub.Busy("Looking for your Hugging Face token…")
	return tui.Call(s.hub, func() (bool, error) {
		for _, name := range export.TokenVariables {
			response, err := s.settings.Value(s.kit.Env.Ctx, &configv1.ValueRequest{Key: name, Profile: s.profile})
			if err != nil {
				return false, err
			}
			if response.GetFound() {
				return true, nil
			}
		}
		return false, nil
	}, func(found bool) tea.Cmd {
		s.hub.Quiet()
		if found {
			return tea.Batch(f.End(), s.export(request))
		}
		return f.Ask("Make a token that may write at https://huggingface.co/settings/tokens: choose New token, then the type Write.",
			[]cards.Field{{ID: "token", Label: "Token", Kind: cards.FieldSecret, Required: true, Help: "The Hugging Face token to upload with."},
				{ID: "keep", Label: "Keep", Kind: cards.FieldBool, Value: "true",
					Help: "Save it as " + export.TokenVariables[0] + " in the keys file of this profile."}},
			"Send", func(values map[string]string) tea.Cmd {
				request.Token = strings.TrimSpace(values["token"])
				if values["keep"] != "true" {
					return tea.Batch(f.End(), s.export(request))
				}
				s.hub.Busy("Keeping the token…")
				return tui.Call(s.hub, func() (*configv1.PutResponse, error) {
					return s.settings.Put(s.kit.Env.Ctx, &configv1.PutRequest{Key: export.TokenVariables[0], Value: request.GetToken(), Profile: s.profile})
				}, func(*configv1.PutResponse) tea.Cmd {
					s.hub.Quiet()
					return tea.Batch(f.End(), s.export(request))
				})
			})
	})
}

// Writes the export on a job page, its lines as they come and the sessions a preview would save as a table
func (s *storage) export(request *sessionsv1.SaveRequest) tea.Cmd {
	title := "Exporting"
	switch {
	case request.GetDryRun():
		title = "Previewing the export"
	case request.GetUpload():
		title = "Sending to Hugging Face"
	}
	t := s.kit.Env.Theme
	return s.kit.Job(s.hub, title, func(out tui.Output) tui.Outcome {
		stream, err := s.service.Save(s.kit.Env.Ctx, request)
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		return Through(stream.Receive, func(response *sessionsv1.SaveResponse, outcome *tui.Outcome) {
			switch {
			case response.GetFailed():
				outcome.Err = errors.New(response.GetLine())
			case len(response.GetMatches()) > 0:
				matches := response.GetMatches()
				out.Line(strs.Count(len(matches), "session")+" would be saved.", tui.ToneStep)
				rows := make([][]string, len(matches))
				for i, m := range matches {
					rows[i] = sessionRow(m, t)
				}
				out.Table(previewColumns, rows)
			case response.GetLine() != "":
				if response.GetTone() == sessionsv1.Tone_TONE_BAD {
					outcome.Problems = true
				}
				out.Line(response.GetLine(), lineTone(response.GetTone()))
			}
		})
	}, s.load)
}
