// Package remote keeps the server the clients of each profile use on this computer: another icebath server whose address and password
// a profile saved, in a file of the profile's folder that every client program on this computer reads, or none, when they use the server
// of this computer. It reads, saves and follows that file, reaches the saved server the way a client does and says why it cannot, and
// builds the link a client on another computer connects to a server with.
package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/lotekrelay/icebath/v2/internal/config"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// File is the file of a profile folder that holds the server the profile's clients on this computer use: a JSON object whose address
// is the server's URL with its password as user info, {"address": "http://icebath:PASSWORD@192.168.1.20:7433"}, readable by its owner
// alone. Profile exports and bare backups leave it out, as a credential store (config.Secrets).
const File = "server.json"

// profiles is the folder of a settings folder that holds the profile folders.
const profiles = "profiles"

// user is the user name every connection link carries. A server reads only the password.
const user = "icebath"

// AnswerWait is how long a look whether a saved server that did not answer answers again waits for it.
const AnswerWait = 5 * time.Second

// errInvalid refuses an address that is not an http or https URL with a host.
var errInvalid = errors.New("Invalid server address. Use http:// or https://, for example http://192.168.1.20:" + serverconfig.Port +
	".")

// saved is what File holds.
type saved struct {
	// URL of the server with its password as user info
	Address string `json:"address"`
}

// Path returns where the saved server of profile lives in the settings folder dir.
func Path(dir, profile string) (string, error) {
	if !config.Named(profile) {
		return "", fmt.Errorf("%q is not a valid profile name.", profile)
	}
	return filepath.Join(dir, profiles, profile, File), nil
}

// Unreadable is the error of a saved server that cannot be read, or that is not an address a client can connect to.
type Unreadable struct {
	Profile, Path string
}

func (u *Unreadable) Error() string {
	return "The saved server of profile " + u.Profile + " cannot be read from " + u.Path + ". Clear it with /server disconnect, then " +
		"save the server again with /server connect."
}

// Read returns the saved server of profile in the settings folder dir, with the password it carries, or "" when the profile's clients
// use the server of this computer.
func Read(dir, profile string) (string, error) {
	path, err := Path(dir, profile)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case err != nil:
		return "", &Unreadable{Profile: profile, Path: path}
	}
	var held saved
	if err := json.Unmarshal(data, &held); err != nil {
		return "", &Unreadable{Profile: profile, Path: path}
	}
	if held.Address == "" {
		return "", nil
	}
	if Valid(held.Address) != nil {
		return "", &Unreadable{Profile: profile, Path: path}
	}
	return held.Address, nil
}

// Write saves address, with the password it carries, as the server of profile in the settings folder dir, or removes the saved server
// when address is empty. The profile has to exist.
func Write(dir, profile, address string) error {
	if address != "" {
		if err := Valid(address); err != nil {
			return err
		}
	}
	path, err := Path(dir, profile)
	if err != nil {
		return err
	}
	if !fsx.IsDir(filepath.Dir(path)) {
		return fmt.Errorf("Profile %s does not exist. View profiles with /profiles.", profile)
	}
	if address == "" {
		return remove(path)
	}
	data, err := json.Marshal(saved{Address: address})
	if err != nil {
		return err
	}
	if err := fsx.Write(path, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("The server of profile %s could not be saved in %s: %w", profile, path, err)
	}
	return nil
}

// Delete removes the saved server of profile in the settings folder dir.
func Delete(dir, profile string) error {
	path, err := Path(dir, profile)
	if err != nil {
		return err
	}
	return remove(path)
}

// remove deletes the file at path when there is one.
func remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("The saved server in %s could not be removed: %w", path, err)
	}
	return nil
}

// Valid returns why address cannot be saved as a server: it needs http or https, a host, and no query or fragment.
func Valid(address string) error {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errInvalid
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New("A server address has no query and no fragment. Give the address without the part from ? or #.")
	}
	return nil
}

// Normalize turns an address typed or pasted into the URL a client connects with. A host, or a host and port, means http and port 7433,
// while a URL is taken as written, so a link to an HTTPS reverse proxy keeps its own port. A password given replaces the password the
// address carries, and the user name is always icebath.
func Normalize(address, password string) (string, error) {
	address = strings.TrimSpace(address)
	bare := !strings.Contains(address, "://")
	if bare {
		address = "http://" + address
	}
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" {
		return "", errInvalid
	}
	if bare && u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), serverconfig.Port)
	}
	u.Path, u.RawPath = strings.TrimRight(u.Path, "/"), strings.TrimRight(u.RawPath, "/")
	if kept, ok := u.User.Password(); password == "" && ok {
		password = kept
	}
	u.User = nil
	if password != "" {
		u.User = url.UserPassword(user, password)
	}
	normalized := u.String()
	if err := Valid(normalized); err != nil {
		return "", err
	}
	return normalized, nil
}

// Keep returns address with the password of saved when address is without a password and is on the host of saved, so a saved server
// keeps its password when its port or scheme changes. A password is never handed to another host.
func Keep(address, saved string) string {
	if _, ok := Password(address); ok {
		return address
	}
	password, ok := Password(saved)
	if !ok {
		return address
	}
	u, err := url.Parse(address)
	was, wasErr := url.Parse(saved)
	if err != nil || wasErr != nil || !strings.EqualFold(u.Hostname(), was.Hostname()) {
		return address
	}
	u.User = url.UserPassword(user, password)
	return u.String()
}

// Password returns the password address carries.
func Password(address string) (string, bool) {
	u, err := url.Parse(address)
	if err != nil || u.User == nil {
		return "", false
	}
	password, ok := u.User.Password()
	return password, ok && password != ""
}

// Address returns address without its credentials, for showing to a person, or "that address" when it is not a URL.
func Address(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return "that address"
	}
	u.User = nil
	return u.String()
}

// Unreached is why a client cannot use a saved server: it did not answer, or it answered and refused the password.
type Unreached struct {
	// Address of the server, without credentials
	Address string
	// Set when the server answered and refused the password
	Rejected bool
	// What the attempt failed with, nil when something answered that is not an icebath server
	Cause error
}

// Error says what failed in one sentence.
func (u *Unreached) Error() string {
	if u.Rejected {
		return "The server at " + u.Address + " rejected the password."
	}
	return "icebath cannot reach the server at " + u.Address + "."
}

// Fix says what to do about it in one sentence.
func (u *Unreached) Fix() string {
	if u.Rejected {
		return "Send /server link on that computer and save the link it shows with /server connect."
	}
	return "Start icebath on that computer, or change the server with /server connect."
}

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Reach checks that the server at address answers ServerService.Ping and accepts the password address carries, within wait (at least a
// second), through the proxy and CA settings env names. It sends the password as Basic auth and never follows a redirect, so the password
// goes nowhere but the address given. A server that does not answer or refuses the password gives *Unreached.
func Reach(ctx context.Context, address string, env httpx.Env, wait time.Duration) error {
	if err := Valid(address); err != nil {
		return err
	}
	u, err := url.Parse(address)
	if err != nil {
		return errInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, max(wait, time.Second))
	defer cancel()
	who := u.User
	u.User = nil
	transport := http.RoundTripper(httpx.Transport(env))
	if who != nil {
		base := transport
		password, _ := who.Password()
		transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			clone.SetBasicAuth(who.Username(), password)
			return base.RoundTrip(clone)
		})
	}
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	conn := connect.NewClient(connecthttp.NewTransport(client, u.String()))
	answer, err := serverv1connect.NewServerServiceClient(conn).Ping(ctx, &serverv1.PingRequest{})
	switch {
	case connect.CodeOf(err) == connect.CodeUnauthenticated:
		return &Unreached{Address: Address(address), Rejected: true, Cause: err}
	case err != nil:
		return &Unreached{Address: Address(address), Cause: err}
	case !answer.GetPong():
		return &Unreached{Address: Address(address)}
	}
	return nil
}

// Answers is Reach within AnswerWait: a quick look whether the server at address answers again.
func Answers(ctx context.Context, address string, env httpx.Env) error {
	return Reach(ctx, address, env, AnswerWait)
}

// Explain turns what a call to the server at address failed with into *Unreached when the server could not be dialed or refused the
// password over HTTP, and returns any other error as it is. A call the server answered with Unauthenticated itself is left as it is.
func Explain(err error, address string) error {
	if err == nil || address == "" {
		return err
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return &Unreached{Address: Address(address), Cause: err}
	}
	if failure, ok := errors.AsType[*connect.Error](err); ok && failure.Code() == connect.CodeUnauthenticated {
		// A refusal over HTTP carries the HTTP status as its message: "HTTP status 401 Unauthorized" on a stream, the bare status on a
		// unary call.
		if message := failure.Message(); strings.HasPrefix(message, "HTTP status 401") || strings.HasPrefix(message, "401 ") {
			return &Unreached{Address: Address(address), Rejected: true, Cause: err}
		}
	}
	return err
}

// followEvery is how often a follower reads the saved server again while file notifications of its folder cannot be trusted.
const followEvery = 2 * time.Second

// Follow calls changed at once with the saved server of profile in the settings folder dir, in the form Read returns, and again each
// time that changes, whichever program on this computer changed it, until ctx ends. changed is called from the calling goroutine.
func Follow(ctx context.Context, dir, profile string, changed func(address string, err error)) {
	follow(ctx, dir, profile, nil, changed)
}

// follow is Follow that also reads the file again each time a signal arrives on wake.
func follow(ctx context.Context, dir, profile string, wake <-chan struct{}, changed func(address string, err error)) {
	path, err := Path(dir, profile)
	if err != nil {
		changed("", err)
		return
	}
	watch := fsx.NewWatch(path)
	defer watch.Close()
	last, said, first := "", "", true
	for {
		address, err := Read(dir, profile)
		why := ""
		if err != nil {
			why = err.Error()
		}
		if first || address != last || why != said {
			first, last, said = false, address, why
			changed(address, err)
		}
		var timer *time.Timer
		var tick <-chan time.Time
		if !watch.Trusted() {
			timer = time.NewTimer(followEvery)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-watch.Changed():
		case <-wake:
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// Remote keeps the server the clients of each profile use on this computer, in the profile folders of the settings folder it serves.
type Remote struct {
	config *config.Config
	mu     sync.Mutex
	// Wake channels of this host's followers, signaled after each change made through the host
	woken map[chan struct{}]struct{}
}

func New(cfg *config.Config) *Remote {
	return &Remote{config: cfg, woken: map[chan struct{}]struct{}{}}
}

// Saved returns the saved server of profile, with its password, or "" when the profile's clients use the server of this computer.
func (r *Remote) Saved(profile string) (string, error) {
	if !r.config.Exists(profile) {
		return "", fmt.Errorf("Profile %s does not exist. View profiles with /profiles.", profile)
	}
	return Read(r.config.Dir(), profile)
}

// Save saves address as the server of profile, or clears it when address is empty, and wakes this host's followers at once.
func (r *Remote) Save(profile, address string) error {
	if !r.config.Exists(profile) {
		return fmt.Errorf("Profile %s does not exist. View profiles with /profiles.", profile)
	}
	if err := Write(r.config.Dir(), profile, address); err != nil {
		return err
	}
	r.wake()
	return nil
}

// Delete removes the saved server of a profile that is deleted.
func (r *Remote) Delete(profile string) error {
	if err := Delete(r.config.Dir(), profile); err != nil {
		return err
	}
	r.wake()
	return nil
}

// Follow calls changed at once with the saved server of profile, and again each time that changes, by this host or by another program,
// until ctx ends. A change made through this host is seen at once.
func (r *Remote) Follow(ctx context.Context, profile string, changed func(address string, err error)) {
	wake := make(chan struct{}, 1)
	r.mu.Lock()
	r.woken[wake] = struct{}{}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.woken, wake)
		r.mu.Unlock()
	}()
	follow(ctx, r.config.Dir(), profile, wake, changed)
}

// wake signals every follower of this host without waiting for any of them.
func (r *Remote) wake() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for wake := range r.woken {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// ReachWait is how long the server waits for a saved server to answer when it checks one: the 15 seconds a client gives a saved
// server by default before it falls back. A client keeps its own wait, which the server never reads.
const ReachWait = 15 * time.Second

// Reach checks the server at address the way a client of cfg's profile reaches it: through the profile's proxy and CA settings, within
// ReachWait.
func (r *Remote) Reach(ctx context.Context, cfg *config.Config, address string) error {
	return Reach(ctx, address, cfg.Getenv, ReachWait)
}
