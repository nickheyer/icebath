package app

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// contentOpen is the row threshold above which result content starts collapsed unless it contains an image.
const contentOpen = 12

// Content formats an unrecognized tool result (such as from an MCP server or extension) using MCP content blocks and structured content.
func Content(result *mcp.CallToolResult, width int, look theme.Theme) *Shown {
	c := &contents{width: width, look: look, shown: &Shown{}, tally: map[string]int{}}
	for _, block := range result.Content {
		if block != nil {
			c.block(block)
		}
	}
	if value := result.StructuredContent; value != nil {
		c.count(value)
		c.add(Outline(value, width, look)...)
	}
	shown := c.shown
	switch {
	case result.IsError:
		lines := append(Text(c.said), c.others...)
		if len(lines) == 0 {
			lines = []string{"Failed with no error message."}
		}
		shown.Head, shown.Rows, shown.Pictures = render.Bad(strs.Full(lines[0]), look), nil, nil
		for _, line := range lines[1:] {
			shown.Rows = append(shown.Rows, render.Dim(line, look))
		}
	case len(shown.Rows) == 0 && len(shown.Pictures) == 0:
		shown.Head = render.Dim("No output", look)
	case len(shown.Rows) == 1 && len(shown.Pictures) == 0:
		shown.Head, shown.Rows = shown.Rows[0], nil
	default:
		var counts []string
		for _, noun := range c.nouns {
			counts = append(counts, strs.Count(c.tally[noun], noun))
		}
		shown.Head = render.Dim(strings.Join(counts, " · "), look)
	}
	shown.Open = len(shown.Pictures) > 0 || len(shown.Rows) <= contentOpen
	return shown
}

// contents accumulates rows, images, and item counts while formatting MCP result blocks.
type contents struct {
	width int
	look  theme.Theme
	shown *Shown
	// tally counts returned items by noun for the header summary (nouns preserves first-seen order).
	tally map[string]int
	nouns []string
	// said collects text from error results, and others collects non-text block summaries.
	said   string
	others []string
}

func (c *contents) add(rows ...string) {
	c.shown.Rows = append(c.shown.Rows, rows...)
}

// picture appends a non-nil image at the current row position.
func (c *contents) picture(picture *Picture) {
	if picture != nil {
		c.shown.Pictures = append(c.shown.Pictures, picture)
	}
}

// tallied increments the header count for noun by n.
func (c *contents) tallied(noun string, n int) {
	if n <= 0 {
		return
	}
	if !slices.Contains(c.nouns, noun) {
		c.nouns = append(c.nouns, noun)
	}
	c.tally[noun] += n
}

// count records a structured value's field, item, or value count for the header.
func (c *contents) count(value any) {
	switch v := value.(type) {
	case map[string]any:
		c.tallied("field", len(v))
	case []any:
		c.tallied("item", len(v))
	default:
		c.tallied("value", 1)
	}
}

func (c *contents) block(block *mcp.ContentBlock) {
	look := c.look
	switch block.Type {
	case "image":
		file := strings.TrimPrefix(block.URI, "file://")
		c.picture(EncodedPicture(block.Data, file, len(c.shown.Rows)))
		c.add(render.Dim(media("Image", block.MimeType, block.Size, file), look))
		c.tallied("image", 1)
	case "audio":
		row := media("Recording", block.MimeType, block.Size, strings.TrimPrefix(block.URI, "file://"))
		c.add(render.Dim(row, look))
		c.tallied("recording", 1)
		c.others = append(c.others, row)
	case "resource_link":
		name, uri := render.CleanLine(block.Name), render.CleanLine(block.URI)
		row := "Link · " + strs.Filled(name, uri)
		if name != "" && uri != "" {
			row += " · " + uri
		}
		c.add(render.Dim(row, look))
		if about := render.CleanLine(block.Description); about != "" {
			c.add(render.Nested(1, about))
		}
		c.tallied("link", 1)
		c.others = append(c.others, row)
	case "resource":
		res := block.Resource
		if res == nil {
			return
		}
		c.add(render.Dim(media("Resource", res.MimeType, block.Size, res.URI), look))
		c.tallied("resource", 1)
		if res.Text != nil {
			c.text(*res.Text, false)
		}
		if res.Blob != nil && strings.HasPrefix(mcp.BaseMime(res.MimeType), "image/") {
			c.picture(EncodedPicture(*res.Blob, strings.TrimPrefix(res.URI, "file://"), len(c.shown.Rows)))
		}
	default:
		c.text(block.Text, true)
	}
}

// text formats a text block into an outline when it contains JSON, or plain lines otherwise.
func (c *contents) text(text string, counted bool) {
	if strings.TrimSpace(text) == "" {
		return
	}
	if counted {
		c.said = strings.TrimSpace(c.said + "\n" + text)
	}
	if structured(text) {
		var value any
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		if decoder.Decode(&value) == nil {
			c.add(Outline(value, c.width, c.look)...)
			if counted {
				c.count(value)
			}
			return
		}
	}
	rows := Text(text)
	c.add(rows...)
	if counted {
		c.tallied("line", len(rows))
	}
}

// media formats a summary row for an image, audio, or resource block.
func media(kind, mime string, size *int64, where string) string {
	parts := []string{kind}
	if _, format, ok := strings.Cut(mcp.BaseMime(mime), "/"); ok {
		if format = render.CleanLine(format); format != "" {
			parts = append(parts, strings.ToUpper(format))
		}
	}
	if size != nil && *size > 0 {
		parts = append(parts, strs.Bytes(*size))
	}
	if where = render.CleanLine(where); where != "" {
		parts = append(parts, where)
	}
	return strings.Join(parts, " · ")
}
