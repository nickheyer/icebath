package tty

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ResumeVariable is the environment variable a terminal sets in a pane that accepts OSC 7577 Program Resume reports. Its value
// authenticates the reports, so whoever holds it can register a command the terminal runs later.
const ResumeVariable = "OSC7577_TOKEN"

// Limits of the OSC 7577 Program Resume Protocol.
const (
	resumeMaxBytes = 2048
	resumeMaxArgs  = 64
)

// resumeToken matches a valid pane token.
var resumeToken = regexp.MustCompile(`^[A-Za-z0-9_-]{22,64}$`)

// winDrive matches a drive letter followed by a separator at the start of a Windows path.
var winDrive = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

// ClaimResumeToken removes the pane token from this process's environment, so no child process inherits the right to register a
// command, and returns it when it is valid. Call it before starting any child process; later calls return "".
func ClaimResumeToken() string {
	token, held := os.LookupEnv(ResumeVariable)
	if !held {
		return ""
	}
	os.Unsetenv(ResumeVariable)
	if !resumeToken.MatchString(token) {
		return ""
	}
	return token
}

// ResumeSequence encodes an authenticated OSC 7577 report asking the terminal to run argv in cwd (omitted when empty) to bring
// the program with process id pid back after the pane or the terminal restarts.
func ResumeSequence(token string, pid int, now time.Time, argv []string, cwd string) (string, error) {
	body, err := resumeHeader(token, pid, now)
	if err != nil {
		return "", err
	}
	if len(argv) < 1 || len(argv) > resumeMaxArgs {
		return "", fmt.Errorf("a resume command must have between 1 and %d words", resumeMaxArgs)
	}
	encoded := make([]string, len(argv))
	for i, arg := range argv {
		if controlled(arg) {
			return "", errors.New("a resume command word holds a control character")
		}
		encoded[i] = base64.StdEncoding.EncodeToString([]byte(arg))
	}
	if !resumeCommand(argv[0]) {
		return "", errors.New("a resume command must start with an absolute path or a bare command name")
	}
	body += ":argv=" + strings.Join(encoded, ",")
	if cwd != "" {
		if !resumePath(cwd) {
			return "", errors.New("a resume folder must be an absolute path without control characters")
		}
		body += ":cwd=" + base64.StdEncoding.EncodeToString([]byte(cwd))
	}
	return resumeSealed(body, token)
}

// ResumeClearSequence encodes an authenticated OSC 7577 report removing the record of the program with process id pid.
func ResumeClearSequence(token string, pid int, now time.Time) (string, error) {
	body, err := resumeHeader(token, pid, now)
	if err != nil {
		return "", err
	}
	return resumeSealed(body+":clear=1", token)
}

// resumeHeader validates and encodes the fields every OSC 7577 report starts with.
func resumeHeader(token string, pid int, now time.Time) (string, error) {
	switch {
	case !resumeToken.MatchString(token):
		return "", errors.New("the terminal's resume token is missing or malformed")
	case pid < 1:
		return "", errors.New("a resume report needs a positive process id")
	case now.Unix() < 1:
		return "", errors.New("a resume report needs a time after 1970")
	}
	return "pid=" + strconv.Itoa(pid) + ":time=" + strconv.FormatInt(now.Unix(), 10), nil
}

// resumeSealed appends the SHA-256 mac over body and token and enforces the protocol's size limit.
func resumeSealed(body, token string) (string, error) {
	sum := sha256.Sum256([]byte(body + ":" + token))
	sequence := "\x1b]7577;" + body + ":mac=" + hex.EncodeToString(sum[:]) + "\x1b\\"
	if len(sequence) > resumeMaxBytes {
		return "", fmt.Errorf("the resume report is longer than %d bytes", resumeMaxBytes)
	}
	return sequence, nil
}

// controlled reports whether text holds a C0, DEL or C1 control character.
func controlled(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return r < 0x20 || r >= 0x7f && r <= 0x9f })
}

// resumePath reports whether path is absolute on any system the terminal may run on: a POSIX root, a drive letter followed by a
// separator, or a UNC share, without control characters.
func resumePath(path string) bool {
	return path != "" && !controlled(path) && (strings.HasPrefix(path, "/") || strings.HasPrefix(path, `\\`) || winDrive.MatchString(path))
}

// resumeCommand reports whether arg can start a resume command: an absolute path, or a bare command name without separators that
// does not look like an option.
func resumeCommand(arg string) bool {
	if arg == "" || controlled(arg) {
		return false
	}
	return resumePath(arg) || !strings.ContainsAny(arg, `/\`) && !strings.HasPrefix(arg, "-")
}

// Resumer keeps one pane's OSC 7577 record in step with the command that brings the program back: it reports the command when it
// changes, clears the record when the person ends the program, and keeps it when the terminal goes away. Its methods return the
// sequence to write through the program's output and must be called from one goroutine.
type Resumer struct {
	token  string
	pid    int
	last   []string
	folder string
	closed bool
}

// NewResumer returns a Resumer for a pane token, or nil when the token is not valid.
func NewResumer(token string) *Resumer {
	if !resumeToken.MatchString(token) {
		return nil
	}
	return &Resumer{token: token, pid: os.Getpid()}
}

// Sync returns the report of argv run in cwd when it differs from the last one or force is set, the clear of an earlier report when
// argv is nil or cannot be encoded, and "" when nothing needs writing.
func (r *Resumer) Sync(argv []string, cwd string, force bool) string {
	if r == nil || r.closed {
		return ""
	}
	if argv == nil {
		return r.clear()
	}
	if !force && r.last != nil && slices.Equal(argv, r.last) && cwd == r.folder {
		return ""
	}
	sequence, err := ResumeSequence(r.token, r.pid, time.Now(), argv, cwd)
	if err != nil {
		return r.clear()
	}
	r.last, r.folder = slices.Clone(argv), cwd
	return sequence
}

// Clear closes the Resumer for a person ending the program and returns the clear of its record, or "" when nothing was reported.
func (r *Resumer) Clear() string {
	if r == nil || r.closed {
		return ""
	}
	sequence := r.clear()
	r.closed = true
	return sequence
}

// Keep closes the Resumer without clearing its record, for a terminal that went away or a stop the person did not ask for.
func (r *Resumer) Keep() {
	if r != nil {
		r.closed = true
	}
}

// clear forgets the reported command and returns its clear, or "" when no command was reported.
func (r *Resumer) clear() string {
	if r.last == nil {
		return ""
	}
	r.last, r.folder = nil, ""
	sequence, err := ResumeClearSequence(r.token, r.pid, time.Now())
	if err != nil {
		return ""
	}
	return sequence
}
