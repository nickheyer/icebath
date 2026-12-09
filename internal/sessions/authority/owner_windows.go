//go:build windows

package authority

import "golang.org/x/sys/windows"

// HostOwner returns the operating system subject for the user that runs this process, the HostSubject of an OwnerRule: sid: and the
// security identifier of the user that the process token names, in its S-1- form. A token that can't be read returns ErrHostOwner
// with the system error behind it.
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

// hostOwnerError is ErrHostOwner with the system error that kept the process token from naming its user
type hostOwnerError struct {
	cause error
}

func (e *hostOwnerError) Error() string { return ErrHostOwner.Error() }

// Unwrap returns ErrHostOwner and the system error behind it.
func (e *hostOwnerError) Unwrap() []error { return []error{ErrHostOwner, e.cause} }
