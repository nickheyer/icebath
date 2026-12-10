//go:build windows

package authority

import "golang.org/x/sys/windows"

// HostOwner returns the OS user subject ("sid:<S-1-...>") from the process token for OwnerRule.HostSubject, or ErrHostOwner on failure.
func HostOwner() (string, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", &hostOwnerError{cause: err}
	}
	sid := user.User.Sid.String()
	if sid == "" {
		return "", ErrHostOwner
	}
	return "sid:" + sid, nil
}

// hostOwnerError wraps a process token failure with ErrHostOwner.
type hostOwnerError struct {
	cause error
}

func (e *hostOwnerError) Error() string { return ErrHostOwner.Error() }

// Unwrap returns ErrHostOwner and the underlying OS error.
func (e *hostOwnerError) Unwrap() []error { return []error{ErrHostOwner, e.cause} }
