package terminal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a terminal prompt waits for a sudo password.
const sudoAskWait = 2 * time.Minute

// Timeouts for probing passwordless sudo and validating a password (sudo delays on failure).
const (
	sudoProbe = 3 * time.Second
	sudoCheck = 15 * time.Second
)

// Maximum password prompt attempts before failing.
const sudoTries = 3

// Sudo prompt outcomes reported to human input hooks.
const (
	sudoProvided  = "provided"
	sudoSkipped   = "skipped"
	sudoTimedOut  = "timeout"
	sudoCancelled = "cancelled"
	sudoUnheard   = "unheard"
)

// SudoAsker prompts the user for a sudo password and returns it, or "" if declined or unanswered.
type SudoAsker func(ctx context.Context) string

// SudoAsk describes a pending sudo password prompt broadcast to listening terminals.
type SudoAsk struct {
	ID string
	// Profile and session for the command, or empty session if outside a session.
	Profile, Session string
	// Sanitized command preview with secrets masked.
	Command string
	At      time.Time
	// True if prompting again after a rejected password.
	Again bool
}

// SudoEvent delivers either a new prompt or the Settled ID of a resolved prompt to dismiss.
type SudoEvent struct {
	Ask     SudoAsk
	Settled string
}

// pendingSudo tracks an active password prompt and its response channel.
type pendingSudo struct {
	ask    SudoAsk
	answer chan string
}

// sudoListener represents a subscribed terminal receiving SudoEvents for a profile.
type sudoListener struct {
	id      int
	profile string
	hears   func(SudoAsk) bool
	events  chan SudoEvent
}

// sudoAsks coordinates pending sudo password prompts across listening terminals.
type sudoAsks struct {
	mu        sync.Mutex
	waiting   map[string]pendingSudo
	listening map[int]sudoListener
	next      int
	// Callback returning the window ID holding a session, or "" if unowned.
	holder func(session string) string
}

// Holding registers a callback that resolves which window owns a session.
func (t *Terminal) Holding(holder func(session string) string) {
	t.asks.mu.Lock()
	defer t.asks.mu.Unlock()
	t.asks.holder = holder
}

// SudoFor reports whether window should display ask.
func (t *Terminal) SudoFor(window string, ask SudoAsk) bool {
	t.asks.mu.Lock()
	holder := t.asks.holder
	t.asks.mu.Unlock()
	if ask.Session == "" || holder == nil {
		return true
	}
	held := holder(ask.Session)
	return held == "" || held == window
}

func newSudoAsks() *sudoAsks {
	return &sudoAsks{waiting: map[string]pendingSudo{}, listening: map[int]sudoListener{}}
}

// tell broadcasts event to all listeners for profile, skipping any slow listener. Caller must hold a.mu.
func (a *sudoAsks) tell(profile string, event SudoEvent) {
	for _, listener := range a.listening {
		if listener.profile != profile {
			continue
		}
		select {
		case listener.events <- event:
		default:
		}
	}
}

// SudoKnown returns the sudo password to send for session: the configured one when the profile configures one, else the session's
// cached one, or "" when neither is known. A configured password, even the empty one, wins over the cache, so the cache is only ever
// sent, and only ever cleared by SudoRefused, when nothing is configured.
func (t *Terminal) SudoKnown(cfg *config.Config, session string) string {
	if password, configured := SudoConfigured(cfg); configured {
		return password
	}
	return t.SudoPassword(cfg, session)
}

// SudoConfigured returns the sudo password the profile configures and whether one is configured. The Sudo setting left blank prompts,
// but its variable exported empty configures the empty password: sudo then gets an empty line and nobody is asked, as for an account
// whose sudo accepts one.
func SudoConfigured(cfg *config.Config) (string, bool) {
	if password := cfg.GetString(terminalconfig.SudoPassword); password != "" {
		return password, true
	}
	_, setting, ok := cfg.Setting(terminalconfig.SudoPassword)
	if !ok {
		return "", false
	}
	for _, name := range setting.Env {
		if value, set := cfg.LookupEnv(name); set && value == "" {
			return "", true
		}
	}
	return "", false
}

// AskSudo prompts for a sudo password via ask if provided, or via listening terminals for the profile, caching the result for the session.
func (t *Terminal) AskSudo(ctx context.Context, cfg *config.Config, session, command string, ask SudoAsker) string {
	if ask == nil {
		password, _ := t.askWindows(ctx, cfg, session, command, false)
		return password
	}
	password := ask(ctx)
	if password != "" {
		t.SetSudoPassword(cfg, session, password)
	}
	return password
}

// askWindows prompts listening terminals for the sudo password, caches it for the session, and fires human input hooks.
func (t *Terminal) askWindows(ctx context.Context, cfg *config.Config, session, command string, again bool) (string, string) {
	a := t.asks
	ask := SudoAsk{ID: strs.Random(8), Profile: cfg.Profile(), Session: session, Command: tools.Visible(RedactCommand(cfg, command, true)),
		At: time.Now(), Again: again}
	answer := make(chan string, 1)
	for {
		a.mu.Lock()
		stamp := a.next
		var candidates []sudoListener
		for _, listener := range a.listening {
			if listener.profile == ask.Profile {
				candidates = append(candidates, listener)
			}
		}
		a.mu.Unlock()
		allowed := make([]bool, len(candidates))
		for i, listener := range candidates {
			if listener.hears == nil || listener.hears(ask) {
				allowed[i] = true
			}
		}
		a.mu.Lock()
		if a.next != stamp {
			a.mu.Unlock()
			continue
		}
		heard := false
		for i, listener := range candidates {
			if allowed[i] {
				if _, live := a.listening[listener.id]; live {
					heard = true
					break
				}
			}
		}
		if !heard {
			a.mu.Unlock()
			return "", sudoUnheard
		}
		a.waiting[ask.ID] = pendingSudo{ask: ask, answer: answer}
		for i, listener := range candidates {
			if !allowed[i] {
				continue
			}
			if _, live := a.listening[listener.id]; !live {
				continue
			}
			select {
			case listener.events <- SudoEvent{Ask: ask}:
			default:
			}
		}
		a.mu.Unlock()
		break
	}
	human := hooks.HumanInput{Kind: "sudo", ID: ask.ID, Session: session, SessionKey: session, Platform: "cli", Prompt: ask.Command,
		Turn: hooks.TurnOf(ctx).ID, Call: hooks.CallOf(ctx), DataUse: hooks.TurnOf(ctx).DataUse}
	t.hooks.Fire(ctx, cfg, human)
	wait, cancel := context.WithTimeout(ctx, sudoAskWait)
	defer cancel()
	password, answered := "", false
	select {
	case password = <-answer:
		answered = true
	case <-wait.Done():
	}
	a.mu.Lock()
	delete(a.waiting, ask.ID)
	// Accept a late response arriving right as the timeout fired or from a second window.
	select {
	case late := <-answer:
		password, answered = cmp.Or(password, late), true
	default:
	}
	a.tell(ask.Profile, SudoEvent{Settled: ask.ID})
	a.mu.Unlock()
	outcome := sudoTimedOut
	switch {
	case password != "":
		outcome = sudoProvided
	case answered:
		outcome = sudoSkipped
	case ctx.Err() != nil:
		outcome = sudoCancelled
	}
	t.hooks.Fire(context.WithoutCancel(ctx), cfg, hooks.HumanAnswered{HumanInput: human, Outcome: outcome})
	if password != "" {
		t.SetSudoPassword(cfg, session, password)
	}
	return password, outcome
}

// SudoAsks subscribes to sudo prompt events for profile, syncing any already-pending or stale prompts, and returns an unsubscribe function.
func (t *Terminal) SudoAsks(profile string, shown []string) (<-chan SudoEvent, func()) {
	return t.SudoAsksFor(profile, shown, nil)
}

// SudoAsksFor subscribes to sudo prompt events for profile filtered by hears (nil accepts all prompts for profile), syncing any
// already-pending or stale prompts, and returns an unsubscribe function.
func (t *Terminal) SudoAsksFor(profile string, shown []string, hears func(SudoAsk) bool) (<-chan SudoEvent, func()) {
	a := t.asks
	checked := map[string]bool{}
	eligible := map[string]bool{}
	var events chan SudoEvent
	var id int
	for {
		a.mu.Lock()
		var todo []SudoAsk
		for askID, pending := range a.waiting {
			if pending.ask.Profile == profile && !checked[askID] {
				todo = append(todo, pending.ask)
			}
		}
		if len(todo) == 0 {
			events = make(chan SudoEvent, 16+len(a.waiting)+len(shown))
			id = a.next
			a.next++
			a.listening[id] = sudoListener{id: id, profile: profile, hears: hears, events: events}
			for _, pending := range a.waiting {
				if pending.ask.Profile == profile && eligible[pending.ask.ID] {
					events <- SudoEvent{Ask: pending.ask}
				}
			}
			for _, ask := range shown {
				if pending, ok := a.waiting[ask]; !ok || pending.ask.Profile != profile || !eligible[ask] {
					events <- SudoEvent{Settled: ask}
				}
			}
			a.mu.Unlock()
			break
		}
		a.mu.Unlock()
		for _, ask := range todo {
			checked[ask.ID] = true
			if hears == nil || hears(ask) {
				eligible[ask.ID] = true
			}
		}
	}
	var once sync.Once
	return events, func() {
		once.Do(func() {
			a.mu.Lock()
			delete(a.listening, id)
			close(events)
			a.mu.Unlock()
		})
	}
}

// AnswerSudo submits a password (or "" to decline) for a pending prompt, returning false if missing or already answered.
func (t *Terminal) AnswerSudo(profile, id, password string) bool {
	a := t.asks
	a.mu.Lock()
	defer a.mu.Unlock()
	pending, ok := a.waiting[id]
	if !ok || pending.ask.Profile != profile {
		return false
	}
	select {
	case pending.answer <- password:
		return true
	default:
		return false
	}
}

// NoteSudoSent logs once per backend that a sudo password was sent to env, a sandbox other than this computer, where programs running
// in it can read the password. An environment on this computer's own files is this computer, so it gets no note. The message never
// contains the password.
func (t *Terminal) NoteSudoSent(backend Backend, env Environment) {
	if env == nil || env.HostFiles() {
		return
	}
	if _, noted := t.sudoNoted.LoadOrStore(backend.Name, true); noted {
		return
	}
	log.Warn().Str("backend", backend.Name).Msgf("The sudo password is sent to the %s sandbox, where programs running in it can read it. "+
		"Use a password that is only valid there, or passwordless sudo in that sandbox's image, rather than the password of this computer.",
		cmp.Or(backend.Title, backend.Name))
}

// SudoRefused clears the session-cached password when output shows sudo rejected a password and nothing is configured, which makes the
// cache the password that was sent, returning true if cleared. A configured password, even the empty one, is what every sender uses
// instead, so a rejection then says nothing about the cache.
func (t *Terminal) SudoRefused(cfg *config.Config, session, output string) bool {
	if _, configured := SudoConfigured(cfg); !SudoWrongPassword(output) || configured || t.SudoPassword(cfg, session) == "" {
		return false
	}
	t.SetSudoPassword(cfg, session, "")
	return true
}

// Sudo wraps argv with sudo -n or sudo -S as needed for non-session commands, prompting up to three times if required.
func (t *Terminal) Sudo(ctx context.Context, cfg *config.Config, argv []string) ([]string, string, error) {
	const session = ""
	if len(argv) == 0 || argv[0] != "sudo" {
		return argv, "", nil
	}
	rest := argv[1:]
	if os.Geteuid() == 0 {
		return rest, "", nil
	}
	command := strings.Join(rest, " ")
	if _, err := exec.LookPath("sudo"); err != nil {
		return nil, "", errors.New("This requires root, and sudo is missing on this machine. Run as root: " + command)
	}
	free := append([]string{"sudo", "-n"}, rest...)
	if sudoFree(ctx) {
		return free, "", nil
	}
	for try := 1; ; try++ {
		password, configured := SudoConfigured(cfg)
		outcome := sudoProvided
		if !configured {
			// Nobody configured a password, so the session cache answers before anyone is asked.
			if password = t.SudoPassword(cfg, session); password == "" {
				password, outcome = t.askWindows(ctx, cfg, session, command, try > 1)
			}
			if password == "" {
				return nil, "", sudoUnanswered(command, outcome)
			}
		}
		said, err := checkSudo(ctx, password)
		switch {
		case err == nil && sudoFree(ctx):
			// Sudo cached the credentials, so run via sudo -n without sending the password on stdin.
			return free, "", nil
		case err == nil:
			return append([]string{"sudo", "-S", "-p", ""}, rest...), password + "\n", nil
		case ctx.Err() != nil:
			return nil, "", sudoUnanswered(command, sudoCancelled)
		case !SudoWrongPassword(said):
			return nil, "", fmt.Errorf("Sudo rejected the password for `%s`: %s", command,
				strs.Sentence(cmp.Or(strings.TrimSpace(said), err.Error())))
		case configured:
			return nil, "", errors.New("Sudo rejected the configured password, so `" + command + "` did not run. Update Sudo in /sandbox.")
		}
		// The rejected password came from the cache or a prompt, so it is never kept for the next try.
		t.SetSudoPassword(cfg, session, "")
		if try == sudoTries {
			return nil, "", fmt.Errorf("Sudo rejected the password %d times, so `%s` did not run. Try again or set Sudo in /sandbox.",
				sudoTries, command)
		}
	}
}

// sudoUnanswered returns an error explaining why a required sudo password was not obtained.
func sudoUnanswered(command, outcome string) error {
	need := "`" + command + "` requires your sudo password"
	switch outcome {
	case sudoUnheard:
		return errors.New(need + ", and no icebath terminal was open to prompt for it. Set Sudo in /sandbox, or try again with icebath open.")
	case sudoSkipped:
		return errors.New(need + ", and it was declined. Set Sudo in /sandbox, or enter it when prompted.")
	case sudoTimedOut:
		return errors.New(need + ", and it was not entered within " + strs.Span(sudoAskWait) + ". Set Sudo in /sandbox, or enter it when prompted.")
	}
	return errors.New("`" + command + "` did not run because the task was cancelled.")
}

// sudoFree reports whether sudo -n currently succeeds without prompting.
func sudoFree(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, sudoProbe)
	defer cancel()
	return exec.CommandContext(ctx, "sudo", "-n", "true").Run() == nil
}

// checkSudo validates password with sudo -S -v under LC_ALL=C and returns any output and error.
func checkSudo(ctx context.Context, password string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, sudoCheck)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sudo", "-S", "-p", "", "-v")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdin = strings.NewReader(password + "\n")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
