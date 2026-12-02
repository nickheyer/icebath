package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/mediacache"
	mediacacheconfig "github.com/nickheyer/icebath/v2/internal/mediacache/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long nothing of a file a person sent may arrive before the read of it is given up, how often a read that failed in a way that may
// pass is made again, and how long the first of those waits, each after it longer
var (
	fetchIdle  = 30 * time.Second
	fetchAgain = 2
	fetchWait  = 1500 * time.Millisecond
)

// How often the files the profiles' media caches keep are looked through for those old enough to go
const tidyEvery = time.Hour

// Why a file whose address leads into a private network is not read, with how a person has such files read
const privateAddress = "The address of the file leads into a private network. Turn on Private in /settings web to have such files read."

// A read that was given up as nothing of the file arrived for a while
var errStalled = errors.New("nothing of it arrived for a while")

// An address that answered the read of a file with something else than the file
type StatusError struct {
	// The address without the keys it carries, and what it answered
	Address string
	Code    int
	Status  string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("The address of the file answered %s.", e.Status)
}

// The address without what it may carry of keys: who signs in to it, what it asks and what it points at within the page
func keyless(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return "the address"
	}
	parsed.User, parsed.RawQuery, parsed.Fragment = nil, "", ""
	return parsed.String()
}

// Opens the bytes of a file: the file of this computer it names, else what its address serves; with their size when known. An address
// is read only where it is on the open internet or on a server the profile set the app up with, such as a chat server of its own: one
// that leads into a private network is refused, as whoever writes to the bot, and whatever the agent read, could otherwise have it
// fetch what only this computer reaches. The profile's setting that lets web pages of private networks be read lets these be read too
func (l *Link) Open(ctx context.Context, file File) (io.ReadCloser, int64, error) {
	if file.Path != "" {
		f, err := os.Open(file.Path)
		if err != nil {
			return nil, 0, err
		}
		info, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, 0, err
		}
		return f, info.Size(), nil
	}
	if file.URL == "" {
		return nil, 0, errors.New("The file names neither a path nor an address.")
	}
	client := l.Client(0)
	if !l.own(file.URL) {
		if !web.SafeURL(l.Config, file.URL) {
			return nil, 0, Refuse(errors.New(privateAddress))
		}
		// Every address the read connects to and every address it is sent on to is checked the same way
		client = web.Client(l.Config, 0, true)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, file.URL, nil)
	if err != nil {
		return nil, 0, err
	}
	// Some hosts of files answer nothing to a program that does not say what it is
	request.Header.Set("User-Agent", provider.UserAgent("icebath"))
	request.Header.Set("Accept", "*/*")
	response, err := client.Do(request)
	if err != nil {
		if _, blocked := errors.AsType[*web.BlockedError](err); blocked {
			return nil, 0, Refuse(errors.New(privateAddress))
		}
		// The failure names the address, which may carry a key
		if failed, ok := errors.AsType[*url.Error](err); ok {
			failed.URL = keyless(file.URL)
		}
		return nil, 0, err
	}
	if response.StatusCode/100 != 2 {
		response.Body.Close()
		return nil, 0, &StatusError{Address: keyless(file.URL), Code: response.StatusCode, Status: response.Status}
	}
	return response.Body, response.ContentLength, nil
}

// The host and the port an address names, the port its scheme goes to where it names none; empty for no address. A value with no
// scheme is taken for a host, with a port or without one, and for nothing when it reads like neither
func hostPort(value string) (host, port string) {
	value = strings.TrimSpace(value)
	if value == "" || strings.ContainsAny(value, " \t\r\n") {
		return "", ""
	}
	if !strings.Contains(value, "://") {
		// A name with no dot, such as a key or a nickname, is no server; an address of numbers and one with a port are
		named := value
		if h, p, err := net.SplitHostPort(value); err == nil {
			named, port = h, p
		}
		named = strings.TrimSuffix(strings.TrimPrefix(named, "["), "]")
		if _, err := netip.ParseAddr(named); err != nil && (!strings.Contains(named, ".") || strings.ContainsAny(named, "/@?#")) {
			return "", ""
		}
		return strings.ToLower(strings.TrimSuffix(named, ".")), port
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" {
		return "", ""
	}
	port = parsed.Port()
	if port == "" {
		switch strings.ToLower(parsed.Scheme) {
		case "https", "wss":
			port = "443"
		case "http", "ws":
			port = "80"
		}
	}
	return strings.ToLower(strings.TrimSuffix(parsed.Hostname(), ".")), port
}

// Whether the address is on a server the profile's settings of the app name, such as the chat server the app connects to, which may
// well be one of a private network: the same host, on the same port where the setting names or implies one
func (l *Link) own(address string) bool {
	host, port := hostPort(address)
	if host == "" || !strings.Contains(address, "://") {
		return false
	}
	section, ok := l.Config.Section(gatewayconfig.Platform(l.Platform.Name))
	if !ok {
		return false
	}
	for _, setting := range section.Settings {
		// A key is no server, whatever it reads like
		if setting.Secret {
			continue
		}
		var values []string
		switch value := l.Config.Get(setting.Key).(type) {
		case string:
			values = []string{value}
		case []string:
			values = value
		case []any:
			for _, one := range value {
				if text, ok := one.(string); ok {
					values = append(values, text)
				}
			}
		}
		for _, value := range values {
			if named, at := hostPort(value); named == host && (at == "" || at == port) {
				return true
			}
		}
	}
	return false
}

// Keeps the files a message carried in the media caches of the profile and gives them back naming where each is kept, each as what its
// bytes turned out to be. A file past the largest the settings take, one that takes the files of the message past that together, one
// whose bytes do not arrive and one that holds something else than was promised is left out with a line saying so
func (g *Gateway) take(ctx context.Context, link *Link, files []File) (kept []File, problems []string) {
	if len(files) == 0 {
		return nil, nil
	}
	limit := int64(link.Config.GetInt(gatewayconfig.MaxInbound))
	conn, _ := link.connection()
	var total int64
	for _, file := range files {
		called := strs.Filled(file.Name, "a "+strs.Filled(file.Kind, "file"))
		if limit > 0 && file.Size > limit {
			problems = append(problems, fmt.Sprintf("%s was left out: it is %s, more than the %s a chat app's file may be.", called,
				strs.Size(float64(file.Size)), strs.Size(float64(limit))))
			continue
		}
		together := fmt.Sprintf("%s was left out: the files of one message may be %s together.", called, strs.Size(float64(limit)))
		if limit > 0 && total >= limit {
			problems = append(problems, together)
			continue
		}
		got, err := g.cache(ctx, link, conn, file, max(limit-total, 0))
		if large, ok := errors.AsType[*mediacache.TooLargeError](err); ok {
			if large.Limit < limit {
				problems = append(problems, together)
			} else {
				problems = append(problems, fmt.Sprintf("%s was left out: it is more than the %s a chat app's file may be.", called,
					strs.Size(float64(limit))))
			}
			continue
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s was left out: %s", called, strs.Full(err.Error())))
			continue
		}
		total += got.Size
		kept = append(kept, got)
	}
	return kept, problems
}

// What a file is called by the media cache, for the kind an app gave it: nothing for a plain file, which is taken for what its name,
// its media type and its bytes say
func class(kind string) string {
	switch kind {
	case Image, Sticker:
		return mediacache.Image
	case Audio, Voice:
		return mediacache.Audio
	case Video, Animation:
		return mediacache.Video
	}
	return ""
}

// The kind of a file once its bytes were read: what the bytes are, kept as the finer kind the app gave where that still fits, such as a
// voice message among sound or a sticker among images
func settled(app, bytes string) string {
	switch {
	case app == Voice && bytes == mediacache.Audio, app == Sticker && bytes == mediacache.Image,
		app == Animation && (bytes == mediacache.Video || bytes == mediacache.Image):
		return app
	case bytes == mediacache.Image:
		return Image
	case bytes == mediacache.Audio:
		return Audio
	case bytes == mediacache.Video:
		return Video
	}
	return Document
}

// Reads the bytes of a file a person sent into the media cache of the profile: from the file of this computer the connection kept it
// in, through the connection for one only the account reads, else from its address. More bytes than the limit end the read as a
// failure. A read that failed in a way that may pass, such as one that stalled or one a busy server turned away, is made again a few
// times. A file the connection kept in its own folder for the host is gone from there once it is in the cache
func (g *Gateway) cache(ctx context.Context, link *Link, conn Connection, file File, limit int64) (File, error) {
	for attempt := 0; ; attempt++ {
		kept, err := g.cacheOnce(ctx, link, conn, file, limit)
		if err == nil || attempt >= fetchAgain || !passing(err) || ctx.Err() != nil {
			return kept, err
		}
		link.Log().Debug().Str("file", file.Name).Int("try", attempt+2).Err(err).Msg("A file a person sent is read again")
		select {
		case <-ctx.Done():
			return File{}, err
		case <-time.After(time.Duration(attempt+1) * fetchWait):
		}
	}
}

// Whether a read that failed so may well work when it is made again: one that stalled or ran out of time, and one a server turned away
// for being busy or broken
func passing(err error) bool {
	if errors.Is(err, errStalled) {
		return true
	}
	if _, refused := errors.AsType[*Refusal](err); refused {
		return false
	}
	if status, ok := errors.AsType[*StatusError](err); ok {
		return status.Code == http.StatusTooManyRequests || status.Code >= 500
	}
	timeout, ok := errors.AsType[net.Error](err)
	return ok && timeout.Timeout()
}

// The bytes of a read that is given up once nothing of it arrived for a while
type patient struct {
	io.ReadCloser
	timer *time.Timer
}

func (p *patient) Read(into []byte) (int, error) {
	n, err := p.ReadCloser.Read(into)
	if n > 0 {
		p.timer.Reset(fetchIdle)
	}
	return n, err
}

// One read of a file a person sent into the media cache
func (g *Gateway) cacheOnce(ctx context.Context, link *Link, conn Connection, file File, limit int64) (File, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stalled atomic.Bool
	timer := time.AfterFunc(fetchIdle, func() {
		stalled.Store(true)
		cancel()
	})
	defer timer.Stop()
	var body io.ReadCloser
	var err error
	fetcher, fetches := conn.(Fetcher)
	own := file.Path != "" && fsx.Within(file.Path, link.Folder())
	switch {
	case file.Path != "":
		// A file kept elsewhere on this computer is read only where the profile's guards let files be read
		if refusal := g.unreadable(link.Config, file.Path); refusal != "" && !own {
			return File{}, Refuse(errors.New(refusal))
		}
		if !fsx.IsFile(file.Path) {
			return File{}, Refuse(errors.New("the app kept no such file"))
		}
		body, err = os.Open(file.Path)
	case fetches && (file.ID != "" || file.URL == ""):
		body, err = fetcher.Fetch(ctx, file)
	case file.URL != "":
		body, _, err = link.Open(ctx, file)
	default:
		err = Refuse(errors.New("the app gave no way to read it"))
	}
	var kept mediacache.Kept
	if err == nil {
		kept, err = mediacache.Keep(link.Config, mediacache.Source{Name: file.Name, MIME: file.MIME, Kind: class(file.Kind)},
			&patient{ReadCloser: body, timer: timer}, limit)
		body.Close()
	}
	if err != nil {
		if stalled.Load() {
			return File{}, errStalled
		}
		return File{}, err
	}
	if own {
		os.Remove(file.Path)
		// The folder made for the one file goes with it, one that holds more stays
		os.Remove(filepath.Dir(file.Path))
	}
	file.Path, file.Size, file.MIME = kept.Path, kept.Size, kept.MIME
	file.Name, file.Kind = strs.Filled(strings.TrimSpace(file.Name), kept.Name), settled(file.Kind, kept.Kind)
	return file, nil
}

// The path the agent's commands see a file of this computer at: where the sandboxes of the profile's terminal hold the cache it is
// kept in, the path itself where commands run on this computer
func (g *Gateway) shown(cfg *config.Config) func(path string) string {
	return func(path string) string {
		if g.terminal == nil {
			return path
		}
		return g.terminal.Visible(cfg, path)
	}
}

// Lets go of the files in the media caches of the profiles this icebath runs that nothing touched for longer than each profile keeps them
func (g *Gateway) tidy() {
	if g.runner == nil {
		return
	}
	for _, profile := range g.runner.Scheduled() {
		if removed := tidied(g.settings(profile)); removed > 0 {
			log.Info().Str("profile", profile).Int("files", removed).Msg("Old files went from the media caches")
		}
	}
}

// Lets go of the files in the media caches of the profile of the settings that nothing touched for longer than the profile keeps them,
// and says how many went
func tidied(cfg *config.Config) int {
	return mediacache.Sweep(cfg, cfg.GetDuration(mediacacheconfig.Retention))
}
