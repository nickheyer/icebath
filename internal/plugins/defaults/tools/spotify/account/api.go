package account

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	spotifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum Retry-After delay awaited automatically before returning a rate-limit error
const shortWait = 10 * time.Second

// Parameters for a Spotify Web API request
type Call struct {
	Method string
	Path   string
	Query  url.Values
	Body   any
}

// Response payload from a successful Spotify Web API call
type Answer struct {
	Status int
	// Raw response body, or nil when empty
	Body []byte
	// True if Content-Type indicates JSON
	JSON bool
}

// Converts the response body into a JSON-serializable tool result value
func (a Answer) Value() any {
	switch {
	case len(bytes.TrimSpace(a.Body)) == 0:
		return map[string]any{"success": true, "status_code": a.Status, "empty": true}
	case a.JSON && json.Valid(a.Body):
		return json.RawMessage(a.Body)
	}
	return map[string]any{"success": true, "text": strings.ToValidUTF8(string(a.Body), "�")}
}

// Unmarshals a JSON response body into out, leaving out untouched when empty
func (a Answer) Decode(out any) error {
	if len(bytes.TrimSpace(a.Body)) == 0 {
		return nil
	}
	return json.Unmarshal(a.Body, out)
}

// Error returned when the Spotify Web API rejects or fails a request
type Failure struct {
	Status int
	// User-facing summary and remediation message
	Message string
	// Raw Spotify error message and reason code, if provided
	Detail, Reason string
	Path           string
	// Retry delay requested by Spotify, or zero
	Wait time.Duration
	// Canonical outcome label from Outcomes
	Outcome string
}

func (f *Failure) Error() string { return f.Message }

// Returns the configured Spotify Web API base URL
func apiBase(cfg *config.Config) string {
	return strings.TrimRight(cmp.Or(strings.TrimSpace(cfg.GetString(spotifyconfig.APIBase)), spotifyconfig.DefaultAPI), "/")
}

// Extracts the error message and reason from a Spotify error response body
func said(body []byte) (detail, reason string) {
	var payload struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &payload) == nil && len(payload.Error) > 0 {
		var object struct {
			Message string `json:"message"`
			Reason  string `json:"reason"`
		}
		if json.Unmarshal(payload.Error, &object) == nil {
			return strings.TrimSpace(object.Message), strings.TrimSpace(object.Reason)
		}
		var text string
		if json.Unmarshal(payload.Error, &text) == nil {
			return strings.TrimSpace(text), ""
		}
	}
	text := strings.TrimSpace(strings.ToValidUTF8(string(body), "�"))
	if strings.HasPrefix(text, "<") || len(text) > 300 {
		return "", ""
	}
	return text, ""
}

// Executes a Spotify Web API call, refreshing stale tokens and retrying transient errors once
func (a *Accounts) Raw(ctx context.Context, cfg *config.Config, call Call) (Answer, error) {
	answer, err := a.raw(ctx, cfg, call)
	if err != nil {
		a.count(cfg, outcomeOf(err))
		return Answer{}, err
	}
	a.count(cfg, Ok)
	return answer, nil
}

func (a *Accounts) raw(ctx context.Context, cfg *config.Config, call Call) (Answer, error) {
	signin, err := a.Token(ctx, cfg, "")
	if err != nil {
		return Answer{}, err
	}
	response, err := send(ctx, cfg, signin, call)
	if err == nil && response.Status == http.StatusUnauthorized {
		if signin, err = a.Token(ctx, cfg, signin.Access); err == nil {
			response, err = send(ctx, cfg, signin, call)
		}
	}
	if err == nil {
		wait, asked := httpx.RetryAfter(response.Header.Get("Retry-After"))
		again := response.Status == http.StatusBadGateway || response.Status == http.StatusServiceUnavailable ||
			response.Status == http.StatusTooManyRequests && asked && wait <= shortWait
		if again {
			if err = credentials.Sleep(ctx, cmp.Or(min(wait, shortWait), time.Second)); err == nil {
				response, err = send(ctx, cfg, signin, call)
			}
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return Answer{}, ctx.Err()
		}
		if _, ok := errors.AsType[*credentials.AuthError](err); ok {
			return Answer{}, err
		}
		return Answer{}, &Failure{Message: "icebath could not reach Spotify. " + strs.Full(err.Error()), Path: call.Path, Outcome: Unreached}
	}
	if response.Status >= http.StatusBadRequest {
		return Answer{}, failure(call.Path, response)
	}
	return Answer{Status: response.Status, Body: response.Body, JSON: strings.Contains(response.Header.Get("Content-Type"), "json")}, nil
}

// Sends an authenticated Web API request using cfg's proxy settings
func send(ctx context.Context, cfg *config.Config, signin Signin, call Call) (*web.Response, error) {
	base, shown := web.Address(cfg, spotifyconfig.APIBase, spotifyconfig.DefaultAPI)
	return web.Send(ctx, cfg, web.Request{Method: cmp.Or(call.Method, http.MethodGet), URL: base + call.Path, Query: call.Query,
		Header: map[string]string{"Authorization": cmp.Or(signin.Type, "Bearer") + " " + signin.Access}, Body: call.Body,
		Timeout: cfg.GetDuration(spotifyconfig.Timeout), Base: base, Shown: shown})
}

// Translates a failed Spotify HTTP response into a user-facing Failure
func failure(path string, response *web.Response) *Failure {
	detail, reason := said(response.Body)
	f := &Failure{Status: response.Status, Detail: detail, Reason: reason, Path: path, Outcome: Refusal}
	player := strings.HasPrefix(path, "/me/player")
	lower := strings.ToLower(detail)
	saying := ""
	if detail != "" {
		saying = " Spotify error: " + strs.Full(detail)
	}
	switch {
	case response.Status == http.StatusUnauthorized:
		f.Message, f.Outcome = "Spotify rejected this profile's sign-in. Sign in to Spotify again with /spotify signin.", SignedOut
	case reason == "PREMIUM_REQUIRED" || response.Status == http.StatusForbidden && player && !strings.Contains(lower, "scope"):
		f.Message = "Spotify refused to control playback. Playing music from icebath needs Spotify Premium and an active Spotify Connect " +
			"device: open Spotify on a phone, computer or speaker." + saying
		f.Outcome = Premium
	case reason == "NO_ACTIVE_DEVICE" || response.Status == http.StatusNotFound && player:
		f.Message = "Spotify has no active device to play on. Open Spotify on a phone, computer or speaker and start playing there, or " +
			"move playback to one of the account's devices."
		f.Outcome = NoDevice
	case response.Status == http.StatusForbidden && (strings.Contains(lower, "scope") || strings.Contains(lower, "permission")):
		f.Message = "Spotify rejected the request because the sign-in is missing permissions. Sign in to Spotify again with /spotify signin to grant " +
			"the requested permissions." + saying
	case response.Status == http.StatusForbidden && (strings.Contains(lower, "registered") || strings.Contains(lower, "developer")):
		f.Message = "Spotify rejected the request because this account is not allowlisted for the Client ID's app. Add the account under User " +
			"Management for the app at " + spotifyconfig.Dashboard + "." + saying
	case response.Status == http.StatusForbidden:
		f.Message = "Spotify rejected the request. The account may not be allowed to do this." + saying
	case response.Status == http.StatusNotFound:
		f.Message = "Spotify returned not found. Check the ID, URI, or URL." + saying
	case response.Status == http.StatusTooManyRequests:
		f.Outcome = Limited
		wait, _ := httpx.RetryAfter(response.Header.Get("Retry-After"))
		f.Wait = wait
		if shown := wait.Round(time.Second); shown > 0 {
			f.Message = "Spotify rate-limited icebath. Try again in " + strs.Span(shown) + "."
		} else {
			f.Message = "Spotify rate-limited icebath. Try again shortly."
		}
	case response.Status >= http.StatusInternalServerError:
		f.Message = fmt.Sprintf("Spotify is temporarily unavailable (HTTP %d). Try again shortly.", response.Status)
		f.Outcome = Unreached
	case detail != "":
		f.Message = "Spotify rejected the request: " + strs.Full(detail)
	default:
		f.Message = fmt.Sprintf("Spotify rejected the request (HTTP %d).", response.Status)
	}
	return f
}

// Calls the Web API and unmarshals the JSON response into out
func (a *Accounts) Get(ctx context.Context, cfg *config.Config, call Call, out any) error {
	answer, err := a.Raw(ctx, cfg, call)
	if err != nil {
		return err
	}
	if err := answer.Decode(out); err != nil {
		return fmt.Errorf("Could not parse Spotify response for %s: %w", call.Path, err)
	}
	return nil
}

// Builds URL query parameters from key-value pairs, omitting empty values
func Query(pairs ...string) url.Values {
	out := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if value := strings.TrimSpace(pairs[i+1]); value != "" {
			out.Set(pairs[i], value)
		}
	}
	return out
}

// Named Spotify entity with a display name and URI
type Named struct {
	Name string `json:"name"`
	URI  string `json:"uri"`
}

// Spotify catalog item such as a track, album, episode, show, or playlist
type Item struct {
	Kind     string  `json:"type"`
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	URI      string  `json:"uri"`
	Duration int     `json:"duration_ms"`
	Artists  []Named `json:"artists"`
	Album    *Named  `json:"album"`
	Show     *Named  `json:"show"`
	Owner    *struct {
		Name string `json:"display_name"`
	} `json:"owner"`
}

// Returns the item's creator name (artists, show, or playlist owner)
func (i Item) By() string {
	var names []string
	for _, artist := range i.Artists {
		if name := strings.TrimSpace(artist.Name); name != "" {
			names = append(names, name)
		}
	}
	switch {
	case len(names) > 0:
		return strings.Join(names, ", ")
	case i.Show != nil:
		return i.Show.Name
	case i.Owner != nil:
		return i.Owner.Name
	}
	return ""
}

// Formats the item as "<name> by <creator>" when creator info is available
func (i Item) Line() string {
	if by := i.By(); by != "" {
		return i.Name + " by " + by
	}
	return i.Name
}

// Spotify Connect playback device
type Device struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	Active     bool   `json:"is_active"`
	Private    bool   `json:"is_private_session"`
	Restricted bool   `json:"is_restricted"`
	// Volume percentage, or nil when the device does not report volume
	Volume  *int `json:"volume_percent"`
	Volumed bool `json:"supports_volume"`
}

// Current Spotify playback state
type Player struct {
	// True when an active Spotify Connect player session exists
	Active   bool   `json:"-"`
	Playing  bool   `json:"is_playing"`
	Progress int    `json:"progress_ms"`
	Shuffle  bool   `json:"shuffle_state"`
	Repeat   string `json:"repeat_state"`
	Device   Device `json:"device"`
	Item     *Item  `json:"item"`
	Context  *Named `json:"context"`
	// track, episode, ad, or unknown
	Kind string `json:"currently_playing_type"`
}

// Fetches the current playback state, returning an inactive Player when nothing is active
func (a *Accounts) Player(ctx context.Context, cfg *config.Config) (Player, error) {
	answer, err := a.Raw(ctx, cfg, Call{Path: "/me/player", Query: Query("additional_types", "track,episode")})
	if err != nil {
		return Player{}, err
	}
	var player Player
	if len(bytes.TrimSpace(answer.Body)) == 0 {
		return player, nil
	}
	if err := answer.Decode(&player); err != nil {
		return Player{}, err
	}
	player.Active = true
	return player, nil
}

// Lists available Spotify Connect devices for the account
func (a *Accounts) Devices(ctx context.Context, cfg *config.Config) ([]Device, error) {
	var listed struct {
		Devices []Device `json:"devices"`
	}
	err := a.Get(ctx, cfg, Call{Path: "/me/player/devices"}, &listed)
	return listed.Devices, err
}

// Fetches the currently playing item and queued items
func (a *Accounts) Queue(ctx context.Context, cfg *config.Config) (*Item, []Item, error) {
	var queued struct {
		Current *Item  `json:"currently_playing"`
		Queue   []Item `json:"queue"`
	}
	err := a.Get(ctx, cfg, Call{Path: "/me/player/queue"}, &queued)
	return queued.Current, queued.Queue, err
}

// Recently played track entry and playback timestamp
type Played struct {
	Item Item      `json:"track"`
	At   time.Time `json:"played_at"`
}

// Lists recently played tracks, newest first, up to limit entries
func (a *Accounts) Recent(ctx context.Context, cfg *config.Config, limit int) ([]Played, error) {
	var recent struct {
		Items []Played `json:"items"`
	}
	err := a.Get(ctx, cfg, Call{Path: "/me/player/recently-played", Query: Query("limit", fmt.Sprint(Limit(limit, 20, 50)))}, &recent)
	return recent.Items, err
}

// Supported Spotify catalog search types
var SearchKinds = []string{"track", "album", "artist", "playlist", "show", "episode", "audiobook"}

// Maximum results per search type allowed in Spotify Development Mode
const SearchMost = 10

// Searches the Spotify catalog across kinds up to limit items per kind
func (a *Accounts) Search(ctx context.Context, cfg *config.Config, words string, kinds []string, limit int) ([]Item, error) {
	var found map[string]struct {
		Items []*Item `json:"items"`
	}
	err := a.Get(ctx, cfg, Call{Path: "/search", Query: Query("q", words, "type", strings.Join(kinds, ","),
		"limit", fmt.Sprint(Limit(limit, 5, SearchMost)))}, &found)
	if err != nil {
		return nil, err
	}
	var out []Item
	for _, kind := range kinds {
		for _, item := range found[kind+"s"].Items {
			if item != nil {
				out = append(out, *item)
			}
		}
	}
	return out, nil
}

// Playlist summary returned by Spotify playlist listings
type Playlist struct {
	Item
	Public bool `json:"public"`
	// Item count reported under "items", or under "tracks" in older API responses
	Items, Tracks *struct {
		Total int `json:"total"`
	}
}

// Returns the number of items in the playlist
func (p Playlist) Total() int {
	switch {
	case p.Items != nil:
		return p.Items.Total
	case p.Tracks != nil:
		return p.Tracks.Total
	}
	return 0
}

// Unmarshals a playlist entry, capturing item counts from either "items" or "tracks"
func (p *Playlist) UnmarshalJSON(data []byte) error {
	var item Item
	if err := json.Unmarshal(data, &item); err != nil {
		return err
	}
	var rest struct {
		Public bool `json:"public"`
		Items  *struct {
			Total int `json:"total"`
		} `json:"items"`
		Tracks *struct {
			Total int `json:"total"`
		} `json:"tracks"`
	}
	if err := json.Unmarshal(data, &rest); err != nil {
		return err
	}
	p.Item, p.Public, p.Items, p.Tracks = item, rest.Public, rest.Items, rest.Tracks
	return nil
}

// Lists the user's playlists starting at offset up to limit entries
func (a *Accounts) Playlists(ctx context.Context, cfg *config.Config, limit, offset int) ([]Playlist, error) {
	var listed struct {
		Items []*Playlist `json:"items"`
	}
	err := a.Get(ctx, cfg, Call{Path: "/me/playlists", Query: Query("limit", fmt.Sprint(Limit(limit, 20, 50)), "offset", fmt.Sprint(max(offset, 0)))},
		&listed)
	var out []Playlist
	for _, playlist := range listed.Items {
		if playlist != nil {
			out = append(out, *playlist)
		}
	}
	return out, err
}

// Clamps limit to [1, most], substituting def when limit is not positive
func Limit(limit, def, most int) int {
	if limit <= 0 {
		limit = def
	}
	return min(max(limit, 1), most)
}

// Playback start or resume request options
type Play struct {
	URIs     []string
	Context  string
	Offset   any
	Position *int
	Device   string
}

// Starts or resumes playback. Standalone track URIs play in their album context with additional tracks queued
func (a *Accounts) Play(ctx context.Context, cfg *config.Config, play Play) (Answer, map[string]any, error) {
	device := Query("device_id", play.Device)
	if len(play.URIs) > 0 && play.Context == "" && strings.HasPrefix(play.URIs[0], "spotify:track:") {
		id, err := ID(play.URIs[0], "track")
		if err != nil {
			return Answer{}, nil, err
		}
		var track Item
		if err := a.Get(ctx, cfg, Call{Path: "/tracks/" + url.PathEscape(id), Query: Query("market", "from_token")}, &track); err != nil {
			return Answer{}, nil, err
		}
		if track.Album == nil || track.Album.URI == "" || track.URI == "" {
			return Answer{}, nil, fmt.Errorf("Spotify did not return an album for track %s, so it cannot be played.", play.URIs[0])
		}
		body := map[string]any{"context_uri": track.Album.URI, "offset": map[string]any{"uri": track.URI}}
		if play.Position != nil {
			body["position_ms"] = *play.Position
		}
		answer, err := a.Raw(ctx, cfg, Call{Method: http.MethodPut, Path: "/me/player/play", Query: device, Body: body})
		if err != nil {
			return Answer{}, nil, err
		}
		for _, uri := range play.URIs[1:] {
			if _, err := a.Enqueue(ctx, cfg, uri, play.Device); err != nil {
				return Answer{}, nil, err
			}
		}
		return answer, map[string]any{"started": track.URI, "context_uri": track.Album.URI, "queued": play.URIs[1:], "track": track.Line()}, nil
	}
	body := map[string]any{}
	if play.Context != "" {
		body["context_uri"] = play.Context
	}
	if len(play.URIs) > 0 {
		body["uris"] = play.URIs
	}
	if play.Offset != nil {
		body["offset"] = play.Offset
	}
	if play.Position != nil {
		body["position_ms"] = *play.Position
	}
	var sent any
	if len(body) > 0 {
		sent = body
	}
	answer, err := a.Raw(ctx, cfg, Call{Method: http.MethodPut, Path: "/me/player/play", Query: device, Body: sent})
	return answer, nil, err
}

// Pauses playback on device (or the active device when empty)
func (a *Accounts) Pause(ctx context.Context, cfg *config.Config, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPut, Path: "/me/player/pause", Query: Query("device_id", device)})
}

// Skips to the next item
func (a *Accounts) Next(ctx context.Context, cfg *config.Config, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPost, Path: "/me/player/next", Query: Query("device_id", device)})
}

// Skips to the previous item
func (a *Accounts) Previous(ctx context.Context, cfg *config.Config, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPost, Path: "/me/player/previous", Query: Query("device_id", device)})
}

// Seeks to position milliseconds in the active item
func (a *Accounts) Seek(ctx context.Context, cfg *config.Config, position int, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPut, Path: "/me/player/seek", Query: Query("position_ms", fmt.Sprint(max(position, 0)),
		"device_id", device)})
}

// Sets device volume between 0 and 100 percent
func (a *Accounts) Volume(ctx context.Context, cfg *config.Config, percent int, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPut, Path: "/me/player/volume", Query: Query("volume_percent", fmt.Sprint(min(max(percent, 0), 100)),
		"device_id", device)})
}

// Enables or disables shuffle playback
func (a *Accounts) Shuffle(ctx context.Context, cfg *config.Config, on bool, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPut, Path: "/me/player/shuffle", Query: Query("state", fmt.Sprint(on), "device_id", device)})
}

// Supported Spotify repeat modes
var RepeatStates = []string{"off", "track", "context"}

// Sets repeat mode to off, track, or context
func (a *Accounts) Repeat(ctx context.Context, cfg *config.Config, state, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPut, Path: "/me/player/repeat", Query: Query("state", state, "device_id", device)})
}

// Transfers playback to device and optionally starts playing immediately
func (a *Accounts) Transfer(ctx context.Context, cfg *config.Config, device string, play bool) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPut, Path: "/me/player", Body: map[string]any{"device_ids": []string{device}, "play": play}})
}

// Appends uri to the playback queue
func (a *Accounts) Enqueue(ctx context.Context, cfg *config.Config, uri, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPost, Path: "/me/player/queue", Query: Query("uri", uri, "device_id", device)})
}
