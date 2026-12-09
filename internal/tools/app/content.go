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

// contentOpen is the row limit for result content that shows unfolded. Longer content starts folded unless it has a picture
const contentOpen = 12

// Content lays out a tool result when icebath does not know the tool shape, for example a result from an MCP server tool or an extension
// tool. It follows the MCP content types: a JSON text shows as an outline and any other text as lines, each image shows at its place in the
// rows, audio and resources show their kind, format, size and location, and the structured content shows as an outline. A head above the
// rows counts what came back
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
			lines = []string{"It failed without saying why."}
		}
		shown.Head, shown.Rows, shown.Pictures = render.Bad(strs.Full(lines[0]), look), nil, nil
		for _, line := range lines[1:] {
			shown.Rows = append(shown.Rows, render.Dim(line, look))
		}
	case len(shown.Rows) == 0 && len(shown.Pictures) == 0:
		shown.Head = render.Dim("Nothing came back", look)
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

// contents collects the rows, pictures and head counts for result content while Content reads its blocks
type contents struct {
	width int
	look  theme.Theme
	shown *Shown
	// tally counts the things in the blocks by the noun that the head uses for them, and nouns lists those nouns in the order they first
	// appear
	tally map[string]int
	nouns []string
	// said is the text in an error result, and others has the rows for the other things in it
	said   string
	others []string
}

func (c *contents) add(rows ...string) {
	c.shown.Rows = append(c.shown.Rows, rows...)
}

// picture adds a picture at the current row position. A nil picture adds nothing
func (c *contents) picture(picture *Picture) {
	if picture != nil {
		c.shown.Pictures = append(c.shown.Pictures, picture)
	}
}

// tallied adds n to the head count for noun
func (c *contents) tallied(noun string, n int) {
	if n <= 0 {
		return
	}
	if !slices.Contains(c.nouns, noun) {
		c.nouns = append(c.nouns, noun)
	}
	c.tally[noun] += n
}

// Counts a structured value in the head: an object by its fields, a list by its items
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
		row := "Link · " + strs.Filled(block.Name, block.URI)
		if block.Name != "" && block.URI != "" {
			row += " · " + block.URI
		}
		c.add(render.Dim(row, look))
		if about := strs.Line(block.Description); about != "" {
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

// text adds the rows for a text, or an outline when the text is JSON. A text from its own content block also counts in the head and in
// the error text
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

// Row naming a piece of media: what it is, its format, its size and where it is
func media(kind, mime string, size *int64, where string) string {
	parts := []string{kind}
	if _, format, ok := strings.Cut(mcp.BaseMime(mime), "/"); ok && format != "" {
		parts = append(parts, strings.ToUpper(format))
	}
	if size != nil && *size > 0 {
		parts = append(parts, strs.Bytes(*size))
	}
	if where != "" {
		parts = append(parts, where)
	}
	return strings.Join(parts, " · ")
}
