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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest a person at a window is waited on for a sudo password asked there, as alpha's prompt a viewer answers waits
const sudoAskWait = 2 * time.Minute

// Longest sudo is given to say whether it needs a password, and to check one, which it answers slowly when the password is wrong
const (
	sudoProbe = 3 * time.Second
	sudoCheck = 15 * time.Second
)

// Times a user is asked for the sudo password work needs while sudo turns down the one given, as sudo itself asks three times
const sudoTries = 3

// How asking a person at the windows for a sudo password ended, as the human input hooks name it. Unheard where no window of the profile
// listened, so nobody was asked
const (
	sudoProvided  = "provided"
	sudoSkipped   = "skipped"
	sudoTimedOut  = "timeout"
	sudoCancelled = "cancelled"
	sudoUnheard   = "unheard"
)

// How a place asks a person for the sudo password itself, such as a session with its question or a page with its form: what they typed, empty
// when they declined or nobody answered
type SudoAsker func(ctx context.Context) string

// A sudo password asked of whoever sits at a terminal of icebath, for work no place of its own asks for
type SudoAsk struct {
	ID string
	// Profile and session of the work, the session empty for work of none
	Profile, Session string
	// What runs with sudo, the secrets it holds masked and what could hide part of it made visible
	Command string
	At      time.Time
	// Asked again, as sudo turned down the password given for it before
	Again bool
}

// What a window listening for sudo passwords hears: an ask as it comes, or the id of one answered or given up, so the window takes its
// prompt away
type SudoEvent struct {
	Ask     SudoAsk
	Settled string
}

// An ask of a sudo password that waits, and where its answer goes
type pendingSudo struct {
	ask    SudoAsk
	answer chan string
}

// A window listening for sudo passwords: the profile it works on, and where its events go
type sudoListener struct {
	profile string
	events  chan SudoEvent
}

// The asks of sudo passwords that wait and the windows listening for them
type sudoAsks struct {
	mu        sync.Mutex
	waiting   map[string]pendingSudo
	listening map[int]sudoListener
	next      int
	// Window id holding a session, empty when none does. nil until Holding is called
	holder func(session string) string
}

// Sets how to find the window holding a session: its id, or empty when no window holds it
func (t *Terminal) Holding(holder func(session string) string) {
	t.asks.mu.Lock()
	defer t.asks.mu.Unlock()
	t.asks.holder = holder
}

// Whether the window should get the ask: work with no session, a session no window holds, or a session this window holds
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

// Hands the event of an ask of the profile's work to every window of the profile listening, its lock held. A window that keeps no pace
// with them is passed over for it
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

// Whether a window of the profile listens, its lock held
func (a *sudoAsks) heard(profile string) bool {
	for _, listener := range a.listening {
		if listener.profile == profile {
			return true
		}
	}
	return false
}

// The sudo password the work of the session has without asking: the one Sudo of the settings keeps, otherwise the one given for the
// session, the profile's own for work of no session. Empty when there is none
func (t *Terminal) SudoKnown(cfg *config.Config, session string) string {
	if password := cfg.GetString(terminalconfig.SudoPassword); password != "" {
		return password
	}
	return t.SudoPassword(cfg, session)
}

// AskSudo asks the user for the command's sudo password: through the place's own prompt when the place has a prompt, otherwise in every
// listening icebath window on the profile, and it uses the first answer. The session keeps the password after the user gives it. It
// returns an empty string when the user declined, the time ran out or no window is listening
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

// The password a person at a window of the profile typed for the command, kept for the session, and how the asking ended: unheard where
// no window of the profile listens. Every window of the profile is told once the ask is settled, and the human input hooks hear the ask
// and how it ended, the command as the windows show it and never the password
func (t *Terminal) askWindows(ctx context.Context, cfg *config.Config, session, command string, again bool) (string, string) {
	a := t.asks
	ask := SudoAsk{ID: strs.Random(8), Profile: cfg.Profile(), Session: session, Command: tools.Visible(RedactCommand(cfg, command, true)),
		At: time.Now(), Again: again}
	answer := make(chan string, 1)
	a.mu.Lock()
	if !a.heard(ask.Profile) {
		a.mu.Unlock()
		return "", sudoUnheard
	}
	a.waiting[ask.ID] = pendingSudo{ask: ask, answer: answer}
	a.tell(ask.Profile, SudoEvent{Ask: ask})
	a.mu.Unlock()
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
	// An answer that came just as the wait ended, or from a second window before the ask was gone, is taken where none was given yet, as
	// the window that gave it was told it was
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

// Listens for the sudo passwords the work of the profile asks of whoever sits at a window of it: the asks that wait already, each of those
// the window shows that waits no more as settled, then each as it comes and each settled. Stop ends the listening and closes the events
func (t *Terminal) SudoAsks(profile string, shown []string) (<-chan SudoEvent, func()) {
	a := t.asks
	a.mu.Lock()
	events := make(chan SudoEvent, 16+len(a.waiting)+len(shown))
	id := a.next
	a.next++
	a.listening[id] = sudoListener{profile: profile, events: events}
	for _, pending := range a.waiting {
		if pending.ask.Profile == profile {
			events <- SudoEvent{Ask: pending.ask}
		}
	}
	for _, ask := range shown {
		if pending, ok := a.waiting[ask]; !ok || pending.ask.Profile != profile {
			events <- SudoEvent{Settled: ask}
		}
	}
	a.mu.Unlock()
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

// Answers the ask of the id of the profile's work with the password, an empty one declining it. false when no such ask waits, or another
// window answered it first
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

// Forgets the password given for the session when sudo turned it down in the output, so the next sudo asks again, and whether it did; the
// one Sudo of the settings keeps is the user's to change
func (t *Terminal) SudoRefused(cfg *config.Config, session, output string) bool {
	if !SudoWrongPassword(output) || cfg.GetString(terminalconfig.SudoPassword) != "" || t.SudoPassword(cfg, session) == "" {
		return false
	}
	t.SetSudoPassword(cfg, session, "")
	return true
}

// Sudo returns the command line that a feature runs with sudo for work outside a session, such as a doctor repair or a service restart,
// and the text for its stdin. The command runs without sudo when icebath runs as root, through sudo -n when sudo does not need a password
// now, and otherwise with the known password or a password that the user types in a profile window when AskSudo asks, checked with sudo
// first. A password that sudo refuses is forgotten and requested again, up to three times, and the program never receives a refused
// password on its stdin. An error describes the failure: sudo is missing on this computer, the user did not give a
// password, with the cause, or sudo refused the password.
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
		return nil, "", errors.New("This needs root, and this computer has no sudo. Run it as root: " + command)
	}
	free := append([]string{"sudo", "-n"}, rest...)
	if sudoFree(ctx) {
		return free, "", nil
	}
	for try := 1; ; try++ {
		password, outcome := t.SudoKnown(cfg, session), sudoProvided
		if password == "" {
			password, outcome = t.askWindows(ctx, cfg, session, command, try > 1)
		}
		if password == "" {
			return nil, "", sudoUnanswered(command, outcome)
		}
		said, err := checkSudo(ctx, password)
		switch {
		case err == nil && sudoFree(ctx):
			// Sudo keeps the password it took a while, so the program runs through sudo -n and its stdin holds no password
			return free, "", nil
		case err == nil:
			return append([]string{"sudo", "-S", "-p", ""}, rest...), password + "\n", nil
		case ctx.Err() != nil:
			return nil, "", sudoUnanswered(command, sudoCancelled)
		case !SudoWrongPassword(said):
			return nil, "", fmt.Errorf("Sudo did not take the password for `%s`: %s", command,
				strs.Sentence(cmp.Or(strings.TrimSpace(said), err.Error())))
		case cfg.GetString(terminalconfig.SudoPassword) != "":
			return nil, "", errors.New("Sudo turned down the password the setting Sudo keeps, so `" + command + "` did not run. Change it " +
				"in /sandbox.")
		}
		t.SetSudoPassword(cfg, session, "")
		if try == sudoTries {
			return nil, "", fmt.Errorf("Sudo turned down the password %d times, so `%s` did not run. Try again with the right one, or set "+
				"Sudo in /sandbox.", sudoTries, command)
		}
	}
}

// Why work could not run with sudo, as how asking for its password ended says it
func sudoUnanswered(command, outcome string) error {
	need := "`" + command + "` needs this computer's sudo password"
	switch outcome {
	case sudoUnheard:
		return errors.New(need + ", and no icebath terminal was open to ask for it. Set Sudo in /sandbox, or try again with icebath open.")
	case sudoSkipped:
		return errors.New(need + ", and it was declined at the terminal. Set Sudo in /sandbox, or give it when icebath asks for it.")
	case sudoTimedOut:
		return errors.New(need + ", and it was not entered in an icebath terminal within " + strs.Span(sudoAskWait) + ". Set Sudo in /sandbox, or " +
			"give it when icebath asks for it.")
	}
	return errors.New("`" + command + "` did not run because the work that needed its sudo password stopped.")
}

// Whether sudo runs a program now without asking for a password: one it needs none for, or one it took a moment ago and keeps
func sudoFree(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, sudoProbe)
	defer cancel()
	return exec.CommandContext(ctx, "sudo", "-n", "true").Run() == nil
}

// What sudo says as it checks the password on its stdin, in the words it says in English so they read the same everywhere, and an error
// when it did not take it
func checkSudo(ctx context.Context, password string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, sudoCheck)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sudo", "-S", "-p", "", "-v")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdin = strings.NewReader(password + "\n")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
