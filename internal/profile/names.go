package profile

import (
	"fmt"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Default is the built-in profile name that always exists and cannot be deleted.
const Default = "default"

// Valid profile name pattern: lowercase alphanumeric start, followed by up to 63 lowercase alphanumeric, dash, or underscore characters.
var id = lazyRegexp(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// reserved reports whether name is refused for profiles and aliases because it would collide with icebath itself or a common system
// command.
func reserved(name string) bool {
	switch name {
	case "icebath", "default", "test", "tmp", "root", "sudo":
		return true
	}
	return false
}

// subcommand reports whether name is a top-level icebath subcommand, which a profile alias must not shadow.
func subcommand(name string) bool {
	switch name {
	case "chat", "model", "gateway", "whatsapp", "login", "logout", "status", "cron", "doctor", "dump", "config", "pairing", "skills", "tools",
		"mcp", "sessions", "insights", "version", "update", "uninstall", "profile", "profiles", "plugins", "acp":
		return true
	}
	return false
}

const rule = "Names must start with a lowercase letter or digit and use up to 64 lowercase letters, digits, dashes, and underscores"

// Pattern matching characters stripped when generating suggested profile names.
var unsuggested = lazyRegexp(`[^a-z0-9_-]+`)

// ValueError indicates an invalid profile name or operation argument.
type ValueError struct{ Msg string }

func (e *ValueError) Error() string { return e.Msg }

// NotFoundError indicates a requested profile does not exist (matches fs.ErrNotExist).
type NotFoundError struct{ Msg string }

func (e *NotFoundError) Error() string        { return e.Msg }
func (e *NotFoundError) Is(target error) bool { return target == fs.ErrNotExist }

// ExistsError indicates a profile already exists (matches fs.ErrExist).
type ExistsError struct{ Msg string }

func (e *ExistsError) Error() string        { return e.Msg }
func (e *ExistsError) Is(target error) bool { return target == fs.ErrExist }

func missing(name string) error {
	return &NotFoundError{fmt.Sprintf("Profile %s does not exist. Create it in /profiles.", name)}
}

func unknown(name string) error {
	return &NotFoundError{fmt.Sprintf("Profile %s does not exist. See your profiles in /profiles.", name)}
}

func taken(name string) error {
	return &ExistsError{fmt.Sprintf("Profile %s already exists. Choose another name, or switch to it in /profiles.", name)}
}

// Shaped reports whether name matches the profile name pattern (including reserved names).
func Shaped(name string) bool {
	return id().MatchString(name)
}

// Suggest derives a valid profile name from name, falling back to "my-work" if nothing usable remains.
func Suggest(name string) string {
	candidate := strs.Head(strings.Trim(unsuggested().ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-"), "-_"), 64)
	if id().MatchString(candidate) {
		return candidate
	}
	return "my-work"
}

// Invalid returns a ValueError explaining why name is invalid and suggesting a valid alternative.
func Invalid(name string) error {
	s := Suggest(name)
	return &ValueError{fmt.Sprintf("%s is not a valid profile name. %s, such as %s.", strconv.Quote(name), rule, s)}
}

// Normalize trims and lowercases a profile name, normalizing "default" case-insensitively.
func Normalize(name string) (string, error) {
	stripped := strings.TrimSpace(name)
	if stripped == "" {
		return "", &ValueError{"Specify a profile name."}
	}
	if strings.EqualFold(stripped, Default) {
		return Default, nil
	}
	return strings.ToLower(stripped), nil
}

// Validate checks that name is a valid, non-reserved profile name (or Default).
func Validate(name string) error {
	if name == Default {
		return nil
	}
	if !id().MatchString(name) {
		return Invalid(name)
	}
	if reserved(name) {
		return &ValueError{fmt.Sprintf("%s is reserved (icebath or a common system command) and cannot be a profile name. "+
			"Choose another name.", strconv.Quote(name))}
	}
	return nil
}

// Canon normalizes and validates a profile name.
func Canon(name string) (string, error) {
	canon, err := Normalize(name)
	if err != nil {
		return "", err
	}
	if err := Validate(canon); err != nil {
		return "", err
	}
	return canon, nil
}

// ValidAlias checks that name is safe to use as an alias filename.
func ValidAlias(name string) error {
	if !id().MatchString(name) {
		return &ValueError{fmt.Sprintf("%s is not a valid alias name. %s.", strconv.Quote(name), rule)}
	}
	return nil
}

// Label formats a profile's display name with its canonical name in parentheses, or returns name alone if unset or identical.
func Label(name, display string) string {
	if display = strings.TrimSpace(display); display != "" && display != name {
		return fmt.Sprintf("%s (%s)", display, name)
	}
	return name
}
