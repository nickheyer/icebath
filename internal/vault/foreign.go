package vault

// Foreign identifies a keychain entry created by another program using its library-specific naming:
// keytar uses attributes service and account, go-keyring uses service and username, and Windows uses service/account or service:account.
type Foreign struct {
	// Service and account for a macOS keychain item.
	Service, Account string
	// Secret Service item attributes.
	Attributes map[string]string
	// Windows Credential Manager target name.
	Target string
}

// ReadForeign reads an external keychain entry without modifying it, returning false if missing or unavailable.
func ReadForeign(entry Foreign) (string, bool, error) {
	return readForeign(entry)
}
