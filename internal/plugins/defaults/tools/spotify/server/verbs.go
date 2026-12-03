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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	spotifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Word of the slash command the verbs are typed after
const Command = "spotify"

// The words of /spotify as sessions, the screen and the Connect service run them, answered in text a person reads
type Verbs struct {
	config   *config.Config
	accounts *account.Accounts
}

// Who runs words of /spotify: the profile whose account they act on, and whether a chat app limits the person who typed them to some of its
// commands, who then runs only the verbs that read; playback and the sign-in are the account owner's
type From struct {
	Profile string
	Limited bool
}

// What /spotify help answers
const guide = "**/spotify** — your Spotify account.\n" +
	"\n" +
	"  `status`                 Whether this profile is signed in, and what plays\n" +
	"  `playing`                What plays now, and on which device\n" +
	"  `play [what]`            Resume, or play a track, album, playlist or artist by name, URI or address (`--type album` and so on)\n" +
	"  `pause`, `toggle`        Pause, or play and pause by turns\n" +
	"  `next`, `previous`       Skip ahead or back\n" +
	"  `volume [n|+n|-n]`       Say or set the volume, in percent\n" +
	"  `shuffle [on|off]`       Turn shuffle on or off, or the other way when nothing follows\n" +
	"  `repeat [off|track|context]`  How playback repeats\n" +
	"  `seek <time>`            Go to a time of what plays, such as 1:30, or +15 and -15 seconds\n" +
	"  `devices`                The Spotify devices of the account\n" +
	"  `transfer <device>`      Move playback to a device, by its name; `--play` starts it there\n" +
	"  `queue [add <what>]`     What plays next, or add a track or episode to it\n" +
	"  `search <words>`         Look for tracks (`--type album` and so on, `--limit n`)\n" +
	"  `recent [n]`             What played lately\n" +
	"  `playlists [n]`          The playlists of the account\n" +
	"  `signin [address]`       Sign in, or hand the sign-in the address your browser ended on\n" +
	"  `signout`                Forget the sign-in of this profile\n" +
	"\n" +
	"Playing music from icebath needs Spotify Premium and Spotify open on a phone, computer or speaker."

// A verb of /spotify: its name and the names it also answers to, what it takes, and what it does
type verb struct {
	name    string
	aliases []string
	usage   string
	// Options that stand alone and that take a value, separated by spaces
	flags, values string
	// It only reads, so a person a chat app limits runs it too
	reads bool
	run   func(c *call) (string, error)
}

// One run of a verb: the context, who runs it, the settings of their profile, and what they gave
type call struct {
	ctx  context.Context
	from From
	cfg  *config.Config
	slash.Given
}

// Every verb of /spotify, in the order help lists them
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

// The verb of the name or one of its other names
func (v *Verbs) find(name string) (verb, bool) {
	for _, found := range v.verbs() {
		if found.name == name || slices.Contains(found.aliases, name) {
			return found, true
		}
	}
	return verb{}, false
}

// What help answers: every verb, or what one takes
func (v *Verbs) help(words []string) (string, error) {
	if len(words) == 0 {
		return guide, nil
	}
	found, ok := v.find(strings.ToLower(words[0]))
	if !ok {
		return "", fmt.Errorf("/spotify has no verb %s. /spotify help lists them.", strs.Typed(words[0]))
	}
	return "/spotify " + found.usage, nil
}

// Runs the line for who typed it: status when it is empty; what it answered, or an error the person reads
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
		return "", fmt.Errorf("/spotify has no verb %s. /spotify help lists them.", strs.Typed(words[0].Text))
	}
	if from.Limited && !found.reads {
		return "", errors.New("You may only read here: /spotify " + found.name + " changes the Spotify account of this profile, which its owner does.")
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

// Whether the profile is signed in, as whom and with what, then what plays
func (v *Verbs) status(c *call) (string, error) {
	signin, found, err := v.accounts.Kept(c.cfg)
	if err != nil {
		return "", err
	}
	if !found {
		if why := account.Unready(c.cfg); why != "" {
			return "This profile is not signed in to Spotify. " + why, nil
		}
		return "This profile is not signed in to Spotify. /spotify signin signs it in.", nil
	}
	if signin.Refused != "" {
		return "Spotify stopped taking the sign-in of this profile: " + strs.Full(signin.Refused) + " /spotify signin signs it in again.", nil
	}
	lines := []string{"Signed in to Spotify as " + cmp.Or(signin.Who(), "an account that gave no name") + "."}
	if missing := account.Missing(signin); len(missing) > 0 {
		lines = append(lines, "The sign-in lacks permissions the tools use: "+strings.Join(missing, ", ")+". /spotify signin asks for them.")
	}
	playing, err := v.playing(c)
	if err != nil {
		playing = strs.Full(err.Error())
	}
	return strings.Join(append(lines, playing), "\n"), nil
}

// What plays, from where, on which device, as a person reads it
func (v *Verbs) playing(c *call) (string, error) {
	player, err := v.accounts.Player(c.ctx, c.cfg)
	if err != nil {
		return "", err
	}
	return nowPlaying(player), nil
}

// What a player says, in a sentence or two
func nowPlaying(player account.Player) string {
	if !player.Active || player.Item == nil {
		return "Nothing plays now. Open Spotify on a phone, computer or speaker to play from there."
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

// What a context is, in a word: album, playlist, artist or show
func kindOf(from *account.Named) string {
	if from != nil {
		if fields := strings.Split(from.URI, ":"); len(fields) >= 3 {
			return fields[len(fields)-2]
		}
	}
	return "list"
}

// Milliseconds as minutes and seconds, such as 3:07
func clock(ms int) string {
	seconds := max(ms, 0) / 1000
	if seconds >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
	}
	return fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
}

// Runs a control of playback with the words given and the device named
func (v *Verbs) control(verb string) func(c *call) (string, error) {
	return func(c *call) (string, error) {
		return v.Control(c.ctx, c.cfg, verb, c.Rest(0), c.Value("device"))
	}
}

// Changes what plays on the account of the profile: the verb with what it takes, on the device named by its name or id, the active one when
// empty; what was done, a sentence
func (v *Verbs) Control(ctx context.Context, cfg *config.Config, verb, value, device string) (string, error) {
	value = strings.TrimSpace(value)
	id := ""
	// The device named, as the account lists it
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
			return "", errors.New("Name the device to move playback to. /spotify devices lists them.")
		}
		play := strings.EqualFold(value, "play")
		if _, err := a.Transfer(ctx, cfg, id, play); err != nil {
			return "", err
		}
		return "Playback moved to " + device + ".", nil
	}
	return "", fmt.Errorf("Spotify has no control %s. It has play, pause, toggle, next, previous, volume, shuffle, repeat, seek and transfer.", verb)
}

// Says what plays after a skip, which takes Spotify a moment to settle; the words alone when it can't be read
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

// Says the volume, or sets it to a number or by a step up or down from what it is: of the device named, else of the one playing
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
		where := cmp.Or(device.Name, "the device playing")
		if device.Volume == nil {
			if value == "" {
				return "", errors.New(strs.Capital(where) + " does not say its volume.")
			}
			return "", errors.New(strs.Capital(where) + " does not say its volume, so it can't be changed by a step.")
		}
		if value == "" {
			return "The volume is " + strconv.Itoa(*device.Volume) + "% on " + where + ".", nil
		}
		step, err := strconv.Atoi(value)
		if err != nil {
			return "", errors.New("The volume takes a number from 0 to 100, or a step such as +10 or -10.")
		}
		value = strconv.Itoa(*device.Volume + step)
	}
	percent, err := strconv.Atoi(value)
	if err != nil {
		return "", errors.New("The volume takes a number from 0 to 100, or a step such as +10 or -10.")
	}
	percent = min(max(percent, 0), 100)
	if _, err := v.accounts.Volume(ctx, cfg, percent, named.ID); err != nil {
		return "", err
	}
	return "The volume is " + strconv.Itoa(percent) + "%" + on + ".", nil
}

// Goes to a time of what plays: minutes and seconds, seconds, or a step of seconds forward or back
func (v *Verbs) seek(ctx context.Context, cfg *config.Config, value, id string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("Say where to go, such as 1:30, 90, +15 or -15.")
	}
	step := strings.HasPrefix(value, "+") || strings.HasPrefix(value, "-")
	seconds := 0
	for _, part := range strings.Split(strings.TrimLeft(value, "+-"), ":") {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return "", errors.New("Say where to go as minutes and seconds such as 1:30, or as seconds such as 90, +15 or -15.")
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
	return "Went to " + clock(position) + ".", nil
}

// Starts playback: resumed when nothing is named, else what the words name or find, of the kind asked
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
			return "", errors.New("Play finds a track, album, playlist, artist, show or episode.")
		}
		found, err := a.Search(ctx, cfg, what, []string{kind}, 1)
		if err != nil {
			return "", err
		}
		if len(found) == 0 {
			return "", fmt.Errorf("Spotify found no %s for %s.", kind, what)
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

// The device of the account a name or id names: by its id, its name in any case, the start of its name, or a part of it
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
		return account.Device{}, errors.New("Spotify sees no device of the account. Open Spotify on a phone, computer or speaker first.")
	}
	var names []string
	for _, d := range devices {
		names = append(names, d.Name)
	}
	return account.Device{}, fmt.Errorf("No device of the account is called %s. It has %s.", name, strs.And(names))
}

// The devices, each with its kind, whether it plays, and its volume
func (v *Verbs) devices(c *call) (string, error) {
	devices, err := v.accounts.Devices(c.ctx, c.cfg)
	if err != nil {
		return "", err
	}
	if len(devices) == 0 {
		return "Spotify sees no device of the account. Open Spotify on a phone, computer or speaker.", nil
	}
	lines := []string{"Devices of the account:"}
	for _, d := range devices {
		line := "  " + d.Name + ", " + strings.ToLower(d.Type)
		if d.Active {
			line += ", playing here"
		}
		if d.Volume != nil {
			line += ", volume " + strconv.Itoa(*d.Volume) + "%"
		}
		if d.Restricted {
			line += ", can't be controlled"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) transfer(c *call) (string, error) {
	name := c.Rest(0)
	if name == "" {
		return "", c.Wrong("Name the device to move playback to. /spotify devices lists them.")
	}
	value := ""
	if c.Has("play") {
		value = "play"
	}
	return v.Control(c.ctx, c.cfg, "transfer", value, name)
}

// What plays next, or adds a track or an episode to it by its URI, address or name
func (v *Verbs) queue(c *call) (string, error) {
	if len(c.Words) > 0 && strings.EqualFold(c.Words[0], "add") {
		if c.from.Limited {
			return "", errors.New("You may only read here: adding to the queue changes the Spotify account of this profile, which its owner does.")
		}
		what := c.Rest(1)
		if what == "" {
			return "", c.Wrong("Say what to add, by its URI, address or name.")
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
				return "", fmt.Errorf("Spotify found no track for %s.", what)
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
		return "Nothing plays and nothing is queued.", nil
	}
	var lines []string
	if current != nil {
		lines = append(lines, "Now: "+current.Line())
	}
	for i, item := range queued[:min(len(queued), 20)] {
		lines = append(lines, fmt.Sprintf("  %d. %s", i+1, item.Line()))
	}
	if len(queued) > 20 {
		lines = append(lines, fmt.Sprintf("  and %s more", strs.Count(len(queued)-20, "item")))
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) search(c *call) (string, error) {
	words := c.Rest(0)
	if words == "" {
		return "", c.Wrong("Say what to look for.")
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
		return "Spotify found nothing for " + words + ".", nil
	}
	lines := []string{"Found on Spotify:"}
	for i, item := range found {
		lines = append(lines, fmt.Sprintf("  %d. %s  %s", i+1, item.Line(), item.URI))
	}
	return strings.Join(lines, "\n"), nil
}

// The number the verb was given, the default when none
func (c *call) count(def int) (int, error) {
	if len(c.Words) == 0 {
		return def, nil
	}
	n, err := strconv.Atoi(c.Words[0])
	if err != nil || n < 1 {
		return 0, c.Wrong("Give a number of items, such as 10.")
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
		return "Nothing played lately.", nil
	}
	lines := []string{"Played lately:"}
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
		return "The account has no playlists.", nil
	}
	lines := []string{"Playlists of the account:"}
	for _, p := range playlists {
		lines = append(lines, "  "+p.Name+", "+strs.Count(p.Total(), "item")+"  "+p.URI)
	}
	return strings.Join(lines, "\n"), nil
}

// Starts a sign-in and says the link to open, or hands the sign-in running the address the browser ended on and says how it ended
func (v *Verbs) signin(c *call) (string, error) {
	if pasted := c.Rest(0); pasted != "" {
		s, ok := v.accounts.Signing(c.cfg.Profile(), "")
		if !ok {
			return "", errors.New("No sign-in to Spotify waits for an address. /spotify signin starts one.")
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
	return "Open this link to sign in to Spotify and allow icebath:\n" + s.Link + "\n\n" +
		"Spotify then sends your browser to " + s.Redirect + ". If icebath runs on another computer than your browser, that page does " +
		"not load: copy the whole address your browser ended on and send /spotify signin followed by it. The sign-in waits " +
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
	return "Signed out of Spotify. Spotify still lets the app of the Client ID in until you take it back at " + spotifyconfig.Apps + ".", nil
}
