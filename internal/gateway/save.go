package gateway

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// saveFormat returns the export format that word names when typed after /save, and whether /save accepts the word.
func saveFormat(word string) (string, bool) {
	switch word {
	case "json", "jsonl":
		return export.FormatJSONL, true
	case "md", "markdown":
		return export.FormatMD, true
	case "qmd":
		return export.FormatQMD, true
	case "html":
		return export.FormatHTML, true
	}
	return "", false
}

// saveUsage explains /save.
const saveUsage = "Send /save <format> [filename] [redact] to get this session as a file here. Formats: json (the full session as " +
	"JSON lines), md (a readable Markdown transcript), qmd (Markdown with Quarto front matter), and html (a standalone page to share). " +
	"Add redact to mask API keys, tokens, and passwords."

// Save runs /save <format> [filename] [redact] from session: it exports the chat's session and posts the export into the chat as a
// file, or writes it to the profile's exports folder for a session no chat is linked to. A given file name is reduced to its last path
// element, so it only names the file.
func (g *Gateway) Save(ctx context.Context, cfg *config.Config, session, argument string) (string, error) {
	link, r, ok := g.chatting(cfg.Profile(), session)
	words := strings.Fields(argument)
	redact := len(words) > 0 && strings.EqualFold(strings.TrimLeft(words[len(words)-1], "-"), "redact")
	if redact {
		words = words[:len(words)-1]
	}
	if len(words) == 0 {
		return saveUsage, nil
	}
	format, known := saveFormat(strings.ToLower(words[0]))
	if !known {
		return "", fmt.Errorf("Unknown format %q. Choose json, md, qmd, or html.", words[0])
	}
	// A session no chat is linked to (a local window or a client session) gets its export in the profile's exports folder instead.
	id, profile, settings := session, cfg.Profile(), cfg
	if ok {
		r.mu.Lock()
		id = r.Session
		r.mu.Unlock()
		profile, settings = link.Profile(), link.Config
	}
	store, err := g.store(settings)
	if err != nil {
		return "", err
	}
	if limit := int64(settings.GetInt(sessionsconfig.MaxExportMessages)); limit > 0 {
		if _, err := store.ExportSafe(ctx, id, limit); err != nil {
			return "", err
		}
	}
	lineage := format == export.FormatMD || format == export.FormatQMD
	transcripts, err := store.Export(ctx, &sessionsv1.ExportRequest{Lineage: lineage, Filter: &sessionsv1.Filter{Profile: profile,
		Ids: []string{id}, IncludeArchived: true, IncludeHidden: true, IncludeChildren: true, IncludeEmpty: true}})
	if err != nil {
		return "", err
	}
	empty := len(transcripts) == 0
	for _, t := range transcripts {
		empty = empty && len(t.GetMessages()) == 0
	}
	if empty {
		return "This session has no messages to save yet.", nil
	}
	if redact {
		transcripts = export.Redact(transcripts)
	}
	var data []byte
	switch format {
	case export.FormatMD, export.FormatQMD:
		data, _ = export.Memory(transcripts, format, time.Now())
	case export.FormatHTML:
		for _, t := range transcripts {
			t.Messages = export.Kept(t.GetMessages())
		}
		data, err = export.HTML(transcripts)
	default:
		data, err = export.JSONL(transcripts)
	}
	if err != nil {
		return "", fmt.Errorf("Could not render the session as %s. %w", format, err)
	}
	name := export.DefaultName(id, format)
	if len(words) > 1 {
		if given := filepath.Base(filepath.Clean(strings.ReplaceAll(words[1], "\\", "/"))); given != "." && given != "/" && given != ".." {
			name = given
		}
	}
	if !ok {
		folder := export.Exports(settings.ProfileDir(profile))
		if err := os.MkdirAll(folder, 0o700); err != nil {
			return "", err
		}
		path := filepath.Join(folder, name)
		if err := fsx.Write(path, data, 0o600); err != nil {
			return "", err
		}
		return "Saved the session to " + path + ".", nil
	}
	// The file is staged in the link's own folder, which outgoing file guards let it send from, and removed once posted.
	if err := os.MkdirAll(link.Folder(), 0o700); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(link.Folder(), "save-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	caption := "Session export: " + name
	if redact {
		caption += " (secrets masked)"
	}
	if _, _, err := g.posts(ctx, link, r.chat(), caption+"\nMEDIA:"+tagged(path), sending{}); err != nil {
		return "", fmt.Errorf("Could not post the export here. %w", err)
	}
	return "Saved " + name + " to this chat.", nil
}
