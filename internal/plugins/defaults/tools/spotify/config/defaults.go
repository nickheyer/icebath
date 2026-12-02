package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// Permissions a sign-in may ask for, the ones of the tools first
var scopes = config.Options(
	config.Option{Value: "user-modify-playback-state", Title: "Control playback",
		About: "Play, pause, skip, seek, set the volume and move it to a device"},
	config.Option{Value: "user-read-playback-state", Title: "See playback", About: "What plays, on which device, and the devices of the account"},
	config.Option{Value: "user-read-currently-playing", Title: "See what plays", About: "The track or episode playing now"},
	config.Option{Value: "user-read-recently-played", Title: "See recent plays", About: "The tracks played lately"},
	config.Option{Value: "playlist-read-private", Title: "Read private playlists", About: "Playlists only you see"},
	config.Option{Value: "playlist-read-collaborative", Title: "Read shared playlists", About: "Playlists you and others add to"},
	config.Option{Value: "playlist-modify-public", Title: "Change public playlists", About: "Make public playlists, add to them and take from them"},
	config.Option{Value: "playlist-modify-private", Title: "Change private playlists", About: "Make private playlists, add to them and take from them"},
	config.Option{Value: "user-library-read", Title: "Read your library", About: "Saved tracks, albums, episodes, shows and audiobooks"},
	config.Option{Value: "user-library-modify", Title: "Change your library", About: "Save and remove tracks, albums, episodes, shows and audiobooks"},
	config.Option{Value: "user-read-playback-position", Title: "Episode positions", About: "Where you stopped in each episode"},
	config.Option{Value: "user-follow-read", Title: "See who you follow", About: "The artists and people you follow"},
	config.Option{Value: "user-follow-modify", Title: "Follow and unfollow", About: "Follow artists and people, and stop following them"},
	config.Option{Value: "user-top-read", Title: "See your top items", About: "The artists and tracks you play most"},
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Spotify",
		About:  "Play and find music on your Spotify account",
		Order:  125,
		Settings: []config.Setting{
			{Key: ClientID, Title: "Client ID", About: "The Client ID of the Spotify app you made for icebath.",
				Help:    "Make an app at developer.spotify.com/dashboard with the Redirect address below and Web API checked, then copy its Client ID.",
				Default: "", Env: []string{ClientIDEnv, "SPOTIFY_CLIENT_ID"}},
			{Key: Redirect, Title: "Redirect address", About: "Where Spotify sends your browser back to once you allow icebath.",
				Help: "Add it to your Spotify app exactly. If the dashboard refuses http, use https://127.0.0.1:43827/spotify/callback, " +
					"which your browser warns of once.",
				Default: DefaultRedirect, Env: []string{RedirectEnv, "SPOTIFY_REDIRECT_URI"}, Starts: []string{"http://", "https://"}},
			{Key: Scopes, Title: "Permissions asked", About: "What icebath asks Spotify to let it do with your account.",
				Help: "A change takes hold the next time you sign in.", Default: DefaultScopes, Options: scopes, Advanced: true},
			{Key: SigninTimeout, Title: "Sign-in wait", About: "How long a sign-in waits for your browser to come back.", Default: 3 * time.Minute,
				Min: config.Bound(30 * time.Second), Advanced: true},
			{Key: Timeout, Title: "Request time limit", About: "How long one request to Spotify may take.", Default: 30 * time.Second,
				Min: config.Bound(5 * time.Second), Advanced: true},
			{Key: APIBase, Title: "Web API address", About: "Where the Web API of Spotify answers.", Default: DefaultAPI, Env: []string{APIBaseEnv},
				Starts: []string{"https://", "http://"}, Advanced: true},
			{Key: AccountsBase, Title: "Accounts address", About: "Where Spotify signs you in and renews the sign-in.", Default: DefaultAccounts,
				Env: []string{AccountsBaseEnv}, Starts: []string{"https://", "http://"}, Advanced: true},
		},
	}})
}
