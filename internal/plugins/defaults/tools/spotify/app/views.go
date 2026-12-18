package app

import (
	"encoding/json"
	"strings"
	"sync"

	spotifytools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Maximum rows shown expanded in a result list; longer lists start collapsed
const openRows = 12

type views struct{}

// Registers custom transcript views for Spotify tool calls
func (views) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: spotifytools.Playback, Line: line, Result: playback},
		{Tool: spotifytools.Devices, Line: line, Result: devices},
		{Tool: spotifytools.Queue, Line: line, Result: queue},
		{Tool: spotifytools.Search, Line: line, Result: found},
		{Tool: spotifytools.Playlists, Line: line, Result: found},
		{Tool: spotifytools.Albums, Line: line},
		{Tool: spotifytools.Library, Line: line, Result: found},
	}
}

// Display labels for Spotify tool actions, built on first use
var actions = sync.OnceValue(func() map[string]string {
	return map[string]string{"get_state": "what plays", "get_currently_playing": "what plays", "play": "play", "pause": "pause",
		"next": "next", "previous": "previous", "seek": "seek", "set_repeat": "repeat", "set_shuffle": "shuffle", "set_volume": "volume",
		"recently_played": "played lately", "list": "list", "transfer": "move playback", "get": "read", "add": "add", "items": "items",
		"create": "make", "add_items": "add", "remove_items": "remove", "update_details": "change", "reorder": "reorder",
		"replace_items": "replace", "tracks": "tracks", "save": "save", "remove": "remove", "contains": "saved?"}
})

// Formats a summary line from the action, target query or identifier, item count, and volume
func line(call toolsapp.Call) string {
	var args map[string]any
	if !call.Args(&args) {
		return ""
	}
	text := func(key string) string {
		value, _ := args[key].(string)
		return render.CleanLine(value)
	}
	var parts []string
	if action := text("action"); action != "" {
		parts = append(parts, strs.Filled(actions()[action], action))
	}
	if kind := text("kind"); kind != "" {
		parts = append(parts, kind)
	}
	for _, key := range []string{"query", "name", "context_uri", "uri", "playlist_id", "album_id", "id", "device_id"} {
		if value := text(key); value != "" {
			parts = append(parts, value)
			break
		}
	}
	if uris, ok := args["uris"].([]any); ok && len(uris) > 0 {
		parts = append(parts, strs.Count(len(uris), "item"))
	}
	if volume, ok := args["volume_percent"].(float64); ok {
		parts = append(parts, strs.Number(volume)+"%")
	}
	return strings.Join(parts, " · ")
}

// Decoded Spotify item fields used by UI views
type named struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	Artists []struct {
		Name string `json:"name"`
	} `json:"artists"`
	Show *struct {
		Name string `json:"name"`
	} `json:"show"`
	Owner *struct {
		Name string `json:"display_name"`
	} `json:"owner"`
}

// Formats an item row with its name and creator
func (n named) row(look theme.Theme) string {
	var by []string
	for _, artist := range n.Artists {
		by = append(by, artist.Name)
	}
	switch {
	case len(by) == 0 && n.Show != nil:
		by = append(by, n.Show.Name)
	case len(by) == 0 && n.Owner != nil:
		by = append(by, n.Owner.Name)
	}
	row := render.CleanLine(n.Name)
	if len(by) > 0 {
		row += render.Dim(" · "+render.CleanLine(strings.Join(by, ", ")), look)
	}
	return row
}

// Renders playback state, status messages, or recently played tracks
func playback(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Playing *bool  `json:"is_playing"`
		Item    *named `json:"item"`
		Device  *struct {
			Name string `json:"name"`
		} `json:"device"`
		Message string `json:"message"`
		Items   []struct {
			Track named `json:"track"`
		} `json:"items"`
	}
	if !call.Decode(&r) {
		return nil
	}
	switch {
	case r.Item != nil:
		state := "Playing"
		if r.Playing != nil && !*r.Playing {
			state = "Paused"
		}
		head := render.Good(state, look) + " " + r.Item.row(look)
		if r.Device != nil && r.Device.Name != "" {
			if dev := render.CleanLine(r.Device.Name); dev != "" {
				head += render.Dim(" on "+dev, look)
			}
		}
		return &toolsapp.Shown{Head: head}
	case r.Message != "":
		return &toolsapp.Shown{Head: render.Dim(render.CleanLine(r.Message), look)}
	case len(r.Items) > 0:
		rows := make([]string, len(r.Items))
		for i, played := range r.Items {
			rows[i] = played.Track.row(look)
		}
		return &toolsapp.Shown{Head: render.Dim(strs.Count(len(rows), "track"), look), Rows: rows, Open: len(rows) <= openRows}
	}
	return nil
}

// Renders available Spotify devices with an active indicator
func devices(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Devices []struct {
			Name   string `json:"name"`
			Type   string `json:"type"`
			Active bool   `json:"is_active"`
		} `json:"devices"`
	}
	if !call.Decode(&r) || r.Devices == nil {
		return nil
	}
	if len(r.Devices) == 0 {
		return &toolsapp.Shown{Head: render.Dim("No devices", look)}
	}
	// Align device names by placing the active marker in a dedicated leading column
	cells := make([][]string, len(r.Devices))
	for i, d := range r.Devices {
		mark := ""
		if d.Active {
			mark = render.Good(look.Glyphs.Active, look)
		}
		cells[i] = []string{mark, render.CleanLine(d.Name) + render.Dim(" · "+render.CleanLine(strings.ToLower(d.Type)), look)}
	}
	rows := strings.Split(render.Table([]render.Column{{}, {Flex: 1}}, cells, width, look), "\n")
	return &toolsapp.Shown{Head: render.Dim(strs.Count(len(rows), "device"), look), Rows: rows, Open: true}
}

// Renders the current item and upcoming playback queue
func queue(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Current *named  `json:"currently_playing"`
		Queue   []named `json:"queue"`
	}
	if !call.Decode(&r) || r.Current == nil && r.Queue == nil {
		return nil
	}
	var rows []string
	for _, item := range r.Queue {
		rows = append(rows, item.row(look))
	}
	head := render.Dim(strs.Count(len(rows), "item")+" queued", look)
	if r.Current != nil {
		head = r.Current.row(look) + render.Dim(" · "+strs.Count(len(rows), "item")+" queued", look)
	}
	return &toolsapp.Shown{Head: head, Rows: rows, Open: len(rows) <= openRows}
}

// Renders items from search, playlist, or library responses
func found(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r map[string]json.RawMessage
	if !call.Decode(&r) {
		return nil
	}
	var rows []string
	add := func(raw json.RawMessage) {
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return
		}
		for _, item := range items {
			// Try top-level item fields first before checking wrapped library/playlist entries
			var n named
			if json.Unmarshal(item, &n) != nil {
				continue
			}
			// Saved library and playlist items wrap the entity under its media type key
			if n.Name == "" {
				var wrapped struct {
					Track     *named `json:"track"`
					Episode   *named `json:"episode"`
					Album     *named `json:"album"`
					Show      *named `json:"show"`
					Audiobook *named `json:"audiobook"`
					Item      *named `json:"item"`
				}
				if json.Unmarshal(item, &wrapped) == nil {
					for _, inner := range []*named{wrapped.Track, wrapped.Episode, wrapped.Album, wrapped.Show, wrapped.Audiobook, wrapped.Item} {
						if inner != nil && inner.Name != "" {
							n = *inner
							break
						}
					}
				}
			}
			if n.Name != "" {
				rows = append(rows, n.row(look))
			}
		}
	}
	if items, ok := r["items"]; ok {
		add(items)
	}
	for _, kind := range []string{"tracks", "albums", "artists", "playlists", "shows", "episodes", "audiobooks"} {
		var page struct {
			Items json.RawMessage `json:"items"`
		}
		if raw, ok := r[kind]; ok && json.Unmarshal(raw, &page) == nil && page.Items != nil {
			add(page.Items)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return &toolsapp.Shown{Head: render.Dim(strs.Count(len(rows), "item"), look), Rows: rows, Open: len(rows) <= openRows}
}
