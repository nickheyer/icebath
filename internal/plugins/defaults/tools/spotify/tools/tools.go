package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	spotifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Registered Spotify tool names
const (
	Playback  = "spotify_playback"
	Devices   = "spotify_devices"
	Queue     = "spotify_queue"
	Search    = "spotify_search"
	Playlists = "spotify_playlists"
	Albums    = "spotify_albums"
	Library   = "spotify_library"
)

// Toolset identifier for Spotify tools
const toolset = "spotify"

// Inline response character limit before saving output to a file
const maxResult = 100000

// Maximum items per Spotify library batch request
const libraryMost = 40

type registrant struct {
	accounts *account.Accounts
}

func Register(registry *tools.Registry, accounts *account.Accounts) {
	registry.Register(registrant{accounts: accounts})
}

// Reports whether the profile has valid Spotify credentials without refreshing
func (r registrant) ready(env *tools.Env) bool {
	_, ok := r.accounts.Glance(env.Config)
	return ok
}

func lacks(*tools.Env) string {
	return "Requires a signed-in Spotify account (configure via /spotify)."
}

func property(kind, description string) map[string]any {
	return tools.Property(kind, description)
}

func choice(description string, values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values, "description": description}
}

func list(description string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": description}
}

func (r registrant) Tools() []tools.Def {
	def := func(name, title, about, icon string, effect tools.Effect, schema map[string]any, handler tools.Handler) tools.Def {
		return tools.Def{Name: name, Toolset: toolset, Title: title, About: about, Group: "Spotify", Icon: icon, Subject: "action", Schema: schema,
			Handler: handler, Returns: spotifyReturns(), Check: r.ready, Lacks: lacks, MaxResultChars: maxResult, Effect: effect, Unfocused: true,
			Parallel: effect == tools.ReadOnly}
	}
	search := def(Search, "Spotify search", "Search Spotify tracks, albums, artists, playlists, and shows", tools.IconSearch,
		tools.ReadOnly, tools.Schema("Search the Spotify catalog for tracks, albums, artists, playlists, shows, episodes, or audiobooks.",
			[]string{"query"}, map[string]any{
				"query":            property("string", "Spotify search query (e.g. artist:queen year:1975)."),
				"types":            list("Media types to search: album, artist, playlist, track, show, episode, audiobook. Defaults to track."),
				"type":             property("string", "Single media type to search, replacing types."),
				"limit":            property("integer", fmt.Sprintf("Maximum results per type (max %d). Use offset for pagination.", account.SearchMost)),
				"offset":           property("integer", "Zero-based index of the first result for pagination."),
				"market":           property("string", "ISO 3166-1 alpha-2 country code (e.g. US) or from_token."),
				"include_external": property("string", "Set to 'audio' to include externally hosted audio."),
			}), tools.Bind(r.search))
	search.Subject = "query"
	search.ViewKind = tools.ViewSearchResults
	return []tools.Def{
		def(Playback, "Spotify playback", "Control Spotify playback, volume, and check what is playing", tools.IconFetch, tools.MayChange,
			tools.Schema("Control Spotify playback, inspect active playback state, or fetch recently played tracks.", []string{"action"},
				map[string]any{
					"action": choice("Playback action. Defaults to get_state.", "get_state", "get_currently_playing", "play", "pause", "next", "previous", "seek",
						"set_repeat", "set_shuffle", "set_volume", "recently_played"),
					"device_id":   property("string", "Target device ID (defaults to active device). Use spotify_devices to list devices."),
					"market":      property("string", "ISO 3166-1 alpha-2 country code (e.g. US) or from_token."),
					"context_uri": property("string", "For play: album, playlist, artist, or show URI, URL, or ID."),
					"uris":        list("For play: track or episode URIs. Standalone tracks play in their album context with remaining tracks queued."),
					"offset": map[string]any{"type": "object", "description": "For play with context_uri: starting item, " +
						"{\"position\": 2} or {\"uri\": \"spotify:track:...\"}."},
					"position_ms": property("integer", "For seek or play: position in milliseconds."),
					"state": map[string]any{"description": "For set_repeat use track/context/off. For set_shuffle use boolean-like true/false.",
						"oneOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "boolean"}}},
					"volume_percent": property("integer", "For set_volume: 0 to 100."),
					"limit":          property("integer", "For recently_played: number of tracks (max 50)."),
					"after":          property("integer", "For recently_played: Unix ms cursor (after this timestamp)."),
					"before":         property("integer", "For recently_played: Unix ms cursor (before this timestamp)."),
				}), tools.Bind(r.playback)),
		def(Devices, "Spotify devices", "List Spotify devices and transfer playback", tools.IconFetch, tools.MayChange,
			tools.Schema("List Spotify Connect devices or transfer playback to a different device.", []string{"action"}, map[string]any{
				"action":    choice("Device action. Defaults to list.", "list", "transfer"),
				"device_id": property("string", "For transfer: target device ID."),
				"play":      property("boolean", "For transfer: start playing immediately on the target device."),
			}), tools.Bind(r.devices)),
		def(Queue, "Spotify queue", "View the Spotify playback queue and add items", tools.IconFetch, tools.MayChange,
			tools.Schema("Inspect the user's Spotify queue or add an item to it.", []string{"action"}, map[string]any{
				"action":    choice("Queue action. Defaults to get.", "get", "add"),
				"uri":       property("string", "For add: track or episode URI, URL, or ID."),
				"device_id": property("string", "For add: target device ID (defaults to active device)."),
			}), tools.Bind(r.queue)),
		search,
		def(Playlists, "Spotify playlists", "List, read, create, and edit Spotify playlists", tools.IconFetch, tools.MayChange,
			tools.Schema("List, inspect, create, update, and modify Spotify playlists.", []string{"action"}, map[string]any{
				"action": choice("Playlist action. Defaults to list.", "list", "get", "items", "create", "add_items", "remove_items", "update_details",
					"reorder", "replace_items"),
				"playlist_id":   property("string", "Target playlist ID, URI, or URL."),
				"market":        property("string", "ISO 3166-1 alpha-2 country code (e.g. US) or from_token."),
				"limit":         property("integer", "For list and items: page size (max 50). get always returns the first 100 items."),
				"offset":        property("integer", "For list and items: zero-based starting index. Use items to paginate past 100 tracks."),
				"name":          property("string", "For create and update_details: playlist name."),
				"description":   property("string", "For create and update_details: playlist description."),
				"public":        property("boolean", "For create and update_details: whether the playlist is public."),
				"collaborative": property("boolean", "For create and update_details: whether others can edit the playlist (requires public=false)."),
				"uris":          list("For add_items, remove_items, and replace_items: track or episode URIs, URLs, or IDs."),
				"position":      property("integer", "For add_items: zero-based insertion index (defaults to end)."),
				"snapshot_id":   property("string", "For remove_items and reorder: playlist snapshot ID from an earlier response."),
				"range_start":   property("integer", "For reorder: index of the first item to move."),
				"insert_before": property("integer", "For reorder: target index before which items are moved."),
				"range_length":  property("integer", "For reorder: number of items to move (defaults to 1)."),
			}), tools.Bind(r.playlists)),
		def(Albums, "Spotify albums", "Read a Spotify album and its tracks", tools.IconFetch, tools.ReadOnly,
			tools.Schema("Fetch Spotify album metadata or album tracks.", []string{"action"}, map[string]any{
				"action":   choice("Album action. Defaults to get.", "get", "tracks"),
				"album_id": property("string", "Album ID, URI, or URL."),
				"id":       property("string", "Album ID, URI, or URL (alias for album_id)."),
				"market":   property("string", "ISO 3166-1 alpha-2 country code (e.g. US) or from_token."),
				"limit":    property("integer", "For tracks: page size (max 50)."),
				"offset":   property("integer", "For tracks: zero-based starting index."),
			}), tools.Bind(r.albums)),
		def(Library, "Spotify library", "List, save, and remove items in your Spotify library", tools.IconFetch, tools.MayChange,
			tools.Schema("List, save, or remove items in the user's Spotify library by kind (tracks, albums, episodes, shows, audiobooks).",
				[]string{"kind", "action"}, map[string]any{
					"kind":   choice("Library category.", "tracks", "albums", "episodes", "shows", "audiobooks"),
					"action": choice("Library action.", "list", "save", "remove", "contains"),
					"limit":  property("integer", "For list: page size (max 50)."),
					"offset": property("integer", "For list: zero-based starting index."),
					"market": property("string", "For list: ISO 3166-1 alpha-2 country code (e.g. US) or from_token."),
					"uris":   list("For save, remove, and contains: item URIs, URLs, or IDs."),
					"ids":    list("Item IDs (alias for uris)."),
					"items":  list("Item identifiers (alias for uris)."),
				}), tools.Bind(r.library)),
	}
}

// spotifyReturns is the shape of a Spotify tool result: what a change did, the answer to a check of saved items, the empty state of
// playback, or the Spotify Web API's own answer to a read.
func spotifyReturns() map[string]any {
	texts := map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	return map[string]any{"anyOf": []any{tools.Returned("What a change did.", []string{"success", "action"}, map[string]any{
		"success":           tools.Property("boolean", "True when Spotify took the change."),
		"action":            tools.Property("string", "The action done."),
		"result":            map[string]any{"description": "Spotify's answer as it sent it, or for contains each item with whether it is saved."},
		"kind":              tools.Property("string", "Library category acted on."),
		"uris":              texts,
		"uri":               tools.Property("string", "Item added to the queue."),
		"started":           tools.Property("string", "Track playback started with, in its album."),
		"context_uri":       tools.Property("string", "Album the track plays in."),
		"queued":            texts,
		"track":             tools.Property("string", "The track that started, in words."),
		"status_code":       tools.Property("integer", "HTTP status Spotify answered with when nothing plays."),
		"message":           tools.Property("string", "Words about the empty playback."),
		"has_active_device": tools.Property("boolean", "False when no device plays."),
		"is_playing":        tools.Property("boolean", "False when nothing plays."),
	}), map[string]any{"type": "object", "description": "The Spotify Web API's answer to a read as it sent it, or success with " +
		"status_code and empty when it sent nothing, or with text when it sent no JSON."}}}
}

// Cancels any active browser sign-in flows on shutdown
func (r registrant) Close() error {
	return r.accounts.Close()
}

// Links the Spotify settings section under the Spotify tool group
func (r registrant) Groups() []tools.Group {
	return []tools.Group{{Title: "Spotify", Sections: []string{spotifyconfig.Key}, Order: 36}}
}

// Blocks tools from modifying Spotify credential files
func (r registrant) Unwritable(cfg *config.Config, path string) string {
	return guarded(cfg, path, "changed")
}

// Blocks tools from reading Spotify credential files
func (r registrant) Unreadable(cfg *config.Config, path string) string {
	return guarded(cfg, path, "read")
}

// Rejects paths inside any profile's Spotify credential directory, following symlinks
func guarded(cfg *config.Config, path, what string) string {
	place := fsx.ExpandHome(strings.TrimSpace(path))
	if abs, err := filepath.Abs(place); err == nil {
		place = abs
	}
	root := filepath.Dir(cfg.ProfileDir(cfg.Profile()))
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	for _, candidate := range []string{place, fsx.Resolved(place)} {
		for _, base := range []string{root, fsx.Resolved(root)} {
			rel, err := filepath.Rel(base, candidate)
			if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
				continue
			}
			parts := strings.Split(filepath.ToSlash(rel), "/")
			if len(parts) >= 2 && strings.EqualFold(parts[1], account.Folder) {
				return path + " contains Spotify credentials and cannot be " + what + " by tools. Use /spotify to manage sign-in."
			}
		}
	}
	return ""
}

// Serializes a mutating Spotify tool result with optional extra fields
func done(action string, answer account.Answer, more map[string]any) string {
	out := map[string]any{"success": true, "action": action, "result": answer.Value()}
	for key, value := range more {
		out[key] = value
	}
	return tools.JSON(out)
}

// Serializes a raw Spotify API response
func raw(answer account.Answer) string {
	return tools.JSON(answer.Value())
}

// Returns an error listing valid actions for tool
func unknown(tool, action string, actions ...string) error {
	return fmt.Errorf("Unknown %s action: %s. Valid actions: %s.", tool, action, strings.Join(actions, ", "))
}

// Normalizes action and returns def if empty
func actionOf(action, def string) string {
	if action = strings.ToLower(strings.TrimSpace(action)); action == "" {
		return def
	}
	return action
}

// Resolves a track or episode reference, defaulting bare IDs to tracks
func playable(value string) (string, error) {
	if account.Reference(value) {
		return account.URI(value, "")
	}
	return account.URI(value, "track")
}

// Resolves a non-empty list of track or episode references into unique URIs
func playables(values []string) ([]string, error) {
	var out []string
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		uri, err := playable(value)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, uri) {
			out = append(out, uri)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("At least one Spotify item is required.")
	}
	return out, nil
}

// Parses a boolean or boolean-like string, returning def otherwise
func truth(value any, def bool) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	}
	return def
}

type playbackArgs struct {
	Action   string   `json:"action"`
	Device   string   `json:"device_id"`
	Market   string   `json:"market"`
	Context  string   `json:"context_uri"`
	URIs     []string `json:"uris"`
	Offset   any      `json:"offset"`
	Position *int     `json:"position_ms"`
	State    any      `json:"state"`
	Volume   *int     `json:"volume_percent"`
	Limit    int      `json:"limit"`
	After    *int64   `json:"after"`
	Before   *int64   `json:"before"`
}

// emptyPlayback returns the field reported false and the fallback message for a playback read that Spotify answers with 204 No Content,
// or two empty strings for any other action.
func emptyPlayback(action string) [2]string {
	switch action {
	case "get_state":
		return [2]string{"has_active_device", "No active Spotify playback session was found. Open Spotify on a device and start playback, " +
			"or transfer playback to an available device."}
	case "get_currently_playing":
		return [2]string{"is_playing", "Spotify is not currently playing anything. Start playback in Spotify and try again."}
	}
	return [2]string{}
}

// Valid Spotify context URI types
var contextKinds = []string{"album", "playlist", "artist", "show"}

func (r registrant) playback(ctx context.Context, call *tools.Call, args playbackArgs) (string, error) {
	cfg, a := call.Env.Config, r.accounts
	action := actionOf(args.Action, "get_state")
	switch action {
	case "get_state", "get_currently_playing":
		path := "/me/player"
		if action == "get_currently_playing" {
			path = "/me/player/currently-playing"
		}
		answer, err := a.Raw(ctx, cfg, account.Call{Path: path, Query: account.Query("market", args.Market, "additional_types", "track,episode")})
		if err != nil {
			return "", err
		}
		if len(answer.Body) == 0 {
			empty := emptyPlayback(action)
			return tools.JSON(map[string]any{"success": true, "action": action, empty[0]: false, "status_code": answer.Status, "message": empty[1]}), nil
		}
		return raw(answer), nil
	case "play":
		play := account.Play{Offset: args.Offset, Position: args.Position, Device: args.Device}
		if strings.TrimSpace(args.Context) != "" {
			kind := ""
			for _, k := range contextKinds {
				if strings.HasPrefix(args.Context, "spotify:"+k+":") || strings.Contains(args.Context, "/"+k+"/") {
					kind = k
					break
				}
			}
			uri, err := account.URI(args.Context, kind)
			if err != nil {
				return "", err
			}
			play.Context = uri
		}
		if len(args.URIs) > 0 {
			uris, err := playables(args.URIs)
			if err != nil {
				return "", err
			}
			play.URIs = uris
		}
		answer, more, err := a.Play(ctx, cfg, play)
		if err != nil {
			return "", err
		}
		return done(action, answer, more), nil
	case "pause", "next", "previous":
		var answer account.Answer
		var err error
		switch action {
		case "pause":
			answer, err = a.Pause(ctx, cfg, args.Device)
		case "next":
			answer, err = a.Next(ctx, cfg, args.Device)
		default:
			answer, err = a.Previous(ctx, cfg, args.Device)
		}
		if err != nil {
			return "", err
		}
		return done(action, answer, nil), nil
	case "seek":
		if args.Position == nil {
			return "", errors.New("position_ms is required for action='seek'")
		}
		answer, err := a.Seek(ctx, cfg, *args.Position, args.Device)
		if err != nil {
			return "", err
		}
		return done(action, answer, nil), nil
	case "set_repeat":
		state, _ := args.State.(string)
		state = strings.ToLower(strings.TrimSpace(state))
		if !slices.Contains(account.RepeatStates, state) {
			return "", errors.New("state must be one of: track, context, off")
		}
		answer, err := a.Repeat(ctx, cfg, state, args.Device)
		if err != nil {
			return "", err
		}
		return done(action, answer, nil), nil
	case "set_shuffle":
		answer, err := a.Shuffle(ctx, cfg, truth(args.State, false), args.Device)
		if err != nil {
			return "", err
		}
		return done(action, answer, nil), nil
	case "set_volume":
		if args.Volume == nil {
			return "", errors.New("volume_percent is required for action='set_volume'")
		}
		answer, err := a.Volume(ctx, cfg, *args.Volume, args.Device)
		if err != nil {
			return "", err
		}
		return done(action, answer, nil), nil
	case "recently_played":
		if args.After != nil && args.Before != nil {
			return "", errors.New("Provide only one of 'after' or 'before'")
		}
		query := account.Query("limit", fmt.Sprint(account.Limit(args.Limit, 20, 50)))
		if args.After != nil {
			query.Set("after", fmt.Sprint(*args.After))
		}
		if args.Before != nil {
			query.Set("before", fmt.Sprint(*args.Before))
		}
		answer, err := a.Raw(ctx, cfg, account.Call{Path: "/me/player/recently-played", Query: query})
		if err != nil {
			return "", err
		}
		return raw(answer), nil
	}
	return "", unknown(Playback, action, "get_state", "get_currently_playing", "play", "pause", "next", "previous", "seek", "set_repeat",
		"set_shuffle", "set_volume", "recently_played")
}

type devicesArgs struct {
	Action string `json:"action"`
	Device string `json:"device_id"`
	Play   any    `json:"play"`
}

func (r registrant) devices(ctx context.Context, call *tools.Call, args devicesArgs) (string, error) {
	cfg := call.Env.Config
	switch action := actionOf(args.Action, "list"); action {
	case "list":
		answer, err := r.accounts.Raw(ctx, cfg, account.Call{Path: "/me/player/devices"})
		if err != nil {
			return "", err
		}
		return raw(answer), nil
	case "transfer":
		device := strings.TrimSpace(args.Device)
		if device == "" {
			return "", errors.New("device_id is required for action='transfer'")
		}
		answer, err := r.accounts.Transfer(ctx, cfg, device, truth(args.Play, false))
		if err != nil {
			return "", err
		}
		return done(action, answer, nil), nil
	default:
		return "", unknown(Devices, action, "list", "transfer")
	}
}

type queueArgs struct {
	Action string `json:"action"`
	URI    string `json:"uri"`
	Device string `json:"device_id"`
}

func (r registrant) queue(ctx context.Context, call *tools.Call, args queueArgs) (string, error) {
	cfg := call.Env.Config
	switch action := actionOf(args.Action, "get"); action {
	case "get":
		answer, err := r.accounts.Raw(ctx, cfg, account.Call{Path: "/me/player/queue"})
		if err != nil {
			return "", err
		}
		return raw(answer), nil
	case "add":
		uri, err := playable(args.URI)
		if err != nil {
			return "", err
		}
		answer, err := r.accounts.Enqueue(ctx, cfg, uri, args.Device)
		if err != nil {
			return "", err
		}
		return done(action, answer, map[string]any{"uri": uri}), nil
	default:
		return "", unknown(Queue, action, "get", "add")
	}
}

type searchArgs struct {
	Query    string   `json:"query"`
	Types    []string `json:"types"`
	Type     string   `json:"type"`
	Limit    int      `json:"limit"`
	Offset   int      `json:"offset"`
	Market   string   `json:"market"`
	External string   `json:"include_external"`
}

func (r registrant) search(ctx context.Context, call *tools.Call, args searchArgs) (string, error) {
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return "", errors.New("query is required")
	}
	wanted := args.Types
	if len(wanted) == 0 && strings.TrimSpace(args.Type) != "" {
		wanted = strings.Split(args.Type, ",")
	}
	if len(wanted) == 0 {
		wanted = []string{"track"}
	}
	var kinds []string
	for _, kind := range wanted {
		if kind = strings.ToLower(strings.TrimSpace(kind)); slices.Contains(account.SearchKinds, kind) && !slices.Contains(kinds, kind) {
			kinds = append(kinds, kind)
		}
	}
	if len(kinds) == 0 {
		return "", errors.New("types must contain one or more of: album, artist, playlist, track, show, episode, audiobook")
	}
	answer, err := r.accounts.Raw(ctx, call.Env.Config, account.Call{Path: "/search", Query: account.Query("q", query, "type", strings.Join(kinds, ","),
		"limit", fmt.Sprint(account.Limit(args.Limit, account.SearchMost, account.SearchMost)), "offset", fmt.Sprint(max(args.Offset, 0)),
		"market", args.Market, "include_external", args.External)})
	if err != nil {
		return "", err
	}
	return raw(answer), nil
}

type playlistsArgs struct {
	Action        string   `json:"action"`
	Playlist      string   `json:"playlist_id"`
	Market        string   `json:"market"`
	Limit         int      `json:"limit"`
	Offset        int      `json:"offset"`
	Name          *string  `json:"name"`
	Description   *string  `json:"description"`
	Public        any      `json:"public"`
	Collaborative any      `json:"collaborative"`
	URIs          []string `json:"uris"`
	Position      *int     `json:"position"`
	Snapshot      string   `json:"snapshot_id"`
	RangeStart    *int     `json:"range_start"`
	InsertBefore  *int     `json:"insert_before"`
	RangeLength   *int     `json:"range_length"`
}

// Builds the Spotify playlist API path with optional suffix
func (args playlistsArgs) path(suffix string) (string, error) {
	id, err := account.ID(args.Playlist, "playlist")
	if err != nil {
		return "", err
	}
	return "/playlists/" + url.PathEscape(id) + suffix, nil
}

// Builds standard pagination and market query parameters
func paging(limit, offset int, market string) url.Values {
	return account.Query("limit", fmt.Sprint(account.Limit(limit, 20, 50)), "offset", fmt.Sprint(max(offset, 0)), "market", market)
}

func (r registrant) playlists(ctx context.Context, call *tools.Call, args playlistsArgs) (string, error) {
	cfg, a := call.Env.Config, r.accounts
	read := func(path string, query url.Values) (string, error) {
		answer, err := a.Raw(ctx, cfg, account.Call{Path: path, Query: query})
		if err != nil {
			return "", err
		}
		return raw(answer), nil
	}
	write := func(method, path string, body map[string]any) (string, error) {
		answer, err := a.Raw(ctx, cfg, account.Call{Method: method, Path: path, Body: body})
		if err != nil {
			return "", err
		}
		return raw(answer), nil
	}
	switch action := actionOf(args.Action, "list"); action {
	case "list":
		query := paging(args.Limit, args.Offset, "")
		return read("/me/playlists", query)
	case "get":
		path, err := args.path("")
		if err != nil {
			return "", err
		}
		return read(path, account.Query("market", args.Market, "additional_types", "track,episode"))
	case "items":
		path, err := args.path("/items")
		if err != nil {
			return "", err
		}
		query := paging(args.Limit, args.Offset, args.Market)
		query.Set("additional_types", "track,episode")
		return read(path, query)
	case "create":
		name := ""
		if args.Name != nil {
			name = strings.TrimSpace(*args.Name)
		}
		if name == "" {
			return "", errors.New("name is required for action='create'")
		}
		body := map[string]any{"name": name, "public": truth(args.Public, false), "collaborative": truth(args.Collaborative, false)}
		if args.Description != nil {
			body["description"] = *args.Description
		}
		return write(http.MethodPost, "/me/playlists", body)
	case "add_items", "remove_items", "replace_items":
		path, err := args.path("/items")
		if err != nil {
			return "", err
		}
		uris, err := playables(args.URIs)
		if err != nil {
			return "", err
		}
		switch action {
		case "add_items":
			body := map[string]any{"uris": uris}
			if args.Position != nil {
				body["position"] = *args.Position
			}
			return write(http.MethodPost, path, body)
		case "replace_items":
			return write(http.MethodPut, path, map[string]any{"uris": uris})
		}
		items := make([]map[string]any, len(uris))
		for i, uri := range uris {
			items[i] = map[string]any{"uri": uri}
		}
		body := map[string]any{"items": items}
		if args.Snapshot != "" {
			body["snapshot_id"] = args.Snapshot
		}
		return write(http.MethodDelete, path, body)
	case "update_details":
		path, err := args.path("")
		if err != nil {
			return "", err
		}
		body := map[string]any{}
		if args.Name != nil {
			body["name"] = *args.Name
		}
		if args.Description != nil {
			body["description"] = *args.Description
		}
		if args.Public != nil {
			body["public"] = truth(args.Public, false)
		}
		if args.Collaborative != nil {
			body["collaborative"] = truth(args.Collaborative, false)
		}
		if len(body) == 0 {
			return "", errors.New("Give at least one of name, description, public and collaborative for action='update_details'")
		}
		return write(http.MethodPut, path, body)
	case "reorder":
		path, err := args.path("/items")
		if err != nil {
			return "", err
		}
		if args.RangeStart == nil || args.InsertBefore == nil {
			return "", errors.New("range_start and insert_before are required for action='reorder'")
		}
		body := map[string]any{"range_start": *args.RangeStart, "insert_before": *args.InsertBefore, "range_length": 1}
		if args.RangeLength != nil {
			body["range_length"] = max(*args.RangeLength, 1)
		}
		if args.Snapshot != "" {
			body["snapshot_id"] = args.Snapshot
		}
		return write(http.MethodPut, path, body)
	default:
		return "", unknown(Playlists, action, "list", "get", "items", "create", "add_items", "remove_items", "update_details", "reorder",
			"replace_items")
	}
}

type albumsArgs struct {
	Action string `json:"action"`
	Album  string `json:"album_id"`
	ID     string `json:"id"`
	Market string `json:"market"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
}

func (r registrant) albums(ctx context.Context, call *tools.Call, args albumsArgs) (string, error) {
	named := strings.TrimSpace(args.Album)
	if named == "" {
		named = strings.TrimSpace(args.ID)
	}
	id, err := account.ID(named, "album")
	if err != nil {
		return "", err
	}
	path := "/albums/" + url.PathEscape(id)
	query := account.Query("market", args.Market)
	switch action := actionOf(args.Action, "get"); action {
	case "get":
	case "tracks":
		path += "/tracks"
		query = paging(args.Limit, args.Offset, args.Market)
	default:
		return "", unknown(Albums, action, "get", "tracks")
	}
	answer, err := r.accounts.Raw(ctx, call.Env.Config, account.Call{Path: path, Query: query})
	if err != nil {
		return "", err
	}
	return raw(answer), nil
}

type libraryArgs struct {
	Kind   string   `json:"kind"`
	Action string   `json:"action"`
	Limit  int      `json:"limit"`
	Offset int      `json:"offset"`
	Market string   `json:"market"`
	URIs   []string `json:"uris"`
	IDs    []string `json:"ids"`
	Items  []string `json:"items"`
}

// Supported Spotify library categories
var libraryKinds = []string{"tracks", "albums", "episodes", "shows", "audiobooks"}

func (r registrant) library(ctx context.Context, call *tools.Call, args libraryArgs) (string, error) {
	kind := strings.ToLower(strings.TrimSpace(args.Kind))
	if !slices.Contains(libraryKinds, kind) {
		return "", errors.New("kind must be one of: " + strings.Join(libraryKinds, ", "))
	}
	cfg, a := call.Env.Config, r.accounts
	single := strings.TrimSuffix(kind, "s")
	action := actionOf(args.Action, "list")
	if action == "list" {
		answer, err := a.Raw(ctx, cfg, account.Call{Path: "/me/" + kind, Query: paging(args.Limit, args.Offset, args.Market)})
		if err != nil {
			return "", err
		}
		return raw(answer), nil
	}
	if !slices.Contains([]string{"save", "remove", "contains"}, action) {
		return "", unknown(Library, action, "list", "save", "remove", "contains")
	}
	named := append(append(slices.Clone(args.URIs), args.IDs...), args.Items...)
	uris, err := account.URIs(slices.DeleteFunc(named, func(value string) bool { return strings.TrimSpace(value) == "" }), single)
	if err != nil {
		return "", fmt.Errorf("uris, ids or items are needed for action='%s': %w", action, err)
	}
	method, path := http.MethodPut, "/me/library"
	switch action {
	case "remove":
		method = http.MethodDelete
	case "contains":
		method, path = http.MethodGet, "/me/library/contains"
	}
	var answers []account.Answer
	var found []any
	for chunk := range slices.Chunk(uris, libraryMost) {
		answer, err := a.Raw(ctx, cfg, account.Call{Method: method, Path: path, Query: account.Query("uris", strings.Join(chunk, ","))})
		if err != nil {
			return "", err
		}
		answers = append(answers, answer)
		if action == "contains" {
			var saved []bool
			if err := json.Unmarshal(answer.Body, &saved); err != nil {
				return "", fmt.Errorf("Could not parse Spotify saved-items response: %w", err)
			}
			for i, uri := range chunk {
				found = append(found, map[string]any{"uri": uri, "saved": i < len(saved) && saved[i]})
			}
		}
	}
	if action == "contains" {
		return tools.JSON(map[string]any{"success": true, "action": action, "kind": kind, "result": found}), nil
	}
	return done(action, answers[len(answers)-1], map[string]any{"kind": kind, "uris": uris}), nil
}
