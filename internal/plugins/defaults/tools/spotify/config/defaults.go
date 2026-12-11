package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// OAuth scopes available for sign-in, starting with those used by the tools
var scopes = config.Options(
	config.Option{Value: "user-modify-playback-state", Title: "Control playback",
		About: "Play, pause, skip, seek, adjust volume, and switch devices"},
	config.Option{Value: "user-read-playback-state", Title: "Playback status", About: "Read playback status and available devices"},
	config.Option{Value: "user-read-currently-playing", Title: "Current track", About: "Read the current track or episode"},
	config.Option{Value: "user-read-recently-played", Title: "Recent tracks", About: "Read recently played tracks"},
	config.Option{Value: "playlist-read-private", Title: "Private playlists", About: "Read private playlists"},
	config.Option{Value: "playlist-read-collaborative", Title: "Shared playlists", About: "Read collaborative playlists"},
	config.Option{Value: "playlist-modify-public", Title: "Edit public playlists", About: "Create and edit public playlists"},
	config.Option{Value: "playlist-modify-private", Title: "Edit private playlists", About: "Create and edit private playlists"},
	config.Option{Value: "user-library-read", Title: "Read library", About: "Saved tracks, albums, episodes, shows and audiobooks"},
	config.Option{Value: "user-library-modify", Title: "Edit library", About: "Save and remove tracks, albums, episodes, shows and audiobooks"},
	config.Option{Value: "user-read-playback-position", Title: "Episode positions", About: "Read saved playback positions"},
	config.Option{Value: "user-follow-read", Title: "Read follows", About: "The artists and people you follow"},
	config.Option{Value: "user-follow-modify", Title: "Manage follows", About: "Follow or unfollow artists and users"},
	config.Option{Value: "user-top-read", Title: "Top artists and tracks", About: "The artists and tracks you play most"},
)

func Register(cfg *config.Config) {
	// The Spotify sign-in (account.Folder/account.File) holds the access and refresh tokens.
	cfg.Register(config.Credentials{Files: []config.CredentialFile{{Path: "spotify/auth.json"}}})
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Spotify",
		About:  "Play and find music on your Spotify account",
		Order:  125,
		Settings: []config.Setting{
			{Key: ClientID, Title: "Client ID", About: "Spotify app Client ID.",
				Help:    "From developer.spotify.com/dashboard with Web API enabled.",
				Default: "", Env: []string{ClientIDEnv, "SPOTIFY_CLIENT_ID"}},
			{Key: Redirect, Title: "Redirect address", About: "Callback URL registered in your Spotify app.",
				Help:    "Must match your Spotify app redirect URI exactly.",
				Default: DefaultRedirect, Env: []string{RedirectEnv, "SPOTIFY_REDIRECT_URI"}, Starts: []string{"http://", "https://"}},
			{Key: Scopes, Title: "Permissions", About: "Spotify permissions to request at sign-in.",
				Help: "Changes apply at the next sign-in.", Default: DefaultScopes, Options: scopes, Advanced: true},
			{Key: SigninTimeout, Title: "Sign-in timeout", About: "Maximum time to complete browser sign-in.", Default: 3 * time.Minute,
				Min: config.Bound(30 * time.Second), Advanced: true},
			{Key: Timeout, Title: "Request timeout", About: "Maximum time for a Spotify API request.", Default: 30 * time.Second,
				Min: config.Bound(5 * time.Second), Advanced: true},
			{Key: APIBase, Title: "Web API address", About: "Spotify Web API base URL.", Default: DefaultAPI, Env: []string{APIBaseEnv},
				Starts: []string{"https://", "http://"}, Advanced: true},
			{Key: AccountsBase, Title: "Accounts address", About: "Spotify authentication base URL.", Default: DefaultAccounts,
				Env: []string{AccountsBaseEnv}, Starts: []string{"https://", "http://"}, Advanced: true},
		},
	}})
}
