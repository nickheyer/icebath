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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	spotifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest wait Spotify may ask for that a call waits out by itself before it tries once more. A longer one is said to the caller
const shortWait = 10 * time.Second

// One request of the Web API: the method, GET when empty, the path below the API's address, its query and the body sent as JSON
type Call struct {
	Method string
	Path   string
	Query  url.Values
	Body   any
}

// What Spotify answered a request that went through
type Answer struct {
	Status int
	// The body, nil for an answer with nothing in it
	Body []byte
	// It is JSON
	JSON bool
}

// The answer as the tools hand it on: its JSON as it came, a mark of success for an answer with nothing in it, its text for any other
func (a Answer) Value() any {
	switch {
	case len(bytes.TrimSpace(a.Body)) == 0:
		return map[string]any{"success": true, "status_code": a.Status, "empty": true}
	case a.JSON && json.Valid(a.Body):
		return json.RawMessage(a.Body)
	}
	return map[string]any{"success": true, "text": strings.ToValidUTF8(string(a.Body), "�")}
}

// Reads the answer's JSON into out. An answer with nothing in it leaves out as it was
func (a Answer) Decode(out any) error {
	if len(bytes.TrimSpace(a.Body)) == 0 {
		return nil
	}
	return json.Unmarshal(a.Body, out)
}

// A request of the Web API that Spotify refused, in words a user reads
type Failure struct {
	Status int
	// What went wrong and what to do, sentences
	Message string
	// What Spotify said, as it said it, and the word it named the failure by, empty when it named none
	Detail, Reason string
	Path           string
	// Wait Spotify asked for before the next request, zero for none
	Wait time.Duration
	// How the call ended, one of Outcomes
	Outcome string
}

func (f *Failure) Error() string { return f.Message }

// Address the settings say the Web API answers at
func apiBase(cfg *config.Config) string {
	return strings.TrimRight(cmp.Or(strings.TrimSpace(cfg.GetString(spotifyconfig.APIBase)), spotifyconfig.DefaultAPI), "/")
}

// What Spotify said in a failed answer: the message and reason of its error object, the text of an error that is only text, otherwise the
// answer as text when it is short and no page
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

// Calls the Web API on the sign-in of the profile: renewed first when it is about to expire, renewed and tried once more when Spotify refuses
// the token, tried once more after a short wait Spotify asks for and after an answer of a gateway in trouble. A refusal is a *Failure, a
// profile with no sign-in a *credentials.AuthError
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

// Sends one request with the access token of the sign-in, through the proxy of the profile
func send(ctx context.Context, cfg *config.Config, signin Signin, call Call) (*web.Response, error) {
	base, shown := web.Address(cfg, spotifyconfig.APIBase, spotifyconfig.DefaultAPI)
	return web.Send(ctx, cfg, web.Request{Method: cmp.Or(call.Method, http.MethodGet), URL: base + call.Path, Query: call.Query,
		Header: map[string]string{"Authorization": cmp.Or(signin.Type, "Bearer") + " " + signin.Access}, Body: call.Body,
		Timeout: cfg.GetDuration(spotifyconfig.Timeout), Base: base, Shown: shown})
}

// What a refused request comes to in words a user reads, by its status, what Spotify said and whether it was one of the player
func failure(path string, response *web.Response) *Failure {
	detail, reason := said(response.Body)
	f := &Failure{Status: response.Status, Detail: detail, Reason: reason, Path: path, Outcome: Refusal}
	player := strings.HasPrefix(path, "/me/player")
	lower := strings.ToLower(detail)
	saying := ""
	if detail != "" {
		saying = " Spotify said: " + strs.Full(detail)
	}
	switch {
	case response.Status == http.StatusUnauthorized:
		f.Message, f.Outcome = "Spotify refused this profile's sign-in. Sign in to Spotify again in /spotify.", SignedOut
	case reason == "PREMIUM_REQUIRED" || response.Status == http.StatusForbidden && player && !strings.Contains(lower, "scope"):
		f.Message = "Spotify refused to control playback. Playing music from icebath needs Spotify Premium and an active Spotify Connect " +
			"device: open Spotify on a phone, computer or speaker." + saying
		f.Outcome = Premium
	case reason == "NO_ACTIVE_DEVICE" || response.Status == http.StatusNotFound && player:
		f.Message = "Spotify has no active device to play on. Open Spotify on a phone, computer or speaker and start playing there, or " +
			"move playback to one of the account's devices."
		f.Outcome = NoDevice
	case response.Status == http.StatusForbidden && (strings.Contains(lower, "scope") || strings.Contains(lower, "permission")):
		f.Message = "Spotify refused the request because the sign-in does not allow it. Sign in to Spotify again in /spotify so icebath " +
			"gets the permissions it asks for." + saying
	case response.Status == http.StatusForbidden && (strings.Contains(lower, "registered") || strings.Contains(lower, "developer")):
		f.Message = "Spotify refused the request because this account is not allowed to use the Client ID's app. Add the account under User " +
			"Management for the app at " + spotifyconfig.Dashboard + "." + saying
	case response.Status == http.StatusForbidden:
		f.Message = "Spotify refused the request. The account may not be allowed to do this." + saying
	case response.Status == http.StatusNotFound:
		f.Message = "Spotify found nothing there. Check the id, URI or address." + saying
	case response.Status == http.StatusTooManyRequests:
		f.Outcome = Limited
		wait, _ := httpx.RetryAfter(response.Header.Get("Retry-After"))
		f.Wait = wait
		if shown := wait.Round(time.Second); shown > 0 {
			f.Message = "Spotify is limiting how often icebath may ask. Try again in " + strs.Span(shown) + "."
		} else {
			f.Message = "Spotify is limiting how often icebath may ask. Try again in a little while."
		}
	case response.Status >= http.StatusInternalServerError:
		f.Message = fmt.Sprintf("Spotify could not answer just now, with HTTP status %d. Try again in a little while.", response.Status)
		f.Outcome = Unreached
	case detail != "":
		f.Message = "Spotify refused the request: " + strs.Full(detail)
	default:
		f.Message = fmt.Sprintf("Spotify refused the request, with HTTP status %d.", response.Status)
	}
	return f
}

// Calls the Web API and reads its JSON into out
func (a *Accounts) Get(ctx context.Context, cfg *config.Config, call Call, out any) error {
	answer, err := a.Raw(ctx, cfg, call)
	if err != nil {
		return err
	}
	if err := answer.Decode(out); err != nil {
		return fmt.Errorf("Spotify's answer to %s is unreadable: %w", call.Path, err)
	}
	return nil
}

// Parameters of a request from pairs of name and value, those whose value is empty left out
func Query(pairs ...string) url.Values {
	out := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if value := strings.TrimSpace(pairs[i+1]); value != "" {
			out.Set(pairs[i], value)
		}
	}
	return out
}

// Something Spotify names, such as an artist or a show
type Named struct {
	Name string `json:"name"`
	URI  string `json:"uri"`
}

// A track or an episode, or anything else Spotify lists, as far as icebath shows it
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

// Who made it: the artists of a track or an album, the show of an episode, the owner of a playlist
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

// The item as a user reads it: its name and who made it
func (i Item) Line() string {
	if by := i.By(); by != "" {
		return i.Name + " by " + by
	}
	return i.Name
}

// A Spotify Connect device of the account
type Device struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	Active     bool   `json:"is_active"`
	Private    bool   `json:"is_private_session"`
	Restricted bool   `json:"is_restricted"`
	// Volume in percent, nil for a device that does not say
	Volume  *int `json:"volume_percent"`
	Volumed bool `json:"supports_volume"`
}

// What plays on the account
type Player struct {
	// A player session exists: Spotify is open on a device
	Active   bool   `json:"-"`
	Playing  bool   `json:"is_playing"`
	Progress int    `json:"progress_ms"`
	Shuffle  bool   `json:"shuffle_state"`
	Repeat   string `json:"repeat_state"`
	Device   Device `json:"device"`
	Item     *Item  `json:"item"`
	Context  *Named `json:"context"`
	// track, episode, ad or unknown
	Kind string `json:"currently_playing_type"`
}

// What plays on the account now, an inactive player when Spotify is open nowhere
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

// The Spotify Connect devices of the account
func (a *Accounts) Devices(ctx context.Context, cfg *config.Config) ([]Device, error) {
	var listed struct {
		Devices []Device `json:"devices"`
	}
	err := a.Get(ctx, cfg, Call{Path: "/me/player/devices"}, &listed)
	return listed.Devices, err
}

// What plays and what is queued after it
func (a *Accounts) Queue(ctx context.Context, cfg *config.Config) (*Item, []Item, error) {
	var queued struct {
		Current *Item  `json:"currently_playing"`
		Queue   []Item `json:"queue"`
	}
	err := a.Get(ctx, cfg, Call{Path: "/me/player/queue"}, &queued)
	return queued.Current, queued.Queue, err
}

// A track played lately and when
type Played struct {
	Item Item      `json:"track"`
	At   time.Time `json:"played_at"`
}

// The tracks played lately, newest first, at most limit of them
func (a *Accounts) Recent(ctx context.Context, cfg *config.Config, limit int) ([]Played, error) {
	var recent struct {
		Items []Played `json:"items"`
	}
	err := a.Get(ctx, cfg, Call{Path: "/me/player/recently-played", Query: Query("limit", fmt.Sprint(Limit(limit, 20, 50)))}, &recent)
	return recent.Items, err
}

// Kinds the catalog is searched for, as Spotify names them
var SearchKinds = []string{"track", "album", "artist", "playlist", "show", "episode", "audiobook"}

// Most results one search gives of each kind, as Spotify allows apps in Development Mode
const SearchMost = 10

// What a search found, of each kind asked for in order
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

// A playlist of the account as a list shows it
type Playlist struct {
	Item
	Public bool `json:"public"`
	// Count of what is in it, as Spotify says under items, or under tracks as it said before
	Items, Tracks *struct {
		Total int `json:"total"`
	}
}

// Count of what is in the playlist
func (p Playlist) Total() int {
	switch {
	case p.Items != nil:
		return p.Items.Total
	case p.Tracks != nil:
		return p.Tracks.Total
	}
	return 0
}

// Reads a playlist from its JSON, its count under items or under tracks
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

// The playlists of the account, at most limit of them from the first at offset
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

// A limit within 1 and most, the default for none
func Limit(limit, def, most int) int {
	if limit <= 0 {
		limit = def
	}
	return min(max(limit, 1), most)
}

// What starts playback: the URIs of tracks to play, or the URI of an album, a playlist, an artist or a show, the item of it to start at and
// where in the first item, on the device named, the active one when empty
type Play struct {
	URIs     []string
	Context  string
	Offset   any
	Position *int
	Device   string
}

// Starts or resumes playback. Tracks named alone play in their album: the first started there, the rest queued after it, so playback goes
// on past them as it does in the album, with what was started and queued said beside the answer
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
			return Answer{}, nil, fmt.Errorf("Spotify did not say which album the track %s is on, so it can't be played.", play.URIs[0])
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

// Pauses playback on the device, the active one when empty
func (a *Accounts) Pause(ctx context.Context, cfg *config.Config, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPut, Path: "/me/player/pause", Query: Query("device_id", device)})
}

// Skips to the next item
func (a *Accounts) Next(ctx context.Context, cfg *config.Config, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPost, Path: "/me/player/next", Query: Query("device_id", device)})
}

// Goes back to the item before
func (a *Accounts) Previous(ctx context.Context, cfg *config.Config, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPost, Path: "/me/player/previous", Query: Query("device_id", device)})
}

// Moves to a point of the item playing, in milliseconds from its start
func (a *Accounts) Seek(ctx context.Context, cfg *config.Config, position int, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPut, Path: "/me/player/seek", Query: Query("position_ms", fmt.Sprint(max(position, 0)),
		"device_id", device)})
}

// Sets the volume, in percent from 0 to 100
func (a *Accounts) Volume(ctx context.Context, cfg *config.Config, percent int, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPut, Path: "/me/player/volume", Query: Query("volume_percent", fmt.Sprint(min(max(percent, 0), 100)),
		"device_id", device)})
}

// Turns shuffle on or off
func (a *Accounts) Shuffle(ctx context.Context, cfg *config.Config, on bool, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPut, Path: "/me/player/shuffle", Query: Query("state", fmt.Sprint(on), "device_id", device)})
}

// Ways playback repeats, as Spotify names them
var RepeatStates = []string{"off", "track", "context"}

// Sets how playback repeats: off, the track, or the album or playlist
func (a *Accounts) Repeat(ctx context.Context, cfg *config.Config, state, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPut, Path: "/me/player/repeat", Query: Query("state", state, "device_id", device)})
}

// Moves playback to the device, playing there at once when play says so
func (a *Accounts) Transfer(ctx context.Context, cfg *config.Config, device string, play bool) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPut, Path: "/me/player", Body: map[string]any{"device_ids": []string{device}, "play": play}})
}

// Adds an item to the queue
func (a *Accounts) Enqueue(ctx context.Context, cfg *config.Config, uri, device string) (Answer, error) {
	return a.Raw(ctx, cfg, Call{Method: http.MethodPost, Path: "/me/player/queue", Query: Query("uri", uri, "device_id", device)})
}
