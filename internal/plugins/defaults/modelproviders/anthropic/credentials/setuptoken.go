package credentials

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Waits of a relayed run of claude setup-token.
const (
	// setupSettle is how long the program stays quiet before a line it left unfinished, or a link or token that may go on to the next
	// line, counts as complete.
	setupSettle = 400 * time.Millisecond
	// setupIdle is how long the program stays quiet, with no question of the sign-in open and no token printed, before the sign-in asks
	// what to type into it, as for a first-run prompt of the program.
	setupIdle = 8 * time.Second
	// setupEnter is the pause between an answer typed into the program and the key that sends it, so a program that reads keys as they
	// come takes the answer as typed rather than as a paste with a line break in it.
	setupEnter = 300 * time.Millisecond
	// setupLinger is how long the program may go on after it printed its token before the sign-in stops it.
	setupLinger = 5 * time.Second
	// setupDrain bounds the wait for what the program printed before it exited.
	setupDrain = 2 * time.Second
)

// Questions the sign-in asks for claude setup-token: the code the browser shows once the user allowed the sign-in, and any other answer
// the program waits for.
const (
	setupCode   = "Code from the browser"
	setupAnswer = "Answer for claude setup-token, or nothing to send it an empty line"
)

// Patterns read in what claude setup-token prints, compiled on first use: the long-lived token it makes, an https link, the target of a
// terminal hyperlink, a cursor move to another line, and the rest of a link or a token that the line before cut at its end.
var (
	setupTokenRe = lazyRegexp(`sk-ant-oat[0-9A-Za-z_-]+`)
	linkRe       = lazyRegexp(`https://[^\s"'<>]+`)
	hyperlinkRe  = lazyRegexp(`\x1b\]8;[^;\x07\x1b]*;(https://[^\x07\x1b]+)(?:\x07|\x1b\\)`)
	movedRe      = lazyRegexp(`\x1b\[[0-9;]*[HfEF]`)
	linkRestRe   = lazyRegexp(`^[A-Za-z0-9._~:/?#\[\]@!$&'()*+,;=%-]+$`)
	tokenRestRe  = lazyRegexp(`^[0-9A-Za-z_-]+$`)
)

// claudeCLIMissingError says the computer icebath runs on has no claude program. It matches fs.ErrNotExist.
type claudeCLIMissingError struct{}

func (claudeCLIMissingError) Error() string {
	return "The claude program is not installed on the computer icebath runs on. Install it there with " +
		"npm install -g @anthropic-ai/claude-code to use this method."
}

func (claudeCLIMissingError) Is(target error) bool { return target == fs.ErrNotExist }

// RunOAuthSetupToken runs claude setup-token on the computer icebath runs on, on a pseudo-terminal of its own, never on the standard
// streams of the server, and relays it through p: the lines it prints are said, the link it prints goes to the user's browser, and the
// code the user brings back from the browser is typed into it, as is any other answer it waits for. It returns the token the program
// prints, which is never said, or else the token of the Claude Code sign-in the run changed. It returns "" when the program ended
// without either, having said so, and an error matching fs.ErrNotExist when the computer has no claude program.
func RunOAuthSetupToken(env PoolEnv, p *credentials.Prompter) (string, error) {
	environ := env.environ()
	claudePath := findClaudeCodeCLI("claude", environ)
	if claudePath == "" {
		return "", claudeCLIMissingError{}
	}
	before := claudeCodePrint(env)
	home, _ := os.UserHomeDir()
	program, err := terminal.Attach([]string{claudePath, "setup-token"}, home, proc.Environ(environ))
	if err != nil {
		return "", fmt.Errorf("The claude program could not start setup-token: %s", strs.Sentence(err.Error()))
	}
	output := make(chan []byte)
	go relay(program, output)
	defer func() {
		closed := make(chan struct{})
		go func() {
			program.Close()
			close(closed)
		}()
		// What the program printed is taken until its reader ends, so closing the pseudo-terminal never waits on output nobody reads.
		for range output {
		}
		<-closed
	}()
	o := &setupOutput{said: map[string]bool{}, say: func(line string) { p.Say("%s", line) }}
	if err := drive(env.ctx(), p, program, o, output); err != nil {
		return "", err
	}
	if o.kept != "" {
		p.Say("Took the token claude setup-token printed.")
		return o.kept, nil
	}
	if token := claudeSetupTokenResult(env, before); token != "" {
		p.Say("claude setup-token changed the Claude Code sign-in on the computer icebath runs on, so the account takes its token.")
		return token, nil
	}
	if status := program.ExitStatus(); status != nil && *status != 0 {
		p.Say("claude setup-token ended with exit status %d without printing a token.", *status)
	} else {
		p.Say("claude setup-token ended without printing a token.")
	}
	return "", nil
}

// relay hands on what program prints until the program has exited and what it printed before that is read, or its pseudo-terminal
// closed, and then closes output.
func relay(program *terminal.Attached, output chan<- []byte) {
	defer close(output)
	buf := make([]byte, 4096)
	var drained time.Time
	for {
		var n int
		var ready bool
		var err error
		if program.Alive() {
			// The wait ends when output arrives, when the program exits, and when the pseudo-terminal closes.
			n, ready, err = program.ReadLive(buf)
		} else {
			// A program that exited can leave output behind, which is read within a bounded time.
			if drained.IsZero() {
				drained = time.Now().Add(setupDrain)
			}
			wait := time.Until(drained)
			if wait <= 0 {
				return
			}
			n, ready, err = program.ReadWithin(buf, min(wait, 200*time.Millisecond))
			if n == 0 && !ready && err == nil {
				return
			}
		}
		if n > 0 {
			output <- bytes.Clone(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// answered is what the user answered a question the sign-in asked for claude setup-token, and ok is false when the question was not
// answered.
type answered struct {
	text string
	ok   bool
}

// drive relays the run of program until it ended and what it printed is read: o reads what output hands on, the links o finds go to the
// user's browser, and the answers p gets are typed into the program. It returns an error only when the sign-in was cancelled.
func drive(ctx context.Context, p *credentials.Prompter, program *terminal.Attached, o *setupOutput, output <-chan []byte) error {
	settle, idle, enter, linger := stopped(), stopped(), stopped(), stopped()
	defer func() {
		for _, timer := range []*time.Timer{settle, idle, enter, linger} {
			timer.Stop()
		}
	}()
	answers := make(chan answered, 1)
	asking, lingering, shown := false, false, 0
	ask := func(label string) {
		asking = true
		idle.Stop()
		go func() {
			text, ok := p.Ask(label, false)
			answers <- answered{text: text, ok: ok}
		}()
	}
	// look shows the links o found since the last look, sending the first to the user's browser, asks for the code the browser gives,
	// and sets the waits by what o waits for.
	look := func() {
		for _, link := range o.fresh {
			switch {
			case shown == 0:
				p.Instructions(link, "")
			case p.Show != nil:
				p.Show(link, "")
			}
			shown++
		}
		if len(o.fresh) > 0 && !asking {
			ask(setupCode)
		}
		o.fresh = nil
		if o.waiting() {
			settle.Reset(setupSettle)
		} else {
			settle.Stop()
		}
		switch {
		case o.kept != "" && !lingering:
			lingering = true
			idle.Stop()
			linger.Reset(setupLinger)
		case o.kept == "" && !asking:
			idle.Reset(setupIdle)
		}
	}
	for {
		select {
		case data, more := <-output:
			if !more {
				o.quiet()
				return nil
			}
			o.feed(data)
			look()
		case <-settle.C:
			o.quiet()
			look()
		case <-idle.C:
			if !asking && o.kept == "" && program.Alive() {
				ask(setupAnswer)
			}
		case answer := <-answers:
			asking = false
			if !answer.ok {
				program.Terminate(true)
				if ctx.Err() != nil {
					return errors.Join(credentials.ErrCancelled, ctx.Err())
				}
				return credentials.ErrCancelled
			}
			if typed := strings.TrimSpace(answer.text); typed != "" {
				o.typed = append(o.typed, typed)
				// A program that exited meanwhile takes nothing, and its end is read from output.
				_ = program.Write([]byte(typed))
			}
			enter.Reset(setupEnter)
		case <-enter.C:
			_ = program.Write([]byte(terminal.Enter))
			if o.kept == "" && !asking {
				idle.Reset(setupIdle)
			}
		case <-linger.C:
			program.Terminate(true)
		case <-ctx.Done():
			program.Terminate(true)
			return errors.Join(credentials.ErrCancelled, ctx.Err())
		}
	}
}

// stopped returns a timer that has not started.
func stopped() *time.Timer {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	return timer
}

// setupOutput reads what claude setup-token prints, line by line: it says the program's lines, finds the links the program prints and
// keeps the token it makes, which it never says.
type setupOutput struct {
	// say tells the sign-in a line the program printed.
	say func(line string)
	// partial is the line the program is printing, as far as it printed it.
	partial []byte
	// open is a link or token the last line ended in, which the next line may carry on, and token says it is a token.
	open  string
	token bool
	// links are the links the program printed, in order, and fresh the ones the sign-in has not looked at yet.
	links, fresh []string
	// kept is the token the program printed.
	kept string
	// said holds the lines said, by their letters, so a line the program draws again is said once.
	said map[string]bool
	// typed are the answers typed into the program, whose echo is never said.
	typed []string
}

// feed takes what the program printed next. A cursor move to another line ends a line as a line break does.
func (o *setupOutput) feed(data []byte) {
	o.partial = movedRe().ReplaceAll(append(o.partial, data...), []byte("\n"))
	for {
		end := bytes.IndexByte(o.partial, '\n')
		if end < 0 {
			return
		}
		o.line(string(o.partial[:end]))
		o.partial = o.partial[end+1:]
	}
}

// quiet takes the program falling quiet: the line it left unfinished, such as a prompt it waits at, counts as printed, and so does the
// link or token the last line ended in.
func (o *setupOutput) quiet() {
	if len(o.partial) > 0 {
		line := string(o.partial)
		o.partial = nil
		o.line(line)
	}
	o.settle()
}

// waiting reports whether a line or a link the program printed counts as complete only once the program falls quiet.
func (o *setupOutput) waiting() bool {
	return len(o.partial) > 0 || o.open != ""
}

// line takes one line the program printed, raw with its escape sequences.
func (o *setupOutput) line(raw string) {
	raw = strings.ToValidUTF8(strings.TrimSuffix(raw, "\r"), "�")
	linked := false
	for _, target := range hyperlinkRe().FindAllStringSubmatch(raw, -1) {
		o.link(target[1])
		linked = true
	}
	text := visible(raw)
	if o.open != "" {
		rest := linkRestRe()
		if o.token {
			rest = tokenRestRe()
		}
		if text != "" && rest.MatchString(text) {
			o.open += text
			return
		}
		o.settle()
	}
	if text == "" {
		return
	}
	if at := setupTokenRe().FindStringIndex(text); at != nil {
		// A line that holds the token is never said.
		o.found(text[at[0]:at[1]], at[1] == len(text), true)
		return
	}
	if at := linkRe().FindStringIndex(text); at != nil {
		// A hyperlink names its whole target, so the text it shows, which a narrow terminal can cut, is not taken as a link of its own.
		if !linked {
			o.found(text[at[0]:at[1]], at[1] == len(text), false)
		}
		text = strings.TrimSpace(text[:at[0]] + text[at[1]:])
	} else if linked && linkRestRe().MatchString(text) {
		// The text of a hyperlink that a narrow terminal cut goes on here.
		return
	}
	o.tell(text)
}

// found takes value, a link or a token a line holds, which the next line may carry on when the line ends in it.
func (o *setupOutput) found(value string, ends, token bool) {
	if ends {
		o.open, o.token = value, token
		return
	}
	o.keep(value, token)
}

// settle takes the link or token the last line ended in as complete.
func (o *setupOutput) settle() {
	if o.open != "" {
		o.keep(o.open, o.token)
		o.open = ""
	}
}

// keep takes a complete link or token.
func (o *setupOutput) keep(value string, token bool) {
	if token {
		o.kept = value
		return
	}
	o.link(value)
}

// link takes a complete link the program printed, once.
func (o *setupOutput) link(link string) {
	link = strings.TrimRight(link, ".,;:")
	if link != "" && !slices.Contains(o.links, link) {
		o.links = append(o.links, link)
		o.fresh = append(o.fresh, link)
	}
}

// tell says text, a line the program printed, with any secret in it masked, unless it holds no letter, a line with the same letters was
// said already, or it holds an answer typed into the program.
func (o *setupOutput) tell(text string) {
	key := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, text)
	if key == "" || o.said[key] || slices.ContainsFunc(o.typed, func(typed string) bool { return strings.Contains(text, typed) }) {
		return
	}
	o.said[key] = true
	o.say(redact.Shapes(text, redact.Mode{}))
}

// visible returns the text a line shows on a terminal: no escape sequences or controls, nothing a carriage return wrote over, and no
// box drawing or space around it.
func visible(raw string) string {
	parts := strings.Split(safetext.SanitizeDisplay(raw), "\n")
	for i := len(parts) - 1; i >= 0; i-- {
		if part := strings.TrimFunc(parts[i], framing); part != "" {
			return part
		}
	}
	return ""
}

// framing reports whether r is a space, or draws a box or a block around text.
func framing(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x2500 && r <= 0x259f
}

// claudeCodePrint returns a fingerprint of the Claude Code sign-in of the computer icebath runs on, or "" when it has none, so a run of
// claude setup-token that changed that sign-in is told apart from one that left it as it was.
func claudeCodePrint(env PoolEnv) string {
	forgetClaudeCode(env)
	creds := ReadClaudeCodeCredentials(env)
	if creds == nil {
		return ""
	}
	return FingerprintSecretValue(anyString(creds["accessToken"]) + "\x00" + anyString(creds["refreshToken"]))
}

// claudeSetupTokenResult returns the Claude Code token of the computer icebath runs on when a run of claude setup-token that printed no
// token left a valid Claude Code sign-in other than the one before, whose fingerprint claudeCodePrint gave ahead of the run, and ""
// otherwise.
func claudeSetupTokenResult(env PoolEnv, before string) string {
	after := claudeCodePrint(env)
	if after == "" || after == before {
		return ""
	}
	if creds := ReadClaudeCodeCredentials(env); creds != nil && IsClaudeCodeTokenValid(creds) {
		return anyString(creds["accessToken"])
	}
	return ""
}
