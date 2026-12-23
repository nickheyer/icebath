package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	spotifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Slash command name for Spotify control
const Command = "spotify"

// Dispatches /spotify commands for sessions, the UI, and the RPC service
type Verbs struct {
	config   *config.Config
	accounts *account.Accounts
}

// Caller context for a /spotify command; Limited restricts callers to read-only verbs
type From struct {
	Profile string
	Limited bool
	// Call is the slash call the words came in, which a sign-in asks to open its link in the caller's client. It is nil for words sent
	// through SpotifyService.Command, whose answer carries the link in its text.
	Call *slash.Call
}

// Help text for /spotify
const guide = "**/spotify**: control Spotify playback.\n" +
	"\n" +
	"  `status`                 Show sign-in and playback status\n" +
	"  `playing`                Show the current track and device\n" +
	"  `play [what]`            Resume or play by name, URI or URL (supports --type album, playlist or artist)\n" +
	"  `pause`, `toggle`        Pause or toggle playback\n" +
	"  `next`, `previous`       Skip to the next or previous track\n" +
	"  `volume [n|+n|-n]`       Show or adjust volume as a percentage\n" +
	"  `shuffle [on|off]`       Set shuffle, or toggle it with no argument\n" +
	"  `repeat [off|track|context]`  Show or set repeat mode\n" +
	"  `seek <time>`            Seek to 1:30, or skip forward or back with +15 or -15 seconds\n" +
	"  `devices`                List available devices\n" +
	"  `transfer <device>`      Move playback to a named device; --play starts playback there\n" +
	"  `queue [add <what>]`     Show the queue or add a track or episode\n" +
	"  `search <words>`         Search tracks (supports --type album and other types, and --limit n)\n" +
	"  `recent [n]`             Show recently played tracks\n" +
	"  `playlists [n]`          List your playlists\n" +
	"  `signin [address]`       Sign in, or submit the final redirect URL from your browser\n" +
	"  `signout`                Sign out of this profile\n" +
	"\n" +
	"Playback requires Spotify Premium and Spotify open on a phone, computer or speaker."

// Defines a /spotify subcommand
type verb struct {
	name    string
	aliases []string
	usage   string
	// Space-separated boolean flags and value options
	flags, values string
	// Allows restricted chat callers to run this subcommand
	reads bool
	run   func(c *call) (string, error)
}

// Parsed invocation state for a /spotify subcommand
type call struct {
	ctx  context.Context
	from From
	cfg  *config.Config
	slash.Given
}

// Returns the ordered list of /spotify subcommands
func (v *Verbs) verbs() []verb {
	return []verb{
		{name: "status", usage: "status", reads: true, run: v.status},
		{name: "playing", aliases: []string{"now", "np", "what"}, usage: "playing", reads: true, run: v.playing},
		{name: "play", aliases: []string{"resume"}, usage: "play [what] [--type album|playlist|artist|show|episode|track] [--device <name>]",
			values: "type device", run: v.play},
		{name: "pause", aliases: []string{"stop"}, usage: "pause [--device <name>]", values: "device", run: v.control("pause")},
		{name: "toggle", usage: "toggle [--device <name>]", values: "device", run: v.control("toggle")},
		{name: "next", aliases: []string{"skip"}, usage: "next [--device <name>]", values: "device", run: v.control("next")},
		{name: "previous", aliases: []string{"prev", "back"}, usage: "previous [--device <name>]", values: "device", run: v.control("previous")},
		{name: "volume", aliases: []string{"vol"}, usage: "volume [n|+n|-n] [--device <name>]", values: "device", run: v.control("volume")},
		{name: "shuffle", usage: "shuffle [on|off] [--device <name>]", values: "device", run: v.control("shuffle")},
		{name: "repeat", usage: "repeat [off|track|context] [--device <name>]", values: "device", run: v.control("repeat")},
		{name: "seek", usage: "seek <time> [--device <name>]", values: "device", run: v.control("seek")},
		{name: "devices", reads: true, usage: "devices", run: v.devices},
		{name: "transfer", aliases: []string{"move"}, usage: "transfer <device> [--play]", flags: "play", run: v.transfer},
		{name: "queue", reads: true, usage: "queue [add <what>]", run: v.queue},
		{name: "search", aliases: []string{"find"}, reads: true,
			usage: "search <words> [--type track|album|artist|playlist|show|episode|audiobook] [--limit n]", values: "type limit", run: v.search},
		{name: "recent", reads: true, usage: "recent [n]", run: v.recent},
		{name: "playlists", reads: true, usage: "playlists [n]", run: v.playlists},
		{name: "signin", aliases: []string{"login"}, usage: "signin [address your browser ended on]", run: v.signin},
		{name: "signout", aliases: []string{"logout"}, usage: "signout", run: v.signout},
		{name: "help", reads: true, usage: "help [verb]", run: func(c *call) (string, error) { return v.help(c.Words) }},
	}
}

// Finds a subcommand by name or alias
func (v *Verbs) find(name string) (verb, bool) {
	for _, found := range v.verbs() {
		if found.name == name || slices.Contains(found.aliases, name) {
			return found, true
		}
	}
	return verb{}, false
}

// Returns usage help for a subcommand or the full command list
func (v *Verbs) help(words []string) (string, error) {
	if len(words) == 0 {
		return guide, nil
	}
	found, ok := v.find(strings.ToLower(words[0]))
	if !ok {
		return "", fmt.Errorf("Unknown /spotify command %s. Run /spotify help for available commands.", strs.Typed(words[0]))
	}
	return "/spotify " + found.usage, nil
}

// Run reads the words given to /spotify and does what they say, defaulting to status when there are none.
func (v *Verbs) Run(ctx context.Context, from From, line string) (string, error) {
	cfg, err := v.config.Of(from.Profile)
	if err != nil {
		return "", err
	}
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	if len(words) == 0 {
		return v.status(&call{ctx: ctx, from: from, cfg: cfg})
	}
	name := strings.ToLower(words[0].Text)
	if slash.Helping(name) {
		name = "help"
	}
	found, ok := v.find(name)
	if !ok {
		return "", fmt.Errorf("Unknown /spotify command %s. Run /spotify help for available commands.", strs.Typed(words[0].Text))
	}
	if from.Limited && !found.reads {
		return "", errors.New("You may only read here: /spotify " + found.name + " changes this profile's Spotify account, which only its owner can do.")
	}
	if slash.Asked(words[1:], 0) {
		return "/spotify " + found.usage, nil
	}
	given, err := slash.Parse(Command, found.name, found.usage, slash.Options{Flags: found.flags, Values: found.values}, line, words[1:])
	if err != nil {
		return "", err
	}
	return found.run(&call{ctx: ctx, from: from, cfg: cfg, Given: given})
}

// Reports sign-in state, missing permissions, and current playback
func (v *Verbs) status(c *call) (string, error) {
	signin, found, err := v.accounts.Kept(c.cfg)
	if err != nil {
		return "", err
	}
	if !found {
		if why := account.Unready(c.cfg); why != "" {
			return "This profile is not signed in to Spotify. " + why, nil
		}
		return "This profile is not signed in to Spotify. Run /spotify signin to sign in.", nil
	}
	if signin.Refused != "" {
		return "Spotify rejected this profile's sign-in: " + strs.Full(signin.Refused) + " Run /spotify signin to sign in again.", nil
	}
	lines := []string{"Signed in to Spotify as " + cmp.Or(signin.Who(), "an unnamed account") + "."}
	if missing := account.Missing(signin); len(missing) > 0 {
		lines = append(lines, "Missing required permissions: "+strings.Join(missing, ", ")+". Run /spotify signin to grant them.")
	}
	playing, err := v.playing(c)
	if err != nil {
		playing = strs.Full(err.Error())
	}
	return strings.Join(append(lines, playing), "\n"), nil
}

// Returns the current playback summary
func (v *Verbs) playing(c *call) (string, error) {
	player, err := v.accounts.Player(c.ctx, c.cfg)
	if err != nil {
		return "", err
	}
	return nowPlaying(player), nil
}

// Formats player state as a user-facing summary
func nowPlaying(player account.Player) string {
	if !player.Active || player.Item == nil {
		return "Nothing is playing. Open Spotify on a phone, computer, or speaker to play."
	}
	state := "Playing"
	if !player.Playing {
		state = "Paused on"
	}
	line := state + " " + player.Item.Line()
	if player.Item.Duration > 0 {
		line += ", " + clock(player.Progress) + " of " + clock(player.Item.Duration)
	}
	if name := player.Device.Name; name != "" {
		line += ", on " + name
		if player.Device.Volume != nil {
			line += " at " + strconv.Itoa(*player.Device.Volume) + "%"
		}
	}
	line += "."
	var modes []string
	if player.Shuffle {
		modes = append(modes, "shuffle on")
	}
	switch player.Repeat {
	case "track":
		modes = append(modes, "repeating the track")
	case "context":
		modes = append(modes, "repeating the "+kindOf(player.Context))
	}
	if len(modes) > 0 {
		line += " " + strs.Capital(strings.Join(modes, ", ")) + "."
	}
	return line
}

// Extracts the context kind (album, playlist, artist, show) from a Spotify URI
func kindOf(from *account.Named) string {
	if from != nil {
		if fields := strings.Split(from.URI, ":"); len(fields) >= 3 {
			return fields[len(fields)-2]
		}
	}
	return "list"
}

// Formats milliseconds as m:ss or h:mm:ss
func clock(ms int) string {
	seconds := max(ms, 0) / 1000
	if seconds >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
	}
	return fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
}

// Wraps a playback control verb for slash command invocation
func (v *Verbs) control(verb string) func(c *call) (string, error) {
	return func(c *call) (string, error) {
		return v.Control(c.ctx, c.cfg, verb, c.Rest(0), c.Value("device"))
	}
}

// Executes a playback control action on device (or the active device when empty)
func (v *Verbs) Control(ctx context.Context, cfg *config.Config, verb, value, device string) (string, error) {
	value = strings.TrimSpace(value)
	id := ""
	// Resolved target device when a device name or ID is provided
	var named account.Device
	if device = strings.TrimSpace(device); device != "" {
		found, err := v.device(ctx, cfg, device)
		if err != nil {
			return "", err
		}
		named, id, device = found, found.ID, found.Name
	}
	on := ""
	if device != "" {
		on = " on " + device
	}
	a := v.accounts
	switch verb {
	case "play":
		return v.start(ctx, cfg, value, "", id, on)
	case "pause":
		if _, err := a.Pause(ctx, cfg, id); err != nil {
			return "", err
		}
		return "Paused" + on + ".", nil
	case "toggle":
		player, err := a.Player(ctx, cfg)
		if err != nil {
			return "", err
		}
		if player.Playing {
			if _, err := a.Pause(ctx, cfg, id); err != nil {
				return "", err
			}
			return "Paused" + on + ".", nil
		}
		if _, _, err := a.Play(ctx, cfg, account.Play{Device: id}); err != nil {
			return "", err
		}
		return "Playing" + on + ".", nil
	case "next", "previous":
		skip := a.Next
		if verb == "previous" {
			skip = a.Previous
		}
		if _, err := skip(ctx, cfg, id); err != nil {
			return "", err
		}
		return v.after(ctx, cfg, map[string]string{"next": "Skipped ahead", "previous": "Went back"}[verb]+on+"."), nil
	case "volume":
		return v.volume(ctx, cfg, value, named, on)
	case "shuffle":
		state := false
		switch strings.ToLower(value) {
		case "on", "true", "yes", "1":
			state = true
		case "off", "false", "no", "0":
		case "":
			player, err := a.Player(ctx, cfg)
			if err != nil {
				return "", err
			}
			state = !player.Shuffle
		default:
			return "", errors.New("Shuffle takes on or off.")
		}
		if _, err := a.Shuffle(ctx, cfg, state, id); err != nil {
			return "", err
		}
		return "Shuffle is " + strings.ToLower(strs.OnOff(state)) + on + ".", nil
	case "repeat":
		state := strings.ToLower(value)
		switch state {
		case "":
			player, err := a.Player(ctx, cfg)
			if err != nil {
				return "", err
			}
			state = map[string]string{"off": "context", "context": "track", "track": "off"}[cmp.Or(player.Repeat, "off")]
		case "all", "on", "album", "playlist":
			state = "context"
		case "one", "song":
			state = "track"
		case "none":
			state = "off"
		}
		if !slices.Contains(account.RepeatStates, state) {
			return "", errors.New("Repeat takes off, track or context.")
		}
		if _, err := a.Repeat(ctx, cfg, state, id); err != nil {
			return "", err
		}
		return map[string]string{"off": "Repeat is off.", "track": "Repeating the track.", "context": "Repeating the album or playlist."}[state], nil
	case "seek":
		return v.seek(ctx, cfg, value, id)
	case "transfer":
		if id == "" {
			return "", errors.New("Give the target device for playback. Run /spotify devices to list them.")
		}
		play := strings.EqualFold(value, "play")
		if _, err := a.Transfer(ctx, cfg, id, play); err != nil {
			return "", err
		}
		return "Playback moved to " + device + ".", nil
	}
	return "", fmt.Errorf("Unsupported Spotify control %s. Valid controls: play, pause, toggle, next, previous, volume, shuffle, repeat, seek, transfer.", verb)
}

// Waits briefly after skipping and appends the newly active track if available
func (v *Verbs) after(ctx context.Context, cfg *config.Config, said string) string {
	timer := time.NewTimer(400 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return said
	case <-timer.C:
	}
	player, err := v.accounts.Player(ctx, cfg)
	if err != nil || player.Item == nil {
		return said
	}
	return said + " Now: " + player.Item.Line() + "."
}

// Gets or sets device volume from an absolute percentage or relative +/- step
func (v *Verbs) volume(ctx context.Context, cfg *config.Config, value string, named account.Device, on string) (string, error) {
	value = strings.TrimSuffix(strings.TrimSpace(value), "%")
	if value == "" || strings.HasPrefix(value, "+") || strings.HasPrefix(value, "-") {
		device := named
		if device.ID == "" {
			player, err := v.accounts.Player(ctx, cfg)
			if err != nil {
				return "", err
			}
			device = player.Device
		}
		where := cmp.Or(device.Name, "the active device")
		if device.Volume == nil {
			if value == "" {
				return "", errors.New(strs.Capital(where) + " does not report volume.")
			}
			return "", errors.New(strs.Capital(where) + " does not report volume, so it cannot be adjusted relatively.")
		}
		if value == "" {
			return "Volume is " + strconv.Itoa(*device.Volume) + "% on " + where + ".", nil
		}
		step, err := strconv.Atoi(value)
		if err != nil {
			return "", errors.New("Volume takes a number from 0 to 100, or a relative step such as +10 or -10.")
		}
		value = strconv.Itoa(*device.Volume + step)
	}
	percent, err := strconv.Atoi(value)
	if err != nil {
		return "", errors.New("Volume takes a number from 0 to 100, or a relative step such as +10 or -10.")
	}
	percent = min(max(percent, 0), 100)
	if _, err := v.accounts.Volume(ctx, cfg, percent, named.ID); err != nil {
		return "", err
	}
	return "Volume is " + strconv.Itoa(percent) + "%" + on + ".", nil
}

// Seeks to an absolute m:ss or seconds timestamp, or +/- seconds offset
func (v *Verbs) seek(ctx context.Context, cfg *config.Config, value, id string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("Specify a target position, such as 1:30, 90, +15, or -15.")
	}
	step := strings.HasPrefix(value, "+") || strings.HasPrefix(value, "-")
	seconds := 0
	for _, part := range strings.Split(strings.TrimLeft(value, "+-"), ":") {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return "", errors.New("Specify a position as m:ss (1:30) or seconds (90, +15, -15).")
		}
		seconds = seconds*60 + n
	}
	position := seconds * 1000
	if step {
		player, err := v.accounts.Player(ctx, cfg)
		if err != nil {
			return "", err
		}
		if strings.HasPrefix(value, "-") {
			position = player.Progress - position
		} else {
			position = player.Progress + position
		}
	}
	position = max(position, 0)
	if _, err := v.accounts.Seek(ctx, cfg, position, id); err != nil {
		return "", err
	}
	return "Sought to " + clock(position) + ".", nil
}

// Resumes playback or starts playing a URI or search result
func (v *Verbs) start(ctx context.Context, cfg *config.Config, what, kind, id, on string) (string, error) {
	a := v.accounts
	if what == "" {
		if _, _, err := a.Play(ctx, cfg, account.Play{Device: id}); err != nil {
			return "", err
		}
		return v.after(ctx, cfg, "Playing"+on+"."), nil
	}
	uri, title := "", ""
	if account.Reference(what) {
		found, err := account.URI(what, "")
		if err != nil {
			return "", err
		}
		uri, title = found, found
	} else {
		kind = cmp.Or(kind, "track")
		if !slices.Contains(account.SearchKinds, kind) || kind == "audiobook" {
			return "", errors.New("Play accepts track, album, playlist, artist, show, or episode.")
		}
		found, err := a.Search(ctx, cfg, what, []string{kind}, 1)
		if err != nil {
			return "", err
		}
		if len(found) == 0 {
			return "", fmt.Errorf("Spotify could not find any %s matching %s.", kind, what)
		}
		uri, title = found[0].URI, found[0].Line()
	}
	play := account.Play{Device: id}
	switch {
	case strings.HasPrefix(uri, "spotify:track:"), strings.HasPrefix(uri, "spotify:episode:"):
		play.URIs = []string{uri}
	default:
		play.Context = uri
	}
	if _, _, err := a.Play(ctx, cfg, play); err != nil {
		return "", err
	}
	return "Playing " + title + on + ".", nil
}

func (v *Verbs) play(c *call) (string, error) {
	id, on := "", ""
	if name := c.Value("device"); name != "" {
		found, err := v.device(c.ctx, c.cfg, name)
		if err != nil {
			return "", err
		}
		id, on = found.ID, " on "+found.Name
	}
	return v.start(c.ctx, c.cfg, c.Rest(0), strings.ToLower(c.Value("type")), id, on)
}

// Resolves a device by exact ID, exact name, prefix, or substring match
func (v *Verbs) device(ctx context.Context, cfg *config.Config, name string) (account.Device, error) {
	devices, err := v.accounts.Devices(ctx, cfg)
	if err != nil {
		return account.Device{}, err
	}
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, match := range []func(d account.Device) bool{
		func(d account.Device) bool { return d.ID == name },
		func(d account.Device) bool { return strings.ToLower(d.Name) == lower },
		func(d account.Device) bool { return strings.HasPrefix(strings.ToLower(d.Name), lower) },
		func(d account.Device) bool { return strings.Contains(strings.ToLower(d.Name), lower) },
	} {
		if at := slices.IndexFunc(devices, match); at >= 0 {
			return devices[at], nil
		}
	}
	if len(devices) == 0 {
		return account.Device{}, errors.New("Spotify does not see any devices for this account. Open Spotify on a phone, computer, or speaker first.")
	}
	var names []string
	for _, d := range devices {
		names = append(names, d.Name)
	}
	return account.Device{}, fmt.Errorf("No device named %s found. Available devices: %s.", name, strs.And(names))
}

// Lists available Spotify Connect devices with type, active status, and volume
func (v *Verbs) devices(c *call) (string, error) {
	devices, err := v.accounts.Devices(c.ctx, c.cfg)
	if err != nil {
		return "", err
	}
	if len(devices) == 0 {
		return "Spotify does not see any devices for this account. Open Spotify on a phone, computer, or speaker.", nil
	}
	lines := []string{"Account devices:"}
	for _, d := range devices {
		line := "  " + d.Name + ", " + strings.ToLower(d.Type)
		if d.Active {
			line += ", active"
		}
		if d.Volume != nil {
			line += ", volume " + strconv.Itoa(*d.Volume) + "%"
		}
		if d.Restricted {
			line += ", restricted"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) transfer(c *call) (string, error) {
	name := c.Rest(0)
	if name == "" {
		return "", c.Wrong("Give the target device for playback. Run /spotify devices to list them.")
	}
	value := ""
	if c.Has("play") {
		value = "play"
	}
	return v.Control(c.ctx, c.cfg, "transfer", value, name)
}

// Displays the playback queue or enqueues a track or episode by URI, URL, or search query
func (v *Verbs) queue(c *call) (string, error) {
	if len(c.Words) > 0 && strings.EqualFold(c.Words[0], "add") {
		if c.from.Limited {
			return "", errors.New("You can only read here: adding to the queue changes this profile's Spotify account, which only its owner can do.")
		}
		what := c.Rest(1)
		if what == "" {
			return "", c.Wrong("Specify a track or episode by URI, URL, or name.")
		}
		uri, title := "", ""
		if account.Reference(what) {
			found, err := account.URI(what, "")
			if err != nil {
				return "", err
			}
			uri, title = found, found
		} else {
			found, err := v.accounts.Search(c.ctx, c.cfg, what, []string{"track"}, 1)
			if err != nil {
				return "", err
			}
			if len(found) == 0 {
				return "", fmt.Errorf("Spotify could not find any track matching %s.", what)
			}
			uri, title = found[0].URI, found[0].Line()
		}
		if _, err := v.accounts.Enqueue(c.ctx, c.cfg, uri, ""); err != nil {
			return "", err
		}
		return "Added " + title + " to the queue.", nil
	}
	current, queued, err := v.accounts.Queue(c.ctx, c.cfg)
	if err != nil {
		return "", err
	}
	if current == nil && len(queued) == 0 {
		return "Nothing is playing and the queue is empty.", nil
	}
	var lines []string
	if current != nil {
		lines = append(lines, "Now: "+current.Line())
	}
	for i, item := range queued {
		lines = append(lines, fmt.Sprintf("  %d. %s", i+1, item.Line()))
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) search(c *call) (string, error) {
	words := c.Rest(0)
	if words == "" {
		return "", c.Wrong("Specify a search query.")
	}
	kinds := []string{"track"}
	if kind := strings.ToLower(c.Value("type")); kind != "" {
		if !slices.Contains(account.SearchKinds, kind) {
			return "", c.Wrong("--type takes " + strs.Or(account.SearchKinds) + ".")
		}
		kinds = []string{kind}
	}
	limit := 5
	if text := c.Value("limit"); text != "" {
		n, err := strconv.Atoi(text)
		if err != nil || n < 1 {
			return "", c.Wrong("--limit takes a number from 1 to " + strconv.Itoa(account.SearchMost) + ".")
		}
		limit = n
	}
	found, err := v.accounts.Search(c.ctx, c.cfg, words, kinds, limit)
	if err != nil {
		return "", err
	}
	if len(found) == 0 {
		return "Spotify did not find any results for " + words + ".", nil
	}
	lines := []string{"Found on Spotify:"}
	for i, item := range found {
		lines = append(lines, fmt.Sprintf("  %d. %s  %s", i+1, item.Line(), item.URI))
	}
	return strings.Join(lines, "\n"), nil
}

// Parses an optional positive integer argument, falling back to def
func (c *call) count(def int) (int, error) {
	if len(c.Words) == 0 {
		return def, nil
	}
	n, err := strconv.Atoi(c.Words[0])
	if err != nil || n < 1 {
		return 0, c.Wrong("Provide a positive item count, such as 10.")
	}
	return n, nil
}

func (v *Verbs) recent(c *call) (string, error) {
	limit, err := c.count(10)
	if err != nil {
		return "", err
	}
	played, err := v.accounts.Recent(c.ctx, c.cfg, limit)
	if err != nil {
		return "", err
	}
	if len(played) == 0 {
		return "No recently played tracks.", nil
	}
	lines := []string{"Recently played:"}
	for _, p := range played {
		lines = append(lines, "  "+p.At.Local().Format("Jan 2 15:04")+"  "+p.Item.Line())
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) playlists(c *call) (string, error) {
	limit, err := c.count(20)
	if err != nil {
		return "", err
	}
	playlists, err := v.accounts.Playlists(c.ctx, c.cfg, limit, 0)
	if err != nil {
		return "", err
	}
	if len(playlists) == 0 {
		return "No playlists found on this account.", nil
	}
	lines := []string{"Account playlists:"}
	for _, p := range playlists {
		lines = append(lines, "  "+p.Name+", "+strs.Count(p.Total(), "item")+"  "+p.URI)
	}
	return strings.Join(lines, "\n"), nil
}

// Starts a browser sign-in flow or submits a pasted redirect URL to finish an active sign-in
func (v *Verbs) signin(c *call) (string, error) {
	// A sign-in saves the account's tokens for the agent's Spotify tool, so it is refused to a sender who may not lower a protection
	// (tools.GuardOf), and held for a client run through SpotifyService.Command as SignIn and Paste hold it.
	if why := tools.GuardOf(c.ctx); why != "" {
		return "", errors.New("A Spotify sign-in saves your account's tokens for the agent, so it was not started. " + why)
	}
	if err := server.Demand(c.ctx, server.CanLower, "/spotify signin"); err != nil {
		return "", err
	}
	if pasted := c.Rest(0); pasted != "" {
		s, ok := v.accounts.Signing(c.cfg.Profile(), "")
		if !ok {
			return "", errors.New("No Spotify sign-in is waiting for a redirect URL. Start a sign-in with /spotify signin.")
		}
		if err := s.Deliver(pasted); err != nil {
			return "", err
		}
		select {
		case <-s.Done():
		case <-c.ctx.Done():
			return "", c.ctx.Err()
		}
		signin, err := s.Result()
		if err != nil {
			return "", errors.New(account.Said(err))
		}
		return "Signed in to Spotify as " + cmp.Or(signin.Who(), "your account") + ".", nil
	}
	s, err := v.accounts.SignIn(c.cfg)
	if err != nil {
		return "", errors.New(account.Said(err))
	}
	// The page works in any browser: one that cannot reach the redirect gives the URL to paste.
	if c.from.Call != nil {
		c.from.Call.OpenLink(c.ctx, s.Link, false)
	}
	return "Open this link to sign in to Spotify and authorize icebath:\n" + s.Link + "\n\n" +
		"Spotify will redirect your browser to " + s.Redirect + ". If icebath is on another machine, that page won't load, so " +
		"copy the full URL from your browser and run /spotify signin followed by it. Timeout: " +
		strs.Span(c.cfg.GetDuration(spotifyconfig.SigninTimeout)) + ".", nil
}

func (v *Verbs) signout(c *call) (string, error) {
	removed, err := v.accounts.SignOut(c.ctx, c.cfg)
	if err != nil {
		return "", err
	}
	if !removed {
		return "This profile was not signed in to Spotify.", nil
	}
	return "Signed out of Spotify. Spotify still allows the Client ID's app until you revoke it at " + spotifyconfig.Apps + ".", nil
}
