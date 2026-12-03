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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	spotifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Names of the tools, which their views in a window name too
const (
	Playback  = "spotify_playback"
	Devices   = "spotify_devices"
	Queue     = "spotify_queue"
	Search    = "spotify_search"
	Playlists = "spotify_playlists"
	Albums    = "spotify_albums"
	Library   = "spotify_library"
)

// Toolset of the Spotify tools
const toolset = "spotify"

// Most of what a call returns kept in the session before it is saved to a file
const maxResult = 100000

// Most items one change of the library or one look at it names, as Spotify takes them
const libraryMost = 40

type registrant struct {
	accounts *account.Accounts
}

func Register(registry *tools.Registry, accounts *account.Accounts) {
	registry.Register(registrant{accounts: accounts})
}

// Whether the profile of the session is signed in to Spotify: glanced at, nothing renewed
func (r registrant) ready(env *tools.Env) bool {
	_, ok := r.accounts.Glance(env.Config)
	return ok
}

func lacks(*tools.Env) string {
	return "It needs a Spotify account signed in, which /spotify signs in."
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
			Handler: handler, Check: r.ready, Lacks: lacks, MaxResultChars: maxResult, Effect: effect, Unfocused: true,
			Parallel: effect == tools.ReadOnly}
	}
	search := def(Search, "Spotify search", "Find tracks, albums, artists, playlists, shows and episodes on Spotify", tools.IconSearch,
		tools.ReadOnly, tools.Schema("Search the Spotify catalog for tracks, albums, artists, playlists, shows, episodes or audiobooks.",
			[]string{"query"}, map[string]any{
				"query":            property("string", "What to search for, in Spotify's search syntax, such as artist:queen year:1975."),
				"types":            list("Kinds to search for: album, artist, playlist, track, show, episode, audiobook. track when none."),
				"type":             property("string", "One kind to search for, in place of types."),
				"limit":            property("integer", fmt.Sprintf("Results of each kind, at most %d. Use offset for more.", account.SearchMost)),
				"offset":           property("integer", "Index of the first result, for the next page."),
				"market":           property("string", "Country code of the market, such as US, or from_token for the account's own."),
				"include_external": property("string", "audio to include audio hosted outside Spotify among the results."),
			}), tools.Bind(r.search))
	search.Subject = "query"
	return []tools.Def{
		def(Playback, "Spotify playback", "Play, pause, skip and set the volume of Spotify, and see what plays", tools.IconFetch, tools.MayChange,
			tools.Schema("Control Spotify playback, inspect the active playback state, or fetch recently played tracks.", []string{"action"},
				map[string]any{
					"action": choice("What to do. get_state when none.", "get_state", "get_currently_playing", "play", "pause", "next", "previous", "seek",
						"set_repeat", "set_shuffle", "set_volume", "recently_played"),
					"device_id":   property("string", "Device to act on, the active one when none. spotify_devices lists the devices."),
					"market":      property("string", "Country code of the market, such as US, or from_token."),
					"context_uri": property("string", "For play: album, playlist, artist or show to play, as a URI, address or id."),
					"uris":        list("For play: tracks or episodes to play. Tracks alone play in their album, the rest queued after the first."),
					"offset": map[string]any{"type": "object", "description": "For play with context_uri: where to start, " +
						"{\"position\": 2} or {\"uri\": \"spotify:track:…\"}."},
					"position_ms": property("integer", "For seek: where to go in the item. For play: where to start in the first item."),
					"state": map[string]any{"description": "For set_repeat use track/context/off. For set_shuffle use boolean-like true/false.",
						"oneOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "boolean"}}},
					"volume_percent": property("integer", "For set_volume: 0 to 100."),
					"limit":          property("integer", "For recently_played: number of tracks (max 50)"),
					"after":          property("integer", "For recently_played: Unix ms cursor (after this timestamp)"),
					"before":         property("integer", "For recently_played: Unix ms cursor (before this timestamp)"),
				}), tools.Bind(r.playback)),
		def(Devices, "Spotify devices", "List the Spotify devices of the account and move playback to one", tools.IconFetch, tools.MayChange,
			tools.Schema("List Spotify Connect devices or transfer playback to a different device.", []string{"action"}, map[string]any{
				"action":    choice("What to do. list when none.", "list", "transfer"),
				"device_id": property("string", "For transfer: the device to move playback to."),
				"play":      property("boolean", "For transfer: start playing on the device at once."),
			}), tools.Bind(r.devices)),
		def(Queue, "Spotify queue", "See what plays next on Spotify and add to it", tools.IconFetch, tools.MayChange,
			tools.Schema("Inspect the user's Spotify queue or add an item to it.", []string{"action"}, map[string]any{
				"action":    choice("What to do. get when none.", "get", "add"),
				"uri":       property("string", "For add: the track or episode, as a URI, address or id."),
				"device_id": property("string", "For add: the device whose queue it joins, the active one when none."),
			}), tools.Bind(r.queue)),
		search,
		def(Playlists, "Spotify playlists", "List, read, make and change Spotify playlists", tools.IconFetch, tools.MayChange,
			tools.Schema("List, inspect, create, update, and modify Spotify playlists.", []string{"action"}, map[string]any{
				"action": choice("What to do. list when none.", "list", "get", "items", "create", "add_items", "remove_items", "update_details",
					"reorder", "replace_items"),
				"playlist_id": property("string", "The playlist, as an id, URI or address."),
				"market":      property("string", "Country code of the market, such as US, or from_token."),
				"limit":       property("integer", "For list and items: page size (max 50). get always returns the first 100 items"),
				"offset":      property("integer", "For list and items: index of the first entry. Use items to page past 100 tracks"),
				"name":        property("string", "For create and update_details: the name of the playlist."),
				"description": property("string", "For create and update_details: what the playlist is."),
				"public":      property("boolean", "For create and update_details: whether others see it on the profile."),
				"collaborative": property("boolean", "For create and update_details: whether others may add to it. A collaborative playlist "+
					"is never public."),
				"uris":     list("For add_items, remove_items and replace_items: tracks or episodes, as URIs, addresses or ids."),
				"position": property("integer", "For add_items: where to put them, the end when none."),
				"snapshot_id": property("string", "For remove_items and reorder: the version of the playlist the change is made to, as an "+
					"earlier answer gave it."),
				"range_start":   property("integer", "For reorder: index of the first item to move."),
				"insert_before": property("integer", "For reorder: index the items are moved before."),
				"range_length":  property("integer", "For reorder: how many items to move, one when none."),
			}), tools.Bind(r.playlists)),
		def(Albums, "Spotify albums", "Read an album of Spotify and the tracks on it", tools.IconFetch, tools.ReadOnly,
			tools.Schema("Fetch Spotify album metadata or album tracks.", []string{"action"}, map[string]any{
				"action":   choice("What to do. get when none.", "get", "tracks"),
				"album_id": property("string", "The album, as an id, URI or address."),
				"id":       property("string", "The album, in place of album_id."),
				"market":   property("string", "Country code of the market, such as US, or from_token."),
				"limit":    property("integer", "For tracks: page size (max 50)."),
				"offset":   property("integer", "For tracks: index of the first track."),
			}), tools.Bind(r.albums)),
		def(Library, "Spotify library", "List, save and remove saved tracks, albums and more on Spotify", tools.IconFetch, tools.MayChange,
			tools.Schema("List, save, or remove the user's saved Spotify tracks or albums. Use `kind` to select which. Also episodes, shows and "+
				"audiobooks, and contains checks whether items are saved.", []string{"kind", "action"}, map[string]any{
				"kind":   choice("Which library to operate on", "tracks", "albums", "episodes", "shows", "audiobooks"),
				"action": choice("What to do.", "list", "save", "remove", "contains"),
				"limit":  property("integer", "For list: page size (max 50)."),
				"offset": property("integer", "For list: index of the first item."),
				"market": property("string", "For list: country code of the market, such as US, or from_token."),
				"uris":   list("For save, remove and contains: the items, as URIs, addresses or ids of the kind."),
				"ids":    list("Ids of the kind, in place of uris."),
				"items":  list("Items, in place of uris."),
			}), tools.Bind(r.library)),
	}
}

// Stops every sign-in to Spotify still waiting for a browser, as icebath exits
func (r registrant) Close() error {
	return r.accounts.Close()
}

// The group of Spotify, whose options are the Spotify section
func (r registrant) Groups() []tools.Group {
	return []tools.Group{{Title: "Spotify", Sections: []string{spotifyconfig.Key}, Order: 36}}
}

// Refusal of a write to the Spotify sign-in of any profile by any tool, which only the sign-in itself changes
func (r registrant) Unwritable(cfg *config.Config, path string) string {
	return guarded(cfg, path, "changed")
}

// Refusal of a read of the Spotify sign-in of any profile by any tool: the tokens it holds play and change the person's account
func (r registrant) Unreadable(cfg *config.Config, path string) string {
	return guarded(cfg, path, "read")
}

// Refusal of a path inside the Spotify folder of a profile, links followed; empty for any other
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
				return path + " holds a Spotify sign-in and can't be " + what + " by a tool. /spotify signs in and out."
			}
		}
	}
	return ""
}

// A call's result that went through: success, the action, what more it says, then what Spotify answered
func done(action string, answer account.Answer, more map[string]any) string {
	out := map[string]any{"success": true, "action": action, "result": answer.Value()}
	for key, value := range more {
		out[key] = value
	}
	return tools.JSON(out)
}

// The answer of a read as Spotify gave it
func raw(answer account.Answer) string {
	return tools.JSON(answer.Value())
}

// Refusal of an action a tool does not have, naming those it has
func unknown(tool, action string, actions ...string) error {
	return fmt.Errorf("Unknown %s action: %s. Use one of %s.", tool, action, strings.Join(actions, ", "))
}

// Action of a call, lower case and trimmed, the default when none
func actionOf(action, def string) string {
	if action = strings.ToLower(strings.TrimSpace(action)); action == "" {
		return def
	}
	return action
}

// URI of a track or an episode: one written as a URI or address as it names it, a bare id taken as a track
func playable(value string) (string, error) {
	if account.Reference(value) {
		return account.URI(value, "")
	}
	return account.URI(value, "track")
}

// URIs of tracks or episodes, each once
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
		return nil, errors.New("At least one Spotify item is needed.")
	}
	return out, nil
}

// A boolean the model gave as one or as a word, the default for anything else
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

// Messages of a player read Spotify answered with nothing, and the flag the answer sets false
var emptyPlayback = map[string][2]string{
	"get_state": {"has_active_device", "No active Spotify playback session was found. Open Spotify on a device and start playback, or " +
		"transfer playback to an available device."},
	"get_currently_playing": {"is_playing", "Spotify is not currently playing anything. Start playback in Spotify and try again."},
}

// Kinds a context to play may be of, by how its URI or address names it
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
			empty := emptyPlayback[action]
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

// Path of the playlist the call names, with what follows it
func (args playlistsArgs) path(suffix string) (string, error) {
	id, err := account.ID(args.Playlist, "playlist")
	if err != nil {
		return "", err
	}
	return "/playlists/" + url.PathEscape(id) + suffix, nil
}

// Paging of a read: its limit, offset and market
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

// Kinds of the library, each by how the call names it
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
				return "", fmt.Errorf("Spotify answered whether the items are saved with what icebath can't read: %w", err)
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
