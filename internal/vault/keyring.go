package vault

import "github.com/lotekrelay/icebath/v2/pkg/strs"

// Keychain service name for vault keys.
const keychainService = "icebath vault key"

// keyring abstracts the OS credential store.
type keyring interface {
	// Display name of the credential store.
	name() string
	// Returns the stored secret, or false if not found.
	get(service, account string) (string, bool, error)
	set(service, account, secret string) error
	remove(service, account string) error
}

// keyringError wraps an OS keychain failure with an error class and user-facing message.
type keyringError struct {
	class string
	text  string
}

func (e *keyringError) Error() string { return e.text }

// KeychainUnavailable indicates the OS keychain cannot be reached in this session.
type KeychainUnavailable struct{ Msg string }

func (e *KeychainUnavailable) Error() string { return e.Msg }

// osKeyring returns the platform keyring or *KeychainUnavailable.
func osKeyring() (keyring, error) {
	k, err := nativeKeyring()
	if err != nil {
		return nil, &KeychainUnavailable{Msg: err.Error()}
	}
	return k, nil
}

// KeychainLabel returns the system keychain display name or unavailability reason.
func KeychainLabel() string {
	k, err := osKeyring()
	if err != nil {
		return strs.Full(err.Error())
	}
	return k.name()
}

// refused formats a keychain error message with details.
func refused(what string, err error) string {
	return what + " " + strs.Full(err.Error())
}
