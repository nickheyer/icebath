package config

import toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"

const (
	Key           = toolsconfig.Key + ".spotify"
	ClientID      = Key + ".client_id"
	Redirect      = Key + ".redirect_uri"
	Scopes        = Key + ".scopes"
	SigninTimeout = Key + ".signin_timeout"
	Timeout       = Key + ".timeout"
	APIBase       = Key + ".api_base_url"
	AccountsBase  = Key + ".accounts_base_url"
)

// Variables the settings are also read from, the first set winning over the file
const (
	ClientIDEnv     = "ICEBATH_SPOTIFY_CLIENT_ID"
	RedirectEnv     = "ICEBATH_SPOTIFY_REDIRECT_URI"
	APIBaseEnv      = "ICEBATH_SPOTIFY_API_BASE_URL"
	AccountsBaseEnv = "ICEBATH_SPOTIFY_ACCOUNTS_BASE_URL"
)

// Addresses of Spotify: where the browser comes back to by default, the Web API, the sign-in, the page apps are made on, and the page of
// a person's account where the access given to an app is taken back
const (
	DefaultRedirect = "http://127.0.0.1:43827/spotify/callback"
	DefaultAPI      = "https://api.spotify.com/v1"
	DefaultAccounts = "https://accounts.spotify.com"
	Dashboard       = "https://developer.spotify.com/dashboard"
	Apps            = "https://www.spotify.com/account/apps/"
)

// Permissions the Spotify tools use, each as Spotify names it, which a sign-in asks for unless the settings name others
var DefaultScopes = []string{"user-modify-playback-state", "user-read-playback-state", "user-read-currently-playing", "user-read-recently-played",
	"playlist-read-private", "playlist-read-collaborative", "playlist-modify-public", "playlist-modify-private", "user-library-read",
	"user-library-modify"}
