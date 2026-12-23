package icebath

import (
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// The waits a client uses when the program gives it no wait, which the client process's environment may set in milliseconds.
const (
	// RequestWait is how long a prompt call waits for its answer, and how long a stream stays quiet before the client asks the server
	// whether it still answers
	RequestWait = 2 * time.Minute
	// ConnectWait is how long a client waits for a saved server to answer before it falls back to another server
	ConnectWait = 15 * time.Second
	// PingWait is how long a client waits for a server to answer whether it still answers, once a stream stayed quiet
	PingWait = client.PingAnswer
	// RestartLook is the longest pause between two looks a session open takes at a settings folder's server that restarts
	RestartLook = client.RestartLook
	// RequestWaitVariable sets the request wait in milliseconds when ClientOptions.Wait is nil. 0, none and unlimited wait without a
	// limit
	RequestWaitVariable = "ICEBATH_RPC_TIMEOUT_MS"
	// ConnectWaitVariable sets the connect wait in milliseconds, from 5 seconds to 5 minutes, when ClientOptions.ConnectWait is zero
	ConnectWaitVariable = "ICEBATH_STARTUP_TIMEOUT_MS"
)

// connectWaitMost bounds a connect wait the environment sets.
const connectWaitMost = 5 * time.Minute

// requestWaited returns the request wait this process's environment sets, or RequestWait when the environment sets a value it cannot
// read, or sets nothing.
func requestWaited() time.Duration {
	value := strings.TrimSpace(os.Getenv(RequestWaitVariable))
	switch strings.ToLower(value) {
	case "":
		return RequestWait
	case "none", "unlimited":
		return 0
	}
	ms, err := strconv.ParseInt(value, 10, 64)
	if err != nil || ms < 0 {
		return RequestWait
	}
	return time.Duration(ms) * time.Millisecond
}

// connectWaited returns wait, or the connect wait this process's environment sets when wait is zero, or ConnectWait when the environment
// sets a value it cannot read, or sets nothing.
func connectWaited(wait time.Duration) time.Duration {
	if wait > 0 {
		return wait
	}
	ms, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(ConnectWaitVariable)), 10, 64)
	if err != nil || ms <= 0 {
		return ConnectWait
	}
	return min(max(time.Duration(ms)*time.Millisecond, 5*time.Second), connectWaitMost)
}

// settings is what a client reads about the profiles in the settings folder it belongs to: the environment a profile dials with, where
// a plugin runs a profile, and what a program started for a profile carries. It reads the folder's files and writes nothing.
type settings struct {
	// cfg is the folder's settings, nil when the client belongs to no settings folder
	cfg *config.Config
}

// settingsOf returns the settings the folder dir keeps, which may not exist yet. An empty dir reads nothing at all.
func settingsOf(dir string) *settings {
	if dir == "" {
		return &settings{}
	}
	cfg := config.New(dir)
	// The folder's server reports what its settings warn about, so this read keeps its warnings to itself and saves a copy of nothing.
	cfg.Telling(func(string) {})
	cfg.Peeking()
	// A settings file that cannot be read leaves every profile with this process's environment, and the folder's server says what is
	// wrong with it.
	_ = cfg.Load()
	return &settings{cfg: cfg}
}

// has reports whether the settings folder has a profile named name.
func (s *settings) has(name string) bool {
	return s.cfg != nil && s.cfg.Exists(name)
}

// env returns the environment a client dials a remote server with for the profile named: the profile's proxy and certificate settings
// over this process's environment.
func (s *settings) env(name string) func(string) string {
	if s.cfg == nil || name == "" {
		return os.Getenv
	}
	return s.cfg.In(name).Getenv
}

// elsewhere returns the sentence that says a plugin runs the profile named on another computer, or empty when it runs here.
func (s *settings) elsewhere(name string) string {
	if s.cfg == nil || name == "" {
		return ""
	}
	return profile.RunsElsewhere(s.cfg.In(name))
}

// carried returns the variables a program started for the profile named carries, so it reaches the same settings folder and profile.
func (s *settings) carried(name string) map[string]string {
	if s.cfg == nil || name == "" {
		return map[string]string{}
	}
	return s.cfg.In(name).Carried()
}

// close ends the read.
func (s *settings) close() {
	if s.cfg != nil {
		s.cfg.Close()
	}
}
