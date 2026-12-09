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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// formats lists the export formats in the order the form offers them
var formats = []cards.Choice{
	{Value: export.FormatMD, Label: "Markdown", Meaning: "One readable file per session, with a manifest"},
	{Value: export.FormatJSONL, Label: "JSONL", Meaning: "Every session whole in one file, a backup icebath can bring back"},
	{Value: export.FormatHTML, Label: "HTML", Meaning: "Web page"},
	{Value: export.FormatQMD, Label: "Quarto", Meaning: "Markdown for Quarto, one file per session"},
	{Value: export.FormatTrace, Label: "Trace", Meaning: "Agent trace format for the Hugging Face trace viewer"},
	{Value: export.FormatTrajectory, Label: "Trajectory", Meaning: "The ShareGPT turns training tools read, a line per session"},
}

// previewColumns are the table columns for the sessions that an export would save
var previewColumns = []render.Column{{Title: "Last used"}, {Title: "From"}, {Title: "Title", Flex: 1}}

func (s *storage) saveJobs() []*job {
	return []*job{{title: "Export", about: "Save selected sessions to files, or upload a session to Hugging Face", verb: "choose",
		run: func(*cards.List) tea.Cmd { return s.exportFlow() }}}
}

// exportFlow asks what to export, in which format and where, then writes the export on a job page
func (s *storage) exportFlow() tea.Cmd {
	folder := ""
	if dir := s.stats.GetExports(); dir != "" {
		folder = fsx.Tilde(dir)
	}
	fields := []cards.Field{
		{ID: "format", Label: "Format", Kind: cards.FieldChoice, Value: export.FormatMD, Choices: formats},
		{ID: "session", Label: "Session", Help: "Enter a session title or ID to export just that session."},
	}
	fields = append(fields, conditions("")...)
	fields = append(fields,
		cards.Field{ID: "output", Label: "Output", Path: cards.PathFile, Value: folder,
			Help: "A folder for the files, or a file path for a JSONL export, a web page or a single session."},
		cards.Field{ID: "redact", Label: "Redact", Kind: cards.FieldBool, Value: "true", Help: "Hide API keys, tokens and passwords in the files."},
		cards.Field{ID: "preview", Label: "Preview", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "List matching sessions without exporting them."},
		cards.Field{ID: "prompts", Label: "Prompts", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Save only what you wrote, as Markdown or JSONL."},
		cards.Field{ID: "lineage", Label: "Lineage", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Include earlier sessions in the same conversation when exporting to Markdown, Quarto or trajectory format."},
		cards.Field{ID: "force", Label: "Replace", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Overwrite existing Markdown or Quarto files."},
		cards.Field{ID: "delete", Label: "Delete", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Delete the selected session after verifying its Markdown or Quarto export."},
		cards.Field{ID: "upload", Label: "Upload", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Upload a trace or trajectory to your Hugging Face dataset instead of saving a file. If you leave Session empty, " +
				"the newest matching session is uploaded."},
		cards.Field{ID: "public", Label: "Public", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Make the Hugging Face dataset public. The default is private."})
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
			return s.hub.Fail("Output must be a folder or a file. Leave it empty to use the exports folder.")
		case request.GetUpload() && request.GetFormat() != export.FormatTrace && request.GetFormat() != export.FormatTrajectory:
			return s.hub.Fail("Choose Trace or Trajectory to upload to Hugging Face.")
		case request.GetPrompts() && request.GetFormat() != export.FormatMD && request.GetFormat() != export.FormatJSONL:
			return s.hub.Fail("Choose Markdown or JSONL to export only your messages.")
		case request.GetDeleteAfter() && (!page || request.GetSession() == ""):
			return s.hub.Fail("To delete after export, enter one session title or ID and choose Markdown or Quarto.")
		}
		filter, narrowed, err := s.filtered(values)
		if err != nil {
			return s.hub.Fail(lang.Reason(err))
		}
		// When a filter narrows the export, it also takes pinned and archived sessions in full, so the export contains every session that a
		// cleanup with the same filter would delete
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

// withToken sends the trace or the trajectory with the profile Hugging Face token. When the profile has no token, it asks for a token and
// saves it in the keys file when the user asks
func (s *storage) withToken(f *tui.Flow, request *sessionsv1.SaveRequest) tea.Cmd {
	s.hub.Busy("Looking for your Hugging Face token...")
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
		return f.Ask("At https://huggingface.co/settings/tokens, choose New token, then select Write.",
			[]cards.Field{{ID: "token", Label: "Token", Kind: cards.FieldSecret, Required: true, Help: "The Hugging Face token to upload with."},
				{ID: "keep", Label: "Keep", Kind: cards.FieldBool, Value: "true",
					Help: "Save it as " + export.TokenVariables[0] + " in this profile's keys file."}},
			"Send", func(values map[string]string) tea.Cmd {
				request.Token = strings.TrimSpace(values["token"])
				if values["keep"] != "true" {
					return tea.Batch(f.End(), s.export(request))
				}
				s.hub.Busy("Saving the token...")
				return tui.Call(s.hub, func() (*configv1.PutResponse, error) {
					return s.settings.Put(s.kit.Env.Ctx, &configv1.PutRequest{Key: export.TokenVariables[0], Value: request.GetToken(), Profile: s.profile})
				}, func(*configv1.PutResponse) tea.Cmd {
					s.hub.Quiet()
					return tea.Batch(f.End(), s.export(request))
				})
			})
	})
}

// export runs the export on a job page. It shows each output line when it arrives, and shows the sessions that a preview would save in a
// table
func (s *storage) export(request *sessionsv1.SaveRequest) tea.Cmd {
	title := "Exporting"
	switch {
	case request.GetDryRun():
		title = "Previewing the export"
	case request.GetUpload():
		title = "Sending to Hugging Face"
	}
	return s.kit.Job(s.hub, title, func(out tui.Output) tui.Outcome { return s.save(request, out) }, s.load)
}

// save runs the export against the service and writes what it says to out: each line as the page draws it, and the sessions that a
// preview would save in a table. A line of only escape sequences or control characters has nothing to draw and adds no row
func (s *storage) save(request *sessionsv1.SaveRequest, out tui.Output) tui.Outcome {
	stream, err := s.service.Save(s.kit.Env.Ctx, request)
	if err != nil {
		return tui.Outcome{Err: err}
	}
	defer stream.Close()
	t := s.kit.Env.Theme
	return Through(stream.Receive, func(response *sessionsv1.SaveResponse, outcome *tui.Outcome) {
		line := drawable(response.GetLine())
		switch {
		case response.GetFailed():
			outcome.Err = errors.New(line)
		case len(response.GetMatches()) > 0:
			matches := response.GetMatches()
			out.Line(strs.Count(len(matches), "session")+" would be saved.", tui.ToneStep)
			rows := make([][]string, len(matches))
			for i, m := range matches {
				rows[i] = sessionRow(m, t)
			}
			out.Table(previewColumns, rows)
		case line != "":
			if response.GetTone() == sessionsv1.Tone_TONE_BAD {
				outcome.Problems = true
			}
			out.Line(line, lineTone(response.GetTone()))
		}
	})
}
